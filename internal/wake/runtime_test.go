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
	f.o.rt, f.o.brain = rt, rt.states
	initial := rt.Snapshot()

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

	other := rt.Snapshot()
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

	// 状态版本围栏：gen=1 的晚到错误不能把 gen=3 的 claude 重新打坏；但 gen=2 的 antigravity 失败可以记到 antigravity 行
	f.o.reportClass(f.ctx, initial, brain.ErrAuth, time.Time{})
	if eff, _ := f.o.brain.Get(f.ctx); eff.State != BrainLimited {
		t.Fatalf("stale gen=1 error poisoned gen=3 claude: %+v", eff)
	}
	f.o.reportClass(f.ctx, other, brain.ErrAuth, time.Time{})
	if ps, _ := f.o.brain.GetProvider(f.ctx, "antigravity"); ps.State != BrainAuthFailed {
		t.Fatalf("expected failure for non-active provider antigravity to be recorded on its row, got %+v", ps)
	}
}

func TestRolesInitProjectionAndLegacyRestart(t *testing.T) {
	f := setup(t)
	cfg := multiCfg(true)
	start := func() *RuntimeStore {
		t.Helper()
		rt := NewRuntimeStore(f.db, cfg, nil, nil, f.o.d.Clock, nil)
		if err := rt.Init(f.ctx); err != nil {
			t.Fatal(err)
		}
		return rt
	}
	old, err := start().Switch(f.ctx, "agy", ModelOverrides{Chat: "legacy", Check: "probe"}, true, "test")
	if err != nil {
		t.Fatal(err)
	}
	s := start().Snapshot()
	if s.Gen != old.Gen || s.LegacyOverride() != old.LegacyOverride() || s.ResolvedRoles["chat_check"].Model != "legacy" || s.ResolvedRoles["healthcheck"].Model != "probe" {
		t.Fatal(s)
	}
	cfg.Brain.Roles = config.BrainRolesConfig{
		Chat: config.RoleTarget{Provider: "claude", Model: "disk"},
		ChatLow: config.RoleTarget{Provider: "claude", Model: "small"},
		Digest: config.RoleTarget{Provider: "antigravity", Model: "foreign"},
	}
	rt := start()
	s = rt.Snapshot()
	if s.Gen != old.Gen+1 || s.Provider != "claude" || s.ModelChat != "disk" || s.ModelChatLow != "small" ||
		s.ModelCheck != "disk" || s.ModelDigest != "disk" || s.ResolvedRoles["digest"].Model != "foreign" {
		t.Fatal(s)
	}
	delete(s.ResolvedRoles, "chat")
	if rt.Snapshot().ResolvedRoles["chat"].Model != "disk" {
		t.Fatal("shared mutable snapshot")
	}
	row, found, err := store.Get[store.BrainRuntime](f.ctx, f.db, "id=1")
	if err != nil || !found || snapshotFromRow(row).LegacyOverride() != s.LegacyOverride() || row.Gen != s.Gen || start().Snapshot().Gen != s.Gen {
		t.Fatal(row, err)
	}
}

func TestRolesFirstInitAndTemporaryChat(t *testing.T) {
	f := setup(t)
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.BrainRuntime](f.ctx, tx, "id=1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cfg := multiCfg(true)
	cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "antigravity", Model: "first"}
	cfg.Brain.Roles.Healthcheck = config.RoleTarget{Provider: "antigravity", Model: "probe"}
	rt := NewRuntimeStore(f.db, cfg, nil, nil, nil, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	first := rt.Snapshot()
	if first.Gen != 1 || first.Provider != "antigravity" || first.ModelChatLow != "first" || first.ModelCheck != "probe" || first.HasLegacyOverride() {
		t.Fatal(first)
	}
	temp, err := rt.Switch(f.ctx, "agy", ModelOverrides{Chat: "temporary"}, true, "test")
	if err != nil || temp.ResolvedRoles["chat_check"].Model != "temporary" || temp.ModelCheck != "probe" || !temp.HasLegacyOverride() {
		t.Fatal(temp, err)
	}
	back, err := rt.Reload(f.ctx, true)
	if err != nil || back.Gen != 3 || back.LegacyOverride() != first.LegacyOverride() || back.HasLegacyOverride() {
		t.Fatal(back, err)
	}
}

func TestHasLegacyOverrideLegacyMode(t *testing.T) {
	f := setup(t)
	rt := NewRuntimeStore(f.db, multiCfg(true), nil, nil, nil, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	if rt.Snapshot().HasLegacyOverride() {
		t.Fatal("init snapshot should not report legacy override")
	}
	sw, err := rt.Switch(f.ctx, "antigravity", ModelOverrides{Chat: "temp-model"}, true, "ctl")
	if err != nil || !sw.HasLegacyOverride() {
		t.Fatalf("switched snapshot should report legacy override: err=%v snap=%+v", err, sw)
	}
	reloaded, err := rt.Reload(f.ctx, true)
	if err != nil || reloaded.HasLegacyOverride() {
		t.Fatalf("reloaded snapshot should clear legacy override: err=%v snap=%+v", err, reloaded)
	}
}
