package digest

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type fakeRunner struct {
	specs []brain.RunSpec
	res   brain.Result
}

func (f *fakeRunner) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	f.specs = append(f.specs, spec)
	if spec.Usage != nil {
		_ = spec.Usage.MarkDelivering(ctx, 0)
		_ = spec.Usage.Request(ctx, 0, spec.Model, "m1", brain.Tokens{Input: 1000, Output: 50})
		_ = spec.Usage.RunEnd(ctx, 0, brain.Tokens{Input: 1000, Output: 50}, nil, f.res.OK)
	}
	r := f.res
	if len(r.Runs) == 0 {
		r.Runs = []brain.RunRecord{{Delivered: true, UsageKnown: f.res.OK, ResultJSON: []byte(`{"x":1}`), Usage: brain.Tokens{Input: 1000, Output: 50}}}
	}
	return r
}

func setup(t *testing.T, res brain.Result) (*Service, *fakeRunner, *store.DB, *usage.Ledger) {
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	l := usage.New(db, usage.DefaultConfig(), nil, nil)
	r := &fakeRunner{res: res}
	return New(db, r, l, DefaultConfig(), nil, nil), r, db, l
}

var in = ctxbuild.DigestInput{ForAttempt: "att_1", Scope: string(usage.ScopeDigest), Model: "claude-haiku-5-5", System: []byte("整理"), Prompt: []byte("甲：你好")}

func open(t *testing.T, db *store.DB) int64 {
	n, _ := store.Count[store.Reservation](context.Background(), db, "state = ?", "open")
	return n
}

// 成功：haiku、一轮、不保留会话、输出上限 2048；自己的编号和预留；运行有记录，预留已结算
func TestDigestRun(t *testing.T) {
	s, r, db, _ := setup(t, brain.Result{OK: true, Text: "大家在聊天气。"})
	out, err := s.Digest(context.Background(), in)
	if err != nil || out.Text != "大家在聊天气。" || out.RunID[:4] != "dig_" {
		t.Fatalf("%+v %v", out, err)
	}
	sp := r.specs[0]
	if sp.Model != "claude-haiku-5-5" || !sp.Raw || !sp.NoPersist || sp.MaxTurns != 1 || sp.MaxOutputTokens != 2048 || len(sp.Tools) != 0 || sp.Att != out.RunID {
		t.Fatalf("%+v", sp)
	}
	rs, _ := store.List[store.Reservation](context.Background(), db, "", 0, "")
	if len(rs) != 1 || rs[0].AttID != out.RunID || rs[0].Scope != "digest" || rs[0].OutCap != 2048 || rs[0].State == "open" {
		t.Fatalf("%+v", rs)
	}
	if n, _ := store.Count[store.AttemptRun](context.Background(), db, "att_id = ?", out.RunID); n != 1 {
		t.Fatal("run not recorded")
	}
}

// 失败的三类（04 §4.7.6）：局部失败只是没有概要；共享故障带上类别；自己的配置错误停用并只通知一次。每种都结算
func TestDigestFailureClasses(t *testing.T) {
	for class, want := range map[brain.ErrorClass]ctxbuild.DigestError{
		brain.ErrTimeout:          {Reason: "CTX_DIGEST_TIMEOUT", Provider: "claude", Invoked: true},
		brain.ErrServer:           {Class: brain.ErrServer, Reason: "CTX_DIGEST_FAILED", Provider: "claude", Invoked: true},
		brain.ErrAuth:             {Reason: "CTX_DIGEST_FAILED", Shared: brain.ErrAuth, Provider: "claude", Invoked: true},
		brain.ErrRateLimited:      {Reason: "CTX_DIGEST_FAILED", Shared: brain.ErrRateLimited, Provider: "claude", Invoked: true},
		brain.ErrProxyUnavailable: {Reason: "CTX_DIGEST_FAILED", Shared: brain.ErrProxyUnavailable, Provider: "claude", Invoked: true},
	} {
		s, _, db, _ := setup(t, brain.Result{ErrorClass: class})
		_, err := s.Digest(context.Background(), in)
		var de *ctxbuild.DigestError
		if !errors.As(err, &de) || *de != want || open(t, db) != 0 {
			t.Fatalf("%s: %+v open %d", class, de, open(t, db))
		}
	}
	s, r, db, _ := setup(t, brain.Result{ErrorClass: brain.ErrConfig})
	disabled := 0
	s.OnDisabled = func(context.Context, string) { disabled++ }
	for i := 0; i < 2; i++ {
		_, err := s.Digest(context.Background(), in)
		var de *ctxbuild.DigestError
		if !errors.As(err, &de) || de.Reason != "CTX_DIGEST_DISABLED" || de.Shared != "" {
			t.Fatalf("%+v", de)
		}
	}
	if disabled != 1 || len(r.specs) != 1 || open(t, db) != 0 {
		t.Fatalf("disabled %d runs %d", disabled, len(r.specs))
	}
}

// 准入：Pro 使用率 0.75 起、额度不足时不调用
func TestDigestAdmission(t *testing.T) {
	s, r, db, _ := setup(t, brain.Result{OK: true, Text: "x"})
	u := 0.8
	_ = db.Write(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertProWindow(context.Background(), store.ProWindow{Name: "five_hour", Utilization: &u, Status: "allowed", ObservedAt: s.clock.Now(), ResetsAt: s.clock.Now().Add(3600e9)})
	})
	_, err := s.Digest(context.Background(), in)
	var de *ctxbuild.DigestError
	if !errors.As(err, &de) || de.Reason != "CTX_DIGEST_PRO_BRAKE" || de.Invoked || len(r.specs) != 0 {
		t.Fatalf("%+v", de)
	}
	cfg := usage.DefaultConfig()
	cfg.Limits[usage.ScopeDigest] = 100
	db2, _ := store.Open(context.Background(), filepath.Join(t.TempDir(), "b.db"))
	defer db2.Close()
	r2 := &fakeRunner{}
	s2 := New(db2, r2, usage.New(db2, cfg, nil, nil), DefaultConfig(), nil, nil)
	_, err = s2.Digest(context.Background(), in)
	var insufficient *usage.ErrInsufficient
	if !errors.As(err, &insufficient) || !errors.As(err, &de) || de.Reason != "CTX_DIGEST_BUDGET" || len(r2.specs) != 0 {
		t.Fatalf("%+v", de)
	}
}

func TestDigestAdmissionWriteFailureRollsBack(t *testing.T) {
	s, r, db, _ := setup(t, brain.Result{OK: true})
	writeErr := errors.New("session update failed")
	input := in
	input.OnReserved = func(*store.Tx) error { return writeErr }
	_, err := s.Digest(t.Context(), input)
	var de *ctxbuild.DigestError
	if !errors.Is(err, writeErr) || !errors.As(err, &de) || de.Reason != "CTX_DIGEST_FAILED" || len(r.specs) != 0 {
		t.Fatalf("err=%v calls=%d", err, len(r.specs))
	}
	if n, err := store.Count[store.Reservation](t.Context(), db, ""); err != nil || n != 0 {
		t.Fatalf("reservations=%d err=%v", n, err)
	}
}

type softCapDriver struct{}

func (softCapDriver) Name() string { return "antigravity" }
func (softCapDriver) Capabilities() brain.Capabilities {
	return brain.Capabilities{SupportsResume: true, SupportsSystemFile: true, SupportsHardOutCap: false}
}
func (softCapDriver) ReadyCheck() error                { return nil }
func (softCapDriver) CheckHealth(context.Context) error { return nil }
func (softCapDriver) Invoke(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult {
	return brain.InvokeResult{}
}

type capRunner struct {
	fakeRunner
	reg *brain.Registry
}

func (c *capRunner) Registry() *brain.Registry { return c.reg }

func TestDigestAllowSoftOutCapAndTimeout(t *testing.T) {
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "soft.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	reg := brain.NewRegistry(softCapDriver{})
	r := &capRunner{fakeRunner: fakeRunner{res: brain.Result{OK: true, Text: `{"summary":"ok"}`}}, reg: reg}
	s := New(db, r, usage.New(db, usage.DefaultConfig(), nil, nil), DefaultConfig(), nil, nil)

	// 默认不允许软输出上限（积压概要路径保持跳过）
	base := ctxbuild.DigestInput{ForAttempt: "att_soft", Scope: string(usage.ScopeDigest), Provider: "antigravity", Model: "gemini-4-hydrogen-low", System: []byte("s"), Prompt: []byte("p")}
	if _, err := s.Digest(t.Context(), base); err == nil || len(r.specs) != 0 {
		t.Fatalf("expected skip without AllowSoftOutCap, err=%v calls=%d", err, len(r.specs))
	} else {
		var de *ctxbuild.DigestError
		if !errors.As(err, &de) || de.Reason != "CTX_DIGEST_SKIPPED" {
			t.Fatalf("unexpected err: %v", err)
		}
	}

	// 开启 AllowSoftOutCap + 自定义超时（summarize 路径兼容 agy）
	soft := base
	soft.AllowSoftOutCap = true
	soft.Timeout = 60 * time.Second
	out, err := s.Digest(t.Context(), soft)
	if err != nil || out.Text != `{"summary":"ok"}` || len(r.specs) != 1 {
		t.Fatalf("out=%+v err=%v calls=%d", out, err, len(r.specs))
	}
	if rem := time.Until(r.specs[0].Deadline); rem < 50*time.Second || rem > 65*time.Second {
		t.Fatalf("expected ~60s deadline, got %v", rem)
	}
}

func TestDisabledScopedToConnection(t *testing.T) {
	s, runner, _, _ := setup(t, brain.Result{ErrorClass: brain.ErrConfig})
	input := in
	input.Binding.Identity = "endpoint-a/1"
	for range 2 {
		_, _ = s.Digest(context.Background(), input)
	}
	runner.res = brain.Result{OK: true, Text: "恢复"}
	input.Binding.Identity = "endpoint-b/2"
	if _, err := s.Digest(context.Background(), input); err != nil || len(runner.specs) != 2 {
		t.Fatal(err, len(runner.specs))
	}
}
