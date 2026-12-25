package brain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type recUsage struct {
	mu          sync.Mutex
	delivering  []int
	cancelled   []int
	requests    []string
	retries     int
	ends        []Tokens
	endTotals   []Tokens
	endKnowns   []bool
	corrections int
	failAt      int
	failCorr    bool
	failEnd     bool
}

func (u *recUsage) MarkDelivering(_ context.Context, run int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.delivering = append(u.delivering, run)
	return nil
}

func (u *recUsage) CancelDelivering(_ context.Context, run int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cancelled = append(u.cancelled, run)
	return nil
}

func (u *recUsage) Correction(context.Context, int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.corrections++
	if u.failCorr {
		return errors.New("校正额度不足")
	}
	return nil
}

func (u *recUsage) Request(_ context.Context, _ int, _, id string, _ Tokens) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = append(u.requests, id)
	if u.failAt > 0 && len(u.requests) >= u.failAt {
		return ErrOverBudgetSignal
	}
	return nil
}

func (u *recUsage) Retry(context.Context, int) error {
	u.mu.Lock()
	u.retries++
	u.mu.Unlock()
	return nil
}

func (u *recUsage) RateLimit(context.Context, int, RateLimitReport) {}

func (u *recUsage) RunEnd(_ context.Context, _ int, t Tokens, _ ModelUsage, known bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ends = append(u.ends, t)
	u.endKnowns = append(u.endKnowns, known)
	if u.failEnd {
		return errors.New("db write error")
	}
	return nil
}

func (u *recUsage) RunEndTotal(_ context.Context, _ int, _ string, delta Tokens, known bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.endTotals = append(u.endTotals, delta)
	u.endKnowns = append(u.endKnowns, known)
	if u.failEnd {
		return errors.New("db write error")
	}
	return nil
}

type fakeDriver struct {
	name string
	caps Capabilities
	fn   func(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult
	reqs []InvokeRequest
}

func (d *fakeDriver) Name() string               { return d.name }
func (d *fakeDriver) Capabilities() Capabilities { return d.caps }
func (d *fakeDriver) ReadyCheck() error          { return nil }
func (d *fakeDriver) CheckHealth(context.Context) error {
	return nil
}
func (d *fakeDriver) Invoke(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult {
	d.reqs = append(d.reqs, req)
	return d.fn(ctx, req, sink)
}

func newEngineEnv(t *testing.T, caps Capabilities, fn func(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult) (*Engine, *fakeDriver, *recUsage) {
	t.Helper()
	drv := &fakeDriver{name: "mock", caps: caps, fn: fn}
	e := NewEngine(EngineConfig{
		AttemptRoot: filepath.Join(t.TempDir(), "wakes"),
		MinFixTime:  100 * time.Millisecond,
		GatewayURL:  "http://127.0.0.1:1/mcp",
		ToolTimeout: time.Second,
	}, NewRegistry(drv))
	return e, drv, &recUsage{}
}

func baseSpec(u *recUsage) RunSpec {
	return RunSpec{
		Provider:       "mock",
		Wak:            "wak_1",
		Att:            "att_1",
		Model:          "m-1",
		SystemPrompt:   []byte("系统"),
		Prompt:         []byte("你好"),
		Deadline:       time.Now().Add(10 * time.Second),
		MaxTurns:       8,
		ChineseContext: true,
		Usage:          u,
	}
}

func TestEngineSuccessAndFiles(t *testing.T) {
	e, drv, u := newEngineEnv(t, Capabilities{SupportsResume: true, SupportsPerRequestUsage: true}, func(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		_ = sink.OnRequestUsage(req.Model, "m1", Tokens{Input: 10, Output: 5})
		_ = sink.OnRequestUsage(req.Model, "m1", Tokens{Input: 10, Output: 5}) // 去重
		return InvokeResult{ExternalSessionID: "ext_1", Text: "好呀\n[引用 m3] 对", HasResult: true, NumTurns: 1, Usage: Tokens{Input: 10, Output: 5}, UsageKnown: true, Delivered: true}
	})
	res := e.Run(context.Background(), baseSpec(u))
	if !res.OK || res.Provider != "mock" || res.ClaudeSessionID != "ext_1" || len(res.Reply.Messages) != 2 {
		t.Fatalf("%+v", res)
	}
	if len(u.requests) != 1 || len(u.delivering) != 1 || len(u.ends) != 1 || !res.Runs[0].UsageKnown {
		t.Fatalf("usage=%+v run=%+v", u, res.Runs[0])
	}
	if _, err := os.Stat(filepath.Join(drv.reqs[0].AttemptDir, "system.md")); err != nil {
		t.Fatal(err)
	}
}

func TestEngineFormatFixAndGate(t *testing.T) {
	e, drv, u := newEngineEnv(t, Capabilities{SupportsResume: true, SupportsPerRequestUsage: true}, func(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		txt := "[沉默]\n其实想说"
		if req.RunNo == 1 {
			txt = "好"
		}
		return InvokeResult{ExternalSessionID: "ext_1", Text: txt, HasResult: true, NumTurns: 1, UsageKnown: true, Delivered: true}
	})
	res := e.Run(context.Background(), baseSpec(u))
	if !res.OK || len(res.Runs) != 2 || res.Runs[0].InvalidRule != "silent_and_messages" || drv.reqs[1].ExternalSessionID != "ext_1" {
		t.Fatalf("%+v", res)
	}

	// 不支持续接的驱动不启动增量校正
	e2, drv2, u2 := newEngineEnv(t, Capabilities{SupportsResume: false}, func(ctx context.Context, req InvokeRequest, _ InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		return InvokeResult{ExternalSessionID: "ext_1", Text: "[沉默]\n其实想说", HasResult: true, NumTurns: 1, UsageKnown: true, Delivered: true}
	})
	res2 := e2.Run(context.Background(), baseSpec(u2))
	if res2.OK || res2.ErrorClass != ErrInvalidOutput || len(drv2.reqs) != 1 {
		t.Fatalf("%+v", res2)
	}
}

func TestEngineNonStreamingTotalAndFailures(t *testing.T) {
	// 非逐请求驱动：RunEndTotal 成功标记 UsageKnown=true；写库失败则保持 UsageKnown=false
	e, _, u := newEngineEnv(t, Capabilities{SupportsPerRequestUsage: false}, func(ctx context.Context, req InvokeRequest, _ InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		return InvokeResult{Text: "收到", Usage: Tokens{Input: 20, Output: 8}, UsageKnown: true, Delivered: true}
	})
	sp := baseSpec(u)
	sp.Raw = true
	res := e.Run(context.Background(), sp)
	if !res.OK || len(u.endTotals) != 1 || u.endTotals[0].Output != 8 || res.UsageUnknown() {
		t.Fatalf("res=%+v u=%+v", res, u)
	}

	u.failEnd = true
	res2 := e.Run(context.Background(), sp)
	if !res2.UsageUnknown() {
		t.Fatal("RunEndTotal failed but UsageUnknown=false")
	}

	// 未交付（如 spawn_failed）触发 CancelDelivering
	e3, _, u3 := newEngineEnv(t, Capabilities{}, func(ctx context.Context, req InvokeRequest, _ InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		return InvokeResult{ErrorClass: ErrSpawnFailed, Delivered: false}
	})
	res3 := e3.Run(context.Background(), baseSpec(u3))
	if res3.ErrorClass != ErrSpawnFailed || len(u3.cancelled) != 1 || res3.UsageUnknown() {
		t.Fatalf("res3=%+v u3=%+v", res3, u3)
	}
}

func TestNoPersistForbidsFormatFix(t *testing.T) {
	e, drv, u := newEngineEnv(t, Capabilities{SupportsResume: true, SupportsPerRequestUsage: true}, func(ctx context.Context, req InvokeRequest, _ InvokeSink) InvokeResult {
		_ = req.BeforeDeliver(ctx, req.RunNo)
		return InvokeResult{ExternalSessionID: "ext", Text: "[沉默]\n还有话", HasResult: true, NumTurns: 1, UsageKnown: true, Delivered: true}
	})
	spec := baseSpec(u)
	spec.NoPersist = true
	res := e.Run(t.Context(), spec)
	if res.OK || res.ErrorClass != ErrInvalidOutput || len(drv.reqs) != 1 || !drv.reqs[0].NoPersist {
		t.Fatalf("%+v", res)
	}
}
