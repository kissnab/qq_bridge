package digest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type mockDriver struct {
	name      string
	caps      brain.Capabilities
	readyErr  error
	healthErr error

	mu     sync.Mutex
	calls  int
	invoke func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult
}

func (d *mockDriver) Name() string                      { return d.name }
func (d *mockDriver) Capabilities() brain.Capabilities  { return d.caps }
func (d *mockDriver) ReadyCheck() error                 { return d.readyErr }
func (d *mockDriver) CheckHealth(context.Context) error { return d.healthErr }
func (d *mockDriver) CallCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}
func (d *mockDriver) Invoke(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
	d.mu.Lock()
	d.calls++
	fn := d.invoke
	d.mu.Unlock()
	if req.BeforeDeliver != nil {
		if err := req.BeforeDeliver(ctx, req.RunNo); err != nil {
			return brain.InvokeResult{ErrorClass: brain.ErrDeliveryRecordFailed}
		}
	}
	if fn != nil {
		return fn(ctx, req, sink)
	}
	return brain.InvokeResult{
		Delivered:  true,
		HasResult:  true,
		Text:       "默认概要内容足够长以满足最少二十个字的要求用于通过校验。",
		Usage:      brain.Tokens{Input: 100, Output: 20},
		UsageKnown: true,
		NumTurns:   1,
	}
}

type testStager struct {
	mu   sync.Mutex
	sent []wake.StageInput
}

func (s *testStager) Stage(_ context.Context, _ *store.Tx, in wake.StageInput) (int, error) {
	s.mu.Lock()
	s.sent = append(s.sent, in)
	s.mu.Unlock()
	return len(in.Reply.Messages), nil
}
func (s *testStager) Kick() {}
func (s *testStager) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

type testChatAdmin struct{}

func (testChatAdmin) SetStatus(context.Context, core.ChatKey, store.ChatStatus, string) error {
	return nil
}

type testNotif struct{}

func (testNotif) SendSystem(context.Context, string) (string, error) { return "", nil }

type phaseAEnv struct {
	t      *testing.T
	ctx    context.Context
	db     *store.DB
	clock  *testClock
	cfg    config.Config
	reg    *brain.Registry
	eng    *brain.Engine
	ledger *usage.Ledger
	rt     *wake.RuntimeStore
	dig    *digest.Service
	bldr   *ctxbuild.Builder
	orch   *wake.Orchestrator
	stager *testStager
}

func boolP(v bool) *bool { return &v }

func newPhaseAEnv(t *testing.T, cfg config.Config, drivers ...brain.Driver) *phaseAEnv {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "phase_a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	clk := &testClock{t: time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)}
	ident := filepath.Join(t.TempDir(), "base.md")
	if err := os.WriteFile(ident, []byte("你是A小姐。"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}
	reg := brain.NewRegistry(drivers...)
	eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, reg)
	ledger := usage.New(db, usage.DefaultConfig(), clk, nil)
	rt := wake.NewRuntimeStore(db, cfg, reg, ledger, clk, nil)
	if err := rt.Init(ctx); err != nil {
		t.Fatal(err)
	}

	ccfg := ctxbuild.DefaultConfig()
	ccfg.IdentityPath = ident
	ccfg.NewMessages = 80 // 缩小新消息区段预算，让 8 条积压消息溢出进入 omitted 从而触发积压概要
	ccfg.Triggers = 60
	ccfg.TriggerEach = 60
	ccfg.DigestMinMsgs = 3
	ccfg.DigestMinTokens = 10
	ccfg.EarlierGroup = 1
	bldr := ctxbuild.New(db, ccfg, id, clk)
	dig := digest.New(db, eng, ledger, digest.DefaultConfig(), clk, nil)
	bldr.SetDigester(dig)

	stager := &testStager{}
	wcfg := wake.DefaultConfig()
	wcfg.Slots = 4
	orch := wake.New(wake.Deps{
		DB: db, Brain: eng, Runtime: rt, Builder: bldr, Ledger: ledger,
		Stager: stager, Identity: id, Clock: clk, Config: wcfg,
	})
	dig.AllowProd = rt.AllowProd
	dig.State = orch.BrainStates()

	return &phaseAEnv{
		t: t, ctx: ctx, db: db, clock: clk, cfg: cfg, reg: reg, eng: eng,
		ledger: ledger, rt: rt, dig: dig, bldr: bldr, orch: orch, stager: stager,
	}
}

// seedBacklogGroup 在指定群内写入足够触发积压概要的消息，并提交一条唤醒。
func (e *phaseAEnv) seedBacklogGroup(chat core.ChatKey) int64 {
	e.t.Helper()
	var lastSeq int64
	// 触发消息放在最后一条，使前 7 条较早消息溢出进 omitted
	if err := e.db.Write(e.ctx, func(tx *store.Tx) error {
		now := e.clock.Now()
		if err := store.Insert(e.ctx, tx, &store.Chat{Key: chat, Type: core.ChatGroup, DisplayName: "测试群", Status: store.ChatActive, StatusAt: now, FirstSeenAt: now}); err != nil {
			return err
		}
		for i := 1; i <= 10; i++ {
			txt := fmt.Sprintf("这是一条足够长的群聊积压消息编号%d用来撑满新消息区段预算从而让较早消息被省略并触发积压概要生成流程", i)
			m := store.Message{
				Chat: chat, PlatformID: fmt.Sprintf("%s-m-%d", chat, i),
				Sender: core.QQPerson(20000 + int64(i)), SenderName: fmt.Sprintf("群友%d", i),
				Kind: core.KindChat, Origin: "live",
				PlatformTime: now.Add(time.Duration(i) * time.Second),
				ReceivedAt:   now.Add(time.Duration(i) * time.Second),
				Text:         txt,
				Segments:     []core.Segment{{Type: "text", Data: map[string]any{"text": txt}}},
				Flags:        []string{},
			}
			if err := store.Insert(e.ctx, tx, &m); err != nil {
				return err
			}
			lastSeq = m.Seq
		}
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return lastSeq
}

func (e *phaseAEnv) enqueueAndRunOnce(chat core.ChatKey, msgSeq int64) {
	e.t.Helper()
	if _, err := e.orch.Enqueue(e.ctx, wake.Request{
		Chat:      chat,
		Kind:      wake.KindMention.Name,
		NotBefore: e.clock.Now().Add(-time.Second),
		Trigger:   store.Trigger{MsgSeq: msgSeq, Reason: "MENTION", RequestedAt: core.Millis(e.clock.Now().Add(-10 * time.Second))},
	}); err != nil {
		e.t.Fatal(err)
	}
	e.clock.Add(5 * time.Second)
	rctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.orch.Run(rctx)
	}()
	// 等待唤醒进入终态或延期
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ws, _ := store.List[store.Wake](e.ctx, e.db, "", 0, "chat = ?", string(chat))
		if len(ws) > 0 && ws[0].State != wake.StateQueued && ws[0].State != wake.StateRunning {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done
}

func apiCaps() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          false,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: true,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: false,
	}
}

func okChatReply(text string) func(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult {
	return func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
		if sink != nil {
			_ = sink.OnRequestUsage(req.Model, "call-0:r1", brain.Tokens{Input: 100, Output: 20})
		}
		return brain.InvokeResult{
			Delivered:  true,
			HasResult:  true,
			Text:       text,
			Usage:      brain.Tokens{Input: 100, Output: 20},
			UsageKnown: true,
			NumTurns:   1,
		}
	}
}

// TestDigestIndependentAdmission 验收 API-02：
// allow_prod=false、未注册、缺失 API Key（ReadyCheck 失败）、auth_failed 均须发 0 次请求且主聊天 A 正常回复；
// 离线 ScopeReplay 不受 allow_prod=false 阻断。
func TestDigestIndependentAdmission(t *testing.T) {
	cases := []struct {
		name      string
		allowB    bool
		registerB bool
		readyErr  error
		preFaultB string
	}{
		{"allow_prod_false", false, true, nil, ""},
		{"unregistered_b", true, false, nil, ""},
		{"missing_api_key", true, true, errors.New("缺少 API Key"), ""},
		{"auth_failed_b", true, true, nil, wake.BrainAuthFailed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Brain.Provider = "api:a"
			cfg.Brain.DigestProvider = "api:b"
			cfg.Brain.DigestModel = "m-b"
			cfg.Brain.API = map[string]config.APIBrainConfig{
				"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
				"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(tc.allowB), ModelChat: "m-b", ModelDigest: "m-b"},
			}
			drvA := &mockDriver{name: "api:a", caps: apiCaps(), invoke: okChatReply("你好呀")}
			drvB := &mockDriver{name: "api:b", caps: apiCaps(), readyErr: tc.readyErr}
			drvs := []brain.Driver{drvA}
			if tc.registerB {
				drvs = append(drvs, drvB)
			}
			env := newPhaseAEnv(t, cfg, drvs...)
			if tc.preFaultB != "" {
				_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
					return env.orch.BrainStates().ReportProvider(env.ctx, tx, "api:b", tc.preFaultB, "auth", time.Time{})
				})
			}

			chat := core.GroupChat(90001)
			seq := env.seedBacklogGroup(chat)
			env.enqueueAndRunOnce(chat, seq)

			if drvB.CallCount() != 0 {
				t.Fatalf("expected 0 requests to B, got %d", drvB.CallCount())
			}
			if drvA.CallCount() != 1 || env.stager.Count() != 1 {
				t.Fatalf("expected A to reply normally (calls=%d staged=%d)", drvA.CallCount(), env.stager.Count())
			}

			// 离线 ScopeReplay 不受 allow_prod=false 阻断
			if tc.name == "allow_prod_false" {
				out, err := env.dig.Digest(env.ctx, ctxbuild.DigestInput{
					ForAttempt: "rep_1", Scope: string(usage.ScopeReplay),
					Provider: "api:b", Model: "m-b", Independent: true,
					System: []byte("整理"), Prompt: []byte("甲：你好"),
				})
				if err != nil || out.Text == "" || drvB.CallCount() != 1 {
					t.Fatalf("expected ScopeReplay to bypass allow_prod=false: out=%+v err=%v calls=%d", out, err, drvB.CallCount())
				}
			}
		})
	}
}

// TestDigestFaultAttribution 验收 API-03 / R2-b：
// (a) 同驱动 A=A 发生 401/429/首轮代理建连失败 → 唤醒延期且 A 进入对应故障；
// (b) 独立驱动 聊天=A、概要=B，B 发生 401/带 Retry-After 的 429/首轮代理建连失败（Delivered=false）→
//     B 进入对应故障（代理用例账本结算 0），A 与共享状态保持 healthy，A 无概要正常回复；
// (c) B 预算不足（CTX_DIGEST_BUDGET）→ B 状态不变且探测位已清。
func TestDigestFaultAttribution(t *testing.T) {
	t.Run("same_provider_shared_fault_defers_wake", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			class     brain.ErrorClass
			delivered bool
			wantState string
		}{
			{"401", brain.ErrAuth, true, wake.BrainAuthFailed},
			{"429", brain.ErrRateLimited, true, wake.BrainLimited},
			{"proxy_dial_fail", brain.ErrProxyUnavailable, false, wake.BrainProxyDown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := config.Defaults()
				cfg.Brain.Provider = "api:a"
				cfg.Brain.API = map[string]config.APIBrainConfig{
					"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a", ModelDigest: "m-a"},
				}
				drvA := &mockDriver{
					name: "api:a", caps: apiCaps(),
					invoke: func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
						return brain.InvokeResult{Delivered: tc.delivered, ErrorClass: tc.class}
					},
				}
				env := newPhaseAEnv(t, cfg, drvA)
				chat := core.GroupChat(91001)
				seq := env.seedBacklogGroup(chat)
				env.enqueueAndRunOnce(chat, seq)

				psA, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
				if psA.State != tc.wantState {
					t.Fatalf("expected A state %s, got %+v", tc.wantState, psA)
				}
				if env.stager.Count() != 0 {
					t.Fatalf("expected wake deferred without reply, staged=%d", env.stager.Count())
				}
			})
		}
	})

	t.Run("independent_digest_b_fault_isolated_and_a_replies", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			class      brain.ErrorClass
			delivered  bool
			retryDelta time.Duration
			wantState  string
		}{
			{"b_401", brain.ErrAuth, true, 0, wake.BrainAuthFailed},
			{"b_429_retry_after", brain.ErrRateLimited, true, 90 * time.Second, wake.BrainLimited},
			{"b_proxy_undelivered_r2b", brain.ErrProxyUnavailable, false, 0, wake.BrainProxyDown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := config.Defaults()
				cfg.Brain.Provider = "api:a"
				cfg.Brain.DigestProvider = "api:b"
				cfg.Brain.DigestModel = "m-b"
				cfg.Brain.API = map[string]config.APIBrainConfig{
					"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
					"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b"},
				}
				drvA := &mockDriver{name: "api:a", caps: apiCaps(), invoke: okChatReply("没关系我直接回")}
				var env *phaseAEnv
				drvB := &mockDriver{
					name: "api:b", caps: apiCaps(),
					invoke: func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
						var rAt time.Time
						if tc.retryDelta > 0 {
							rAt = env.clock.Now().Add(tc.retryDelta)
						}
						return brain.InvokeResult{Delivered: tc.delivered, ErrorClass: tc.class, RetryAt: rAt}
					},
				}
				env = newPhaseAEnv(t, cfg, drvA, drvB)
				chat := core.GroupChat(91002)
				seq := env.seedBacklogGroup(chat)
				env.enqueueAndRunOnce(chat, seq)

				psB, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
				if psB.State != tc.wantState {
					t.Fatalf("expected B state %s, got %+v", tc.wantState, psB)
				}
				if tc.retryDelta > 0 && !psB.RetryAt.Equal(env.clock.Now().Add(tc.retryDelta)) {
					t.Fatalf("expected B RetryAt=%v, got %v", env.clock.Now().Add(tc.retryDelta), psB.RetryAt)
				}
				psA, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
				effA, _ := env.orch.BrainStates().Get(env.ctx)
				if psA.State != wake.BrainHealthy || effA.State != wake.BrainHealthy {
					t.Fatalf("expected A and shared healthy, got psA=%+v effA=%+v", psA, effA)
				}
				if env.stager.Count() != 1 {
					t.Fatalf("expected A to continue without digest and send reply, staged=%d", env.stager.Count())
				}
				// R2-b：首轮代理建连失败（Delivered=false）时，概要账本结算额必须为 0
				if !tc.delivered {
					ss, _ := store.List[store.Settlement](env.ctx, env.db, "", 0, "scope = ?", string(usage.ScopeDigest))
					if len(ss) != 1 || ss[0].Weighted != 0 || ss[0].Unknown {
						t.Fatalf("expected digest settlement weighted=0 unknown=false, got %+v", ss)
					}
				}
			})
		}
	})

	t.Run("b_local_budget_exhausted_keeps_state_and_clears_probe", func(t *testing.T) {
		cfg := config.Defaults()
		cfg.Brain.Provider = "api:a"
		cfg.Brain.DigestProvider = "api:b"
		cfg.Brain.API = map[string]config.APIBrainConfig{
			"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
			"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b"},
		}
		drvA := &mockDriver{name: "api:a", caps: apiCaps(), invoke: okChatReply("ok")}
		drvB := &mockDriver{name: "api:b", caps: apiCaps()}
		env := newPhaseAEnv(t, cfg, drvA, drvB)
		// 将 B 置为已到期 limited
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "rate_limited", env.clock.Now().Add(10*time.Second))
		})
		env.clock.Add(15 * time.Second)
		// 用 0 概要额度的独立账本触发 CTX_DIGEST_BUDGET
		lcfg := usage.DefaultConfig()
		lcfg.Limits[usage.ScopeDigest] = 1
		tinyLedger := usage.New(env.db, lcfg, env.clock, nil)
		dig := digest.New(env.db, env.eng, tinyLedger, digest.DefaultConfig(), env.clock, nil)
		dig.AllowProd = env.rt.AllowProd
		dig.State = env.orch.BrainStates()

		_, err := dig.Digest(env.ctx, ctxbuild.DigestInput{
			ForAttempt: "att_b", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true,
			System: []byte("整理"), Prompt: []byte("甲：你好"),
		})
		var de *ctxbuild.DigestError
		if !errors.As(err, &de) || de.Reason != "CTX_DIGEST_BUDGET" {
			t.Fatalf("expected CTX_DIGEST_BUDGET, got %v", err)
		}
		psB, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
		if psB.State != wake.BrainLimited || psB.ProbeAtt != "" {
			t.Fatalf("expected B state unchanged and probe_att empty, got %+v", psB)
		}
		if env.orch.BrainStates().IsDigestProbing("api:b") {
			t.Fatalf("expected in-memory digestProbing cleared after budget failure")
		}
	})
}

// TestDigestIndependentProbeAndStaleFence 验收 API-03 / R2-a 全部并发、确定性交错、超预算清理与代际栅栏。
func TestDigestIndependentProbeAndStaleFence(t *testing.T) {
	makeEnv := func(t *testing.T, fnB func(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult) (*phaseAEnv, *mockDriver, *mockDriver) {
		cfg := config.Defaults()
		cfg.Brain.Provider = "api:a"
		cfg.Brain.DigestProvider = "api:b"
		cfg.Brain.DigestModel = "m-b"
		cfg.Brain.API = map[string]config.APIBrainConfig{
			"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
			"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b"},
		}
		drvA := &mockDriver{name: "api:a", caps: apiCaps(), invoke: okChatReply("ok")}
		drvB := &mockDriver{name: "api:b", caps: apiCaps(), invoke: fnB}
		env := newPhaseAEnv(t, cfg, drvA, drvB)
		return env, drvA, drvB
	}

	// (a) 并发两个到期探测 → B 仅收 1 次，不写 probe_att；超时则推迟 5m 并清内存位
	t.Run("concurrent_expired_probe_single_flight_and_timeout_postpones_5m", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		env, _, drvB := makeEnv(t, func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			once.Do(func() { close(started) })
			<-release
			return brain.InvokeResult{Delivered: true, ErrorClass: brain.ErrTimeout}
		})
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "rate_limited", env.clock.Now().Add(10*time.Second))
		})
		env.clock.Add(15 * time.Second)

		in := ctxbuild.DigestInput{ForAttempt: "att_1", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true, System: []byte("整理"), Prompt: []byte("甲：你好")}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = env.dig.Digest(env.ctx, in)
		}()
		<-started

		// 验证不落盘占用 probe_att，且第二个并发概要被内存位直接挡下（发 0 请求）
		psDuring, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
		if psDuring.ProbeAtt != "" {
			t.Fatalf("independent digest must not write DB probe_att, got %q", psDuring.ProbeAtt)
		}
		if _, err := env.dig.Digest(env.ctx, in); err == nil {
			t.Fatalf("expected second concurrent digest skipped")
		}
		if drvB.CallCount() != 1 {
			t.Fatalf("expected single probe request to B, got %d", drvB.CallCount())
		}

		close(release)
		wg.Wait()

		psAfter, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
		wantRetry := env.clock.Now().Add(5 * time.Minute)
		if psAfter.State != wake.BrainLimited || !psAfter.RetryAt.Equal(wantRetry) {
			t.Fatalf("expected inconclusive probe postpone +5m (%v), got %+v", wantRetry, psAfter)
		}
		if env.orch.BrainStates().IsDigestProbing("api:b") {
			t.Fatalf("expected digestProbing cleared")
		}
	})

	// (b) 确定性交错 1：第一个探测返回新 429 并提交推迟后的 retry_at 后再放行第二个概要 → 第二个发 0 请求
	t.Run("interleaving1_no_stale_snapshot_double_probe", func(t *testing.T) {
		var env *phaseAEnv
		env, _, drvB := makeEnv(t, func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			return brain.InvokeResult{Delivered: true, ErrorClass: brain.ErrRateLimited, RetryAt: env.clock.Now().Add(2 * time.Minute)}
		})
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "rate_limited", env.clock.Now().Add(10*time.Second))
		})
		env.clock.Add(15 * time.Second)
		in := ctxbuild.DigestInput{ForAttempt: "att_1", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true, System: []byte("整理"), Prompt: []byte("甲：你好")}

		// 第 1 个概要完成后，新 retry_at 已提交且探测位已清
		_, _ = env.dig.Digest(env.ctx, in)
		// 放行第 2 个概要：在 db.Write 事务内读到最新 retry_at，不得重发探测
		_, _ = env.dig.Digest(env.ctx, in)
		if drvB.CallCount() != 1 {
			t.Fatalf("expected 0 extra probes after first committed new retry_at, total calls=%d", drvB.CallCount())
		}
	})

	// (c) 确定性交错 2：独立概要探测在途时 /brain use B 成功，且主聊天 gate 看到 IsDigestProbing(B)==true 暂不重复发探测；
	// 待旧探测退出并清标记后，主聊天正常准入。
	t.Run("interleaving2_switch_to_b_during_probe_coordinates_with_main_gate", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var probeCalls atomic.Int32
		env, _, drvB := makeEnv(t, func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			if probeCalls.Add(1) == 1 {
				close(started)
				<-release
			}
			return okChatReply("B回复你")(ctx, req, sink)
		})
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "rate_limited", env.clock.Now().Add(10*time.Second))
		})
		env.clock.Add(15 * time.Second)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = env.dig.Digest(env.ctx, ctxbuild.DigestInput{
				ForAttempt: "att_ind", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true,
				System: []byte("整理"), Prompt: []byte("甲：你好"),
			})
		}()
		<-started

		// 热切换 /brain use api:b 必须成功（不被 DB probe_att 阻塞）
		snap, err := env.orch.SwitchBrain(env.ctx, "api:b", wake.ModelOverrides{}, true, "ops")
		if err != nil || snap.Provider != "api:b" {
			t.Fatalf("SwitchBrain to B must succeed while independent digest probes: snap=%+v err=%v", snap, err)
		}

		// 触发主聊天唤醒：此时 IsDigestProbing("api:b") == true，主聊天 gate 应暂缓而不重复向 B 发探测
		chat := core.PrivateChat(10002)
		var msgSeq int64
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			m := store.Message{Chat: chat, PlatformID: "p-1", Sender: core.QQPerson(10002), Kind: core.KindChat, Origin: "live", PlatformTime: env.clock.Now(), ReceivedAt: env.clock.Now(),
				Text: "hi", Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "hi"}}}, Flags: []string{}}
			_ = store.Insert(env.ctx, tx, &m)
			msgSeq = m.Seq
			return nil
		})
		_, _ = env.orch.Enqueue(env.ctx, wake.Request{
			Chat: chat, Kind: wake.KindPrivate.Name, NotBefore: env.clock.Now().Add(-time.Second),
			Trigger: store.Trigger{MsgSeq: msgSeq, Reason: "PRIVATE", RequestedAt: core.Millis(env.clock.Now().Add(-10 * time.Second))},
		})
		env.clock.Add(5 * time.Second)
		rctx, cancel := context.WithTimeout(env.ctx, 120*time.Millisecond)
		env.orch.Run(rctx)
		cancel()
		if drvB.CallCount() != 1 {
			t.Fatalf("main chat gate must not send second concurrent probe to B while digestProbing=true, calls=%d", drvB.CallCount())
		}

		// 放行旧独立概要：因已切换到 B 且 gen 变化，旧概要被代际栅栏拦截并释放 digestProbing
		close(release)
		wg.Wait()
		if env.orch.BrainStates().IsDigestProbing("api:b") {
			t.Fatalf("expected digestProbing released")
		}

		// 现在主聊天再调度应能正常拿到 probe_att 并成功回复
		env.orch.Poke()
		rctx2, cancel2 := context.WithTimeout(env.ctx, 1500*time.Millisecond)
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			env.orch.Run(rctx2)
		}()
		deadline := time.Now().Add(1200 * time.Millisecond)
		for time.Now().Before(deadline) && env.stager.Count() == 0 {
			time.Sleep(15 * time.Millisecond)
		}
		cancel2()
		<-done2
		if env.stager.Count() != 1 {
			t.Fatalf("expected main chat on B to proceed after digest probe exited, staged=%d calls=%d", env.stager.Count(), drvB.CallCount())
		}
	})

	// (d) 超预算清理：到期 B 探测命中 ErrOverBudgetSignal → 保守结算、清探测位、probe_att==""、可热切 B
	t.Run("over_budget_cleans_probe_and_allows_switch", func(t *testing.T) {
		env, _, _ := makeEnv(t, func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			return brain.InvokeResult{Delivered: true, ErrorClass: brain.ErrOverBudget, LocalStop: "over_budget"}
		})
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "rate_limited", env.clock.Now().Add(10*time.Second))
		})
		env.clock.Add(15 * time.Second)
		_, _ = env.dig.Digest(env.ctx, ctxbuild.DigestInput{
			ForAttempt: "att_ob", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true,
			System: []byte("整理"), Prompt: []byte("甲：你好"),
		})
		ss, _ := store.List[store.Settlement](env.ctx, env.db, "", 0, "scope = ?", string(usage.ScopeDigest))
		if len(ss) != 1 || !ss[0].Unknown {
			t.Fatalf("expected conservative settlement unknown=true, got %+v", ss)
		}
		psB, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
		if psB.ProbeAtt != "" || env.orch.BrainStates().IsDigestProbing("api:b") {
			t.Fatalf("expected probe cleared, psB=%+v probing=%v", psB, env.orch.BrainStates().IsDigestProbing("api:b"))
		}
		if _, err := env.orch.SwitchBrain(env.ctx, "api:b", wake.ModelOverrides{}, true, "ops"); err != nil {
			t.Fatalf("SwitchBrain to B should not be blocked: %v", err)
		}
	})

	// (e) 旧版本/代际栅栏：B 的旧概要晚于状态版本递增返回，不得覆盖新状态与新 retry_at
	t.Run("stale_version_fence_preserves_newer_state", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		env, _, _ := makeEnv(t, func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			close(started)
			<-release
			return brain.InvokeResult{Delivered: true, ErrorClass: brain.ErrAuth}
		})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = env.dig.Digest(env.ctx, ctxbuild.DigestInput{
				ForAttempt: "att_old", Scope: string(usage.ScopeDigest), Provider: "api:b", Model: "m-b", Independent: true,
				System: []byte("整理"), Prompt: []byte("甲：你好"),
			})
		}()
		<-started

		// 在途期间推进 B 的状态版本（变为 limited + 新 retry_at）
		wantRetry := env.clock.Now().Add(15 * time.Minute)
		_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
			return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:b", "newer_limit", wantRetry)
		})
		psMid, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")

		close(release)
		wg.Wait()

		psFinal, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
		if psFinal.State != wake.BrainLimited || psFinal.Ver != psMid.Ver || !psFinal.RetryAt.Equal(wantRetry) {
			t.Fatalf("stale digest overwrote newer state: mid=%+v final=%+v", psMid, psFinal)
		}
	})
}

// TestDigestPostGateChecksActiveProWindow 验收 R2：
// A 支持限流窗口（SupportsRateLimitWindow=true），独立概要 B 运行期间另一条聊天把 A 的 Pro 推至 0.92，
// B 结束后断言概要后闸门按 WAKE_GATED_AFTER_DIGEST 拦住 A 的主请求，A 收到 0 次主请求。
func TestDigestPostGateChecksActiveProWindow(t *testing.T) {
	cfg := config.Defaults()
	cfg.Brain.Provider = "claude"
	cfg.Brain.Claude.AllowProd = boolP(true)
	cfg.Brain.DigestProvider = "api:b"
	cfg.Brain.DigestModel = "m-b"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b"},
	}
	aCaps := brain.Capabilities{
		SupportsResume:          true,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: true,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: true,
	}
	drvA := &mockDriver{name: "claude", caps: aCaps, invoke: okChatReply("不应该被调")}
	var env *phaseAEnv
	drvB := &mockDriver{
		name: "api:b", caps: apiCaps(),
		invoke: func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			// B 运行期间把 A 的 Pro 使用率推至 0.92（A 仍为 healthy）
			u := 0.92
			env.ledger.SaveRateLimitReport(ctx, "claude", "att_other", brain.RateLimitReport{
				WindowName: "five_hour", Status: "allowed_warning", Utilization: &u, ResetsAt: env.clock.Now().Add(time.Hour),
			})
			return brain.InvokeResult{
				Delivered: true, HasResult: true,
				Text:       "这是独立概要端点生成的完整群聊积压概要内容，长度满足二十字要求。",
				Usage:      brain.Tokens{Input: 100, Output: 20},
				UsageKnown: true,
				NumTurns:   1,
			}
		},
	}
	env = newPhaseAEnv(t, cfg, drvA, drvB)
	chat := core.GroupChat(92001)
	seq := env.seedBacklogGroup(chat)
	env.enqueueAndRunOnce(chat, seq)

	if drvB.CallCount() != 1 {
		t.Fatalf("expected B invoked once, got %d", drvB.CallCount())
	}
	if drvA.CallCount() != 0 {
		t.Fatalf("expected post-digest gate to block A (0 main calls), got %d", drvA.CallCount())
	}
	decs, _ := env.db.DecisionsByReason(env.ctx, "WAKE_DEFERRED")
	foundGated := false
	for _, d := range decs {
		if strings.Contains(fmt.Sprint(d.Detail), "gated") {
			foundGated = true
		}
	}
	if !foundGated {
		t.Fatalf("expected WAKE_DEFERRED with gated reason, got %+v", decs)
	}
}

// TestDigestTargetSwitchConsistency 验收 R2-c：
// 配置 digest_provider=api:b 与显式 digest_model / 缺省 digest_model 两组，依次在 A → B → A 切换，
// 断言 ResolveDigestTarget、chat_digests 缓存指纹与 BrainStatus 始终同源一致。
func TestDigestTargetSwitchConsistency(t *testing.T) {
	for _, explicitModel := range []string{"m-dig", ""} {
		t.Run("explicit_model="+explicitModel, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.Brain.Provider = "api:a"
			cfg.Brain.DigestProvider = "api:b"
			cfg.Brain.DigestModel = explicitModel
			cfg.Brain.API = map[string]config.APIBrainConfig{
				"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a", ModelDigest: "m-a-dig"},
				"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b-dig"},
			}
			drvA := &mockDriver{name: "api:a", caps: apiCaps(), invoke: okChatReply("ok")}
			drvB := &mockDriver{name: "api:b", caps: apiCaps(), invoke: okChatReply("ok")}
			env := newPhaseAEnv(t, cfg, drvA, drvB)

			wantModel := func(snap wake.RuntimeSnapshot) string {
				if explicitModel != "" {
					return explicitModel
				}
				if snap.Provider == "api:b" {
					return snap.ModelDigest
				}
				return "m-b-dig"
			}

			// 1. 初始在 A：Independent=true
			s1 := env.rt.Snapshot()
			dt1 := wake.ResolveDigestTarget(s1, env.rt.Config())
			bs1, err := env.orch.BrainStatus(env.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !dt1.Independent || dt1.Provider != "api:b" || dt1.Model != wantModel(s1) || bs1.DigestProvider != dt1.Provider || bs1.DigestModel != dt1.Model {
				t.Fatalf("step1 mismatch: dt=%+v bs=(%s,%s)", dt1, bs1.DigestProvider, bs1.DigestModel)
			}

			// 2. /brain use api:b（同时覆盖 ModelDigest 验证缺省分支取 snap.ModelDigest）
			s2, err := env.orch.SwitchBrain(env.ctx, "api:b", wake.ModelOverrides{Digest: "m-b-override"}, true, "ops")
			if err != nil {
				t.Fatal(err)
			}
			dt2 := wake.ResolveDigestTarget(s2, env.rt.Config())
			bs2, _ := env.orch.BrainStatus(env.ctx)
			if dt2.Independent || dt2.Provider != "api:b" || dt2.Model != wantModel(s2) || bs2.DigestProvider != dt2.Provider || bs2.DigestModel != dt2.Model {
				t.Fatalf("step2 mismatch: dt=%+v bs=(%s,%s)", dt2, bs2.DigestProvider, bs2.DigestModel)
			}

			// 3. /brain use api:a 切回 A：恢复 Independent=true
			s3, err := env.orch.SwitchBrain(env.ctx, "api:a", wake.ModelOverrides{}, true, "ops")
			if err != nil {
				t.Fatal(err)
			}
			dt3 := wake.ResolveDigestTarget(s3, env.rt.Config())
			bs3, _ := env.orch.BrainStatus(env.ctx)
			if !dt3.Independent || dt3.Provider != "api:b" || dt3.Model != wantModel(s3) || bs3.DigestProvider != dt3.Provider || bs3.DigestModel != dt3.Model {
				t.Fatalf("step3 mismatch: dt=%+v bs=(%s,%s)", dt3, bs3.DigestProvider, bs3.DigestModel)
			}
		})
	}
}

// TestRateLimitRetryAfterWriteback 验收 API-07 / R5：
// (1) 普通唤醒 429 + Retry-After: 90s → brain_provider_states[A].retry_at == now+90s，B 保持 healthy；
// (2) 无 Retry-After 连续 429 → 退避按 30m → 60m 递增；
// (3) R5 /check 入口返回带 Retry-After: 90s 的 429 → retry_at == now+90s（非 30m）、check_att 清空、B 不受影响。
func TestRateLimitRetryAfterWriteback(t *testing.T) {
	cfg := config.Defaults()
	cfg.Brain.Provider = "api:a"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
		"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b"},
	}

	var mode atomic.Int32 // 1 = 429+90s, 2 = 429 no header
	var env *phaseAEnv
	drvA := &mockDriver{
		name: "api:a", caps: apiCaps(),
		invoke: func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
			var rAt time.Time
			if mode.Load() == 1 {
				rAt = env.clock.Now().Add(90 * time.Second)
			}
			return brain.InvokeResult{Delivered: true, ErrorClass: brain.ErrRateLimited, RetryAt: rAt}
		},
	}
	drvB := &mockDriver{name: "api:b", caps: apiCaps(), invoke: okChatReply("B正常")}
	env = newPhaseAEnv(t, cfg, drvA, drvB)

	// (1) 普通唤醒 429 + Retry-After: 90s
	mode.Store(1)
	chat := core.PrivateChat(10002)
	var seq int64
	_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
		m := store.Message{Chat: chat, PlatformID: "rl-1", Sender: core.QQPerson(10002), Kind: core.KindChat, Origin: "live", PlatformTime: env.clock.Now(), ReceivedAt: env.clock.Now(),
			Text: "hi", Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "hi"}}}, Flags: []string{}}
		_ = store.Insert(env.ctx, tx, &m)
		seq = m.Seq
		return nil
	})
	env.enqueueAndRunOnce(chat, seq)

	psA, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
	psB, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
	want90 := env.clock.Now().Add(90 * time.Second)
	if psA.State != wake.BrainLimited || !psA.RetryAt.Equal(want90) {
		t.Fatalf("wake 429: expected A limited retry_at=%v, got %+v", want90, psA)
	}
	if psB.State != wake.BrainHealthy {
		t.Fatalf("expected B healthy, got %+v", psB)
	}

	// (2) 无 Retry-After 连续 429 → 退避 30m → 60m
	_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
		return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:a", "rate_limited", time.Time{})
	})
	psA1, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
	if !psA1.RetryAt.Equal(env.clock.Now().Add(30 * time.Minute)) {
		t.Fatalf("expected 30m backoff, got %v (now=%v)", psA1.RetryAt, env.clock.Now())
	}
	_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
		return env.orch.BrainStates().ReportLimitedProvider(env.ctx, tx, "api:a", "rate_limited", time.Time{})
	})
	psA2, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
	if !psA2.RetryAt.Equal(env.clock.Now().Add(60 * time.Minute)) {
		t.Fatalf("expected 60m backoff, got %v (now=%v)", psA2.RetryAt, env.clock.Now())
	}

	// (3) R5 /check 入口：将 A 恢复 healthy，再 StartCheck + Run 返回 429 + Retry-After: 90s
	_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
		_, err := env.orch.BrainStates().RecoverProvider(env.ctx, tx, "api:a", wake.BrainLimited, psA2.Ver)
		return err
	})
	mode.Store(1)
	cs, err := env.orch.StartCheck(env.ctx)
	if err != nil {
		t.Fatalf("StartCheck failed: %v", err)
	}
	_ = cs.Run(env.ctx)

	psACheck, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:a")
	psBCheck, _ := env.orch.BrainStates().GetProvider(env.ctx, "api:b")
	wantCheck90 := env.clock.Now().Add(90 * time.Second)
	if psACheck.State != wake.BrainLimited || !psACheck.RetryAt.Equal(wantCheck90) || psACheck.CheckAtt != "" {
		t.Fatalf("R5 /check 429: expected limited retry_at=%v check_att='', got %+v", wantCheck90, psACheck)
	}
	if psBCheck.State != wake.BrainHealthy {
		t.Fatalf("expected B unaffected, got %+v", psBCheck)
	}
}

// TestBrainStatusDynamicProvidersAndDigest 验收 API-08：
// 注册 api:a（auth_failed）与 api:b（healthy），配置 digest_provider="api:b", digest_model="m-digest"，
// 断言 BrainStatus 与 /brain status 格式化输出均完整展示两者状态及有效概要目标。
func TestBrainStatusDynamicProvidersAndDigest(t *testing.T) {
	cfg := config.Defaults()
	cfg.Brain.Provider = "api:a"
	cfg.Brain.DigestProvider = "api:b"
	cfg.Brain.DigestModel = "m-digest"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
		"b": {Dialect: "deepseek", BaseURL: "https://b.example/v1", AllowProd: boolP(true), ModelChat: "m-b", ModelDigest: "m-b-default"},
	}
	drvA := &mockDriver{name: "api:a", caps: apiCaps()}
	drvB := &mockDriver{name: "api:b", caps: apiCaps()}
	env := newPhaseAEnv(t, cfg, drvA, drvB)

	_ = env.db.Write(env.ctx, func(tx *store.Tx) error {
		return env.orch.BrainStates().ReportProvider(env.ctx, tx, "api:a", wake.BrainAuthFailed, "invalid_api_key", time.Time{})
	})

	view, err := env.orch.BrainStatus(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if view.DigestProvider != "api:b" || view.DigestModel != "m-digest" {
		t.Fatalf("unexpected digest target in BrainStatusView: %+v", view)
	}
	byName := map[string]wake.BrainProviderView{}
	for _, p := range view.Providers {
		byName[p.Provider] = p
	}
	if pA, ok := byName["api:a"]; !ok || !pA.Registered || pA.State != wake.BrainAuthFailed || pA.Reason != "invalid_api_key" {
		t.Fatalf("unexpected api:a view: %+v", byName["api:a"])
	}
	if pB, ok := byName["api:b"]; !ok || !pB.Registered || pB.State != wake.BrainHealthy {
		t.Fatalf("unexpected api:b view: %+v", byName["api:b"])
	}

	// 验证 /brain status 格式化渲染
	sw := ops.NewStatusWriter(env.db, filepath.Join(t.TempDir(), "status.json"), env.clock, nil)
	o := ops.New(env.db, testChatAdmin{}, ops.NewAlerter(env.db, testNotif{}, env.clock, nil), testNotif{}, sw, core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}, cfg, env.clock, nil)
	o.RegisterBrain(env.orch)
	out := o.Exec(env.ctx, ops.EntryLocal, []string{"brain", "status"}, "ctl")
	for _, want := range []string{"api:a", "auth_failed", "invalid_api_key", "api:b", "状态=healthy", "概要：api:b -> m-digest"} {
		if !strings.Contains(out, want) {
			t.Fatalf("/brain status missing %q:\n%s", want, out)
		}
	}
}

// TestProdGateBlocksDisallowProdAPI 回归 C01：
// 1) 空库初始化时活动端点 A 设为 allow_prod=false，正常唤醒不得发出主请求、不得暂存回复；
// 2) 既有库 brain_runtime 已指向 A，维护者撤销 A 的 allow_prod=false 重启后，同样不得发出主请求。
func TestProdGateBlocksDisallowProdAPI(t *testing.T) {
	t.Run("fresh_db_active_disallow_prod", func(t *testing.T) {
		cfg := config.Defaults()
		cfg.Brain.Provider = "api:a"
		cfg.Brain.API = map[string]config.APIBrainConfig{
			"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(false), ModelChat: "m-a"},
		}
		drvA := &mockDriver{
			name:   "api:a",
			caps:   apiCaps(),
			invoke: okChatReply("不应该发出"),
		}
		env := newPhaseAEnv(t, cfg, drvA)
		chat := core.GroupChat(90101)
		seq := env.seedBacklogGroup(chat)
		env.enqueueAndRunOnce(chat, seq)

		if got := drvA.CallCount(); got != 0 {
			t.Fatalf("C01 fresh_db: expected 0 upstream requests for allow_prod=false, got %d", got)
		}
		if got := env.stager.Count(); got != 0 {
			t.Fatalf("C01 fresh_db: expected 0 staged replies, got %d", got)
		}
	})

	t.Run("revoked_allow_prod_after_restart", func(t *testing.T) {
		// 先用 allow_prod=true 初始化数据库（模拟历史已保存 brain_runtime 指向 api:a）
		cfgBefore := config.Defaults()
		cfgBefore.Brain.Provider = "api:a"
		cfgBefore.Brain.API = map[string]config.APIBrainConfig{
			"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(true), ModelChat: "m-a"},
		}
		env1 := newPhaseAEnv(t, cfgBefore, &mockDriver{name: "api:a", caps: apiCaps()})
		chat := core.GroupChat(90102)
		seq := env1.seedBacklogGroup(chat)

		// 重启：同一数据库，把 api:a 的 allow_prod 撤销为 false
		cfgAfter := cfgBefore
		cfgAfter.Brain.API = map[string]config.APIBrainConfig{
			"a": {Dialect: "openai", BaseURL: "https://a.example/v1", AllowProd: boolP(false), ModelChat: "m-a"},
		}
		drvA := &mockDriver{
			name:   "api:a",
			caps:   apiCaps(),
			invoke: okChatReply("撤销后不应该发出"),
		}
		reg := brain.NewRegistry(drvA)
		eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, reg)
		rt := wake.NewRuntimeStore(env1.db, cfgAfter, reg, env1.ledger, env1.clock, nil)
		if err := rt.Init(env1.ctx); err != nil {
			t.Fatal(err)
		}
		if got := rt.Snapshot().Provider; got != "api:a" {
			t.Fatalf("expected persisted provider api:a, got %q", got)
		}
		stager := &testStager{}
		orch := wake.New(wake.Deps{
			DB: env1.db, Brain: eng, Runtime: rt, Builder: env1.bldr, Ledger: env1.ledger,
			Stager: stager, Identity: core.Identity{SelfQQ: 10001, MaintainerQQ: 10002},
			Config: wake.DefaultConfig(), Clock: env1.clock,
		})
		env2 := &phaseAEnv{
			t: t, ctx: env1.ctx, db: env1.db, clock: env1.clock, cfg: cfgAfter,
			reg: reg, eng: eng, ledger: env1.ledger, rt: rt, dig: env1.dig,
			bldr: env1.bldr, orch: orch, stager: stager,
		}
		env2.enqueueAndRunOnce(chat, seq)

		if got := drvA.CallCount(); got != 0 {
			t.Fatalf("C01 revoked_restart: expected 0 upstream requests, got %d", got)
		}
		if got := stager.Count(); got != 0 {
			t.Fatalf("C01 revoked_restart: expected 0 staged replies, got %d", got)
		}
	})
}

func TestExplicitDigestBoundToOwner(t *testing.T) {
	cfg := config.Defaults()
	cfg.Brain.Antigravity.AllowProd = boolP(true)
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"b": {APIKeyEnv: "B_KEY", Dialect: "openai", BaseURL: "https://example.com/v1", AllowProd: boolP(true), ModelChat: "default"},
	}
	cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "antigravity", Model: "main"}
	cfg.Brain.Roles.Digest = config.RoleTarget{Provider: "api:b", Model: "digest-only"}
	a := &mockDriver{name: "antigravity", caps: brain.Capabilities{}, invoke: okChatReply("你好")}
	var model atomic.Value
	b := &mockDriver{name: "api:b", caps: apiCaps(), invoke: func(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
		model.Store(req.Model)
		return okChatReply("这是独立概要驱动生成的内容，足够长并且可以用于后续的聊天。")(ctx, req, sink)
	}}
	env := newPhaseAEnv(t, cfg, a, b)
	snap := env.rt.Snapshot()
	if wake.ResolveDigestTarget(snap, cfg, "api:b").Independent || !wake.ResolveDigestTarget(snap, cfg, "antigravity").Independent {
		t.Fatal("wrong owner")
	}
	chat := core.GroupChat(90001)
	env.enqueueAndRunOnce(chat, env.seedBacklogGroup(chat))
	if b.CallCount() != 1 || model.Load() != "digest-only" || a.CallCount() != 1 {
		t.Fatal(b.CallCount(), model.Load(), a.CallCount())
	}
}
