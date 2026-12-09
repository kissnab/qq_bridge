package wake

import (
	"context"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
)

type stubDriver struct {
	name      string
	caps      brain.Capabilities
	readyErr  error
	healthErr error
}

func (d *stubDriver) Name() string                 { return d.name }
func (d *stubDriver) Capabilities() brain.Capabilities { return d.caps }
func (d *stubDriver) ReadyCheck() error            { return d.readyErr }
func (d *stubDriver) CheckHealth(context.Context) error {
	return d.healthErr
}
func (d *stubDriver) Invoke(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult {
	return brain.InvokeResult{}
}

func fullCaps() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          true,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: true,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: true,
	}
}

func boolPtr(v bool) *bool { return &v }

func multiCfg(allowAgy bool) config.Config {
	cfg := config.Defaults()
	cfg.Brain.Provider = "claude"
	cfg.Brain.Claude.AllowProd = boolPtr(true)
	cfg.Brain.Antigravity.AllowProd = boolPtr(allowAgy)
	return cfg
}

func TestRuntimeSwitchAndReload(t *testing.T) {
	f := setup(t)
	reg := brain.NewRegistry(
		&stubDriver{name: "claude", caps: fullCaps()},
		&stubDriver{name: "antigravity", caps: brain.Capabilities{SupportsResume: true}},
	)

	// allow_prod = false 时拒绝切换
	rtBlocked := NewRuntimeStore(f.db, multiCfg(false), reg, f.o.d.Ledger, f.o.d.Clock, nil)
	if err := rtBlocked.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rtBlocked.Switch(f.ctx, "antigravity", ModelOverrides{}, false, "test"); err == nil {
		t.Fatal("expected allow_prod=false switch to fail")
	}

	// allow_prod = true 时成功切换并触发回调
	var switched int
	var cleared []string
	rt := NewRuntimeStore(f.db, multiCfg(true), reg, f.o.d.Ledger, f.o.d.Clock, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	rt.SetHooks(
		func(from, to RuntimeSnapshot) {
			switched++
			if to.Gen != from.Gen+1 {
				t.Fatalf("unexpected hook gen %+v -> %+v", from, to)
			}
		},
		func(prov, model string) { cleared = append(cleared, prov+":"+model) },
	)

	snap, err := rt.Switch(f.ctx, "agy", ModelOverrides{Chat: "gemini-2.5-pro"}, false, "ops")
	if err != nil {
		t.Fatalf("switch failed: %v", err)
	}
	if snap.Provider != "antigravity" || snap.Gen != 2 || snap.ModelChat != "gemini-2.5-pro" || switched != 1 {
		t.Fatalf("unexpected snap=%+v switched=%d", snap, switched)
	}

	// 验证同驱动改模型保留 auth_failed，但触发 digest clear 回调
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		return f.o.brain.ReportProvider(f.ctx, tx, "antigravity", BrainAuthFailed, "auth", time.Time{})
	})
	if _, err := rt.Switch(f.ctx, "antigravity", ModelOverrides{Chat: "gemini-2.5-flash", Digest: "gemini-3-flash"}, true, "ops"); err != nil {
		t.Fatal(err)
	}
	if ps, _ := f.o.brain.GetProvider(f.ctx, "antigravity"); ps.State != BrainAuthFailed {
		t.Fatalf("auth_failed should be preserved across model update, got %+v", ps)
	}
	if len(cleared) != 2 {
		t.Fatalf("expected digest clear callbacks for old+new digest models, got %v", cleared)
	}

	// Reload 回到 config.toml 默认驱动与模型
	reloaded, err := rt.Reload(f.ctx, false)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	claudeProf, _ := multiCfg(true).BrainProfileFor("claude")
	if reloaded.Provider != "claude" || reloaded.Gen != 4 || reloaded.ModelChat != claudeProf.ModelChat {
		t.Fatalf("unexpected reloaded snap: %+v", reloaded)
	}
}

func TestRuntimeSwitchBlockedByLeaseAndIsolation(t *testing.T) {
	f := setup(t)
	reg := brain.NewRegistry(
		&stubDriver{name: "claude", caps: fullCaps()},
		&stubDriver{name: "antigravity", caps: brain.Capabilities{SupportsResume: true}},
	)
	rt := NewRuntimeStore(f.db, multiCfg(true), reg, f.o.d.Ledger, f.o.d.Clock, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.o.rt = rt
	f.o.brain.rt = rt

	// A(claude) 上存在 probe_att 时禁止切换
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := f.o.brain.ReportLimitedProvider(f.ctx, tx, "claude", "rate_limited", time.Now().Add(time.Hour)); err != nil {
			return err
		}
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"probe_att": "att_lease"}, "provider = ?", "claude")
		return err
	})
	if _, err := rt.Switch(f.ctx, "antigravity", ModelOverrides{}, false, "ops"); err == nil {
		t.Fatal("expected switch to fail while probe lease is active")
	}

	// 释放 probe_att 后切换到 B(antigravity)，A 的 limited/auth_failed 不阻断 B
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"probe_att": ""}, "provider = ?", "claude"); err != nil {
			return err
		}
		if err := f.o.brain.ReportProvider(f.ctx, tx, "claude", BrainAuthFailed, "auth", time.Time{}); err != nil {
			return err
		}
		u := 1.0
		return tx.UpsertProWindow(f.ctx, store.ProWindow{Provider: "claude", Name: "five_hour", Utilization: &u, Status: "rejected", ObservedAt: time.Now(), ResetsAt: time.Now().Add(time.Hour)})
	})
	if _, err := rt.Switch(f.ctx, "antigravity", ModelOverrides{}, false, "ops"); err != nil {
		t.Fatal(err)
	}
	if eff, _ := f.o.brain.Get(f.ctx); eff.State != BrainHealthy {
		t.Fatalf("expected antigravity effective state healthy while claude is auth_failed, got %+v", eff)
	}

	// 切回 A(claude) 后恢复到 A 自己的 auth_failed，且 /check 通过后因 Pro rejected 恢复到 limited
	if _, err := rt.Switch(f.ctx, "claude", ModelOverrides{}, false, "ops"); err != nil {
		t.Fatal(err)
	}
	if eff, _ := f.o.brain.Get(f.ctx); eff.State != BrainAuthFailed {
		t.Fatalf("expected claude effective state auth_failed after switch back, got %+v", eff)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		cur, _ := f.o.brain.getProvider(f.ctx, tx, "claude")
		ok, err := f.o.brain.RecoverProvider(f.ctx, tx, "claude", BrainAuthFailed, cur.Ver)
		if !ok || err != nil {
			t.Fatalf("recover failed: ok=%v err=%v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if eff, _ := f.o.brain.Get(f.ctx); eff.State != BrainLimited {
		t.Fatalf("expected claude auth_failed recovery with active rejected window to land on limited, got %+v", eff)
	}

	// Gen fencing：gen=1 的晚到错误不能把 gen=3 的 claude 重新打坏；但 gen=2 的 antigravity 失败可以记到 antigravity 行
	f.o.reportClass(f.ctx, "claude", 1, brain.ErrAuth, time.Time{})
	if eff, _ := f.o.brain.Get(f.ctx); eff.State != BrainLimited {
		t.Fatalf("stale gen=1 error poisoned gen=3 claude: %+v", eff)
	}
	f.o.reportClass(f.ctx, "antigravity", 2, brain.ErrAuth, time.Time{})
	if ps, _ := f.o.brain.GetProvider(f.ctx, "antigravity"); ps.State != BrainAuthFailed {
		t.Fatalf("expected failure for non-active provider antigravity to be recorded on its row, got %+v", ps)
	}
}
