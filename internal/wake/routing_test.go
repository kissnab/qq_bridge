package wake

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

func routedFixture(t *testing.T, low string) *fx {
	t.Helper()
	f := setup(t)
	cfg := multiCfg(true)
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"low": {APIKeyEnv: "LOW_KEY", ModelChat: "same", AllowProd: boolPtr(true)},
	}
	cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "same"}
	cfg.Brain.Roles.ChatLow = config.RoleTarget{Provider: low, Model: "same"}
	cfg.Brain.Roles.Reflection = config.RoleTarget{Provider: "claude", Model: "bad"}
	reg := brain.NewRegistry(&stubDriver{name: "claude", caps: fullCaps()}, &stubDriver{name: "api:low"})
	f.installRuntime(cfg, reg)
	return f
}

func (f *fx) window(util float64, status string) {
	f.o.d.Ledger.SaveRateLimitReport(f.ctx, "claude", "window", brain.RateLimitReport{
		WindowName: "five_hour", Status: status, Utilization: &util, ResetsAt: time.Now().Add(time.Hour),
	})
}

func (f *fx) admit() (RuntimeSnapshot, string) {
	f.t.Helper()
	var s RuntimeSnapshot
	var reason string
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		s, reason = f.o.gate(f.ctx, tx, store.Wake{ID: "route", Kind: KindPrivate.Name, Chat: f.chat}, "att")
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
	return s, reason
}

func TestChatLowCrossProviderHysteresis(t *testing.T) {
	f := routedFixture(t, "api:low")
	for i, u := range []float64{.60, .59, .55, .549, .59} {
		f.window(u, "allowed")
		w := f.runNow(f.enqueue(f.msg("在吗")).Wake)
		if w.State != StateSucceeded || f.brain.calls() != i+1 {
			t.Fatal(i, w)
		}
		spec := f.brain.specs[i]
		want := "api:low"
		if i >= 3 {
			want = "claude"
		}
		if spec.Provider != want || spec.Driver != f.o.rt.Snapshot().Driver(want) || spec.Model != "same" {
			t.Fatal(i, spec.Provider, spec.Model)
		}
		r, ok, err := store.Get[store.Reservation](f.ctx, f.db, "att_id=?", spec.Att)
		if err != nil || !ok || r.Scope != string(usage.ScopePrivate) || r.State == "open" {
			t.Fatal(r, err)
		}
	}
	if ds, err := f.db.DecisionsByReason(f.ctx, "CHAT_TIER_CHANGED"); err != nil || len(ds) != 2 {
		t.Fatal(ds, err)
	}
	for _, status := range []string{"allowed", "rejected"} {
		u := .90
		if status == "rejected" {
			u = .62
		}
		f.window(u, status)
		if _, reason := f.admit(); reason != "WAKE_PRO_BRAKE" {
			t.Fatal(status, reason)
		}
	}
}

func TestDigestRecheckFullTarget(t *testing.T) {
	f := routedFixture(t, "api:low")
	f.window(.61, "allowed")
	s, reason := f.admit()
	w := store.Wake{Kind: KindPrivate.Name, Chat: f.chat}
	if reason != "" || f.o.recheck(f.ctx, w, "att", s) != nil {
		t.Fatal(reason, s.target())
	}
	for _, field := range []string{"model", "revision", "provider"} {
		old := s
		switch field {
		case "model":
			old.ModelChat = "other"
		case "revision":
			old.ProviderRev++
		case "provider":
			f.window(.50, "allowed") // 同名模型回到 Claude
		}
		if f.o.recheck(f.ctx, w, "att", old) == nil {
			t.Fatal(field)
		}
	}
}

func TestModelAndConnectionFaults(t *testing.T) {
	for _, class := range []brain.ErrorClass{brain.ErrAuth, brain.ErrProxyUnavailable, brain.ErrRateLimited} {
		t.Run(string(class), func(t *testing.T) {
			f := routedFixture(t, "api:low")
			b := f.o.brain
			s := f.o.rt.Snapshot()
			bad := s.ForRole("reflection")
			b.reportBound(f.ctx, bad, brain.ErrConfig, time.Time{})
			if bs, err := b.targetIn(f.ctx, f.db, bad.target()); err != nil || bs.State != BrainConfigError {
				t.Fatal(bs, err)
			}
			if _, reason := f.admit(); reason != "" {
				t.Fatal(reason)
			}
			b.reportBound(f.ctx, s.ForRole("chat_low"), class, time.Now().Add(time.Hour))
			if _, reason := f.admit(); reason != "" {
				t.Fatal(reason)
			}
			f.window(.60, "allowed")
			if _, reason := f.admit(); reason != "WAKE_BRAIN_DOWN" {
				t.Fatal("unhealthy low target", reason)
			}
			g := routedFixture(t, "api:low")
			g.o.brain.reportBound(g.ctx, g.o.rt.Snapshot(), class, time.Now().Add(time.Hour))
			g.window(.60, "allowed")
			if got, reason := g.admit(); reason != "" || got.Provider != "api:low" {
				t.Fatal(got.target(), reason)
			}
		})
	}
}

func TestRecoveryAllRolesAndMissingDriver(t *testing.T) {
	f := setup(t)
	cfg := multiCfg(true)
	cfg.Brain.API = make(map[string]config.APIBrainConfig)
	r := &cfg.Brain.Roles
	var drivers []brain.Driver
	for i, dst := range []*config.RoleTarget{&r.Chat, &r.ChatLow, &r.ChatCheck, &r.Healthcheck, &r.Digest, &r.Summary, &r.Reflection, &r.ReflectionCompact, &r.FreeTime} {
		name := fmt.Sprintf("p%d", i)
		cfg.Brain.API[name] = config.APIBrainConfig{APIKeyEnv: "K", ModelChat: "m", AllowProd: boolPtr(true)}
		*dst = config.RoleTarget{Provider: "api:" + name, Model: "m"}
		if i != 2 {
			drivers = append(drivers, &stubDriver{name: dst.Provider})
		}
	}
	rt := NewRuntimeStore(f.db, cfg, brain.NewRegistry(drivers...), f.o.d.Ledger, f.o.d.Clock, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	names := rt.Snapshot().RoleProviders()
	if len(names) != 9 {
		t.Fatal(names)
	}
	b := rt.states
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		for _, p := range names {
			if err := b.ReportProvider(f.ctx, tx, p, BrainProxyDown, "down", time.Time{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	b.runRecoveryTick(f.ctx, RecoveryChecks{
		ExtraProviders: func() []string { return []string{r.ChatLow.Provider} },
		ProxyFor: func(_ context.Context, p string) error {
			calls[p]++
			return nil
		},
	})
	for _, p := range names {
		want, n := BrainHealthy, 1
		if p == r.ChatCheck.Provider {
			want, n = BrainProxyDown, 0
		}
		if ps, err := b.GetProvider(f.ctx, p); err != nil || ps.State != want || calls[p] != n {
			t.Fatal(p, ps, calls, err)
		}
	}
}

func TestOldRevisionCannotReportOrRecover(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	b := rt.states
	old := rt.Snapshot()
	lease, ok := b.AcquireDigestTarget(f.ctx, "claude", "chat", old.Gen, old.ProviderRev)
	if !ok {
		t.Fatal("missing lease")
	}
	down := func() {
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			return b.ReportProvider(f.ctx, tx, "claude", BrainProxyDown, "down", time.Time{})
		}); err != nil {
			t.Fatal(err)
		}
	}
	down()
	b.runRecoveryTick(f.ctx, RecoveryChecks{ProxyFor: func(context.Context, string) error {
		saveHot(t, pair, "rotate", hotConfig+extraAPI, "rotated")
		if result := rt.Apply(f.ctx, "rotate", false); !result.Applied {
			t.Fatal(result)
		}
		down()
		return nil
	}})
	ps, err := b.GetProvider(f.ctx, "claude")
	if err != nil || ps.State != BrainProxyDown || old.ProviderRev == rt.Snapshot().ProviderRev {
		t.Fatal(ps, err)
	}
	old.stateVer, lease.StartVer = ps.Ver, ps.Ver // 即使状态版本恰好相同也须按连接修订拒绝
	b.reportBound(f.ctx, old, brain.ErrAuth, time.Time{})
	b.FinishDigestGate(f.ctx, lease, DigestGateOutcome{ErrorClass: brain.ErrRateLimited})
	if got, err := b.GetProvider(f.ctx, "claude"); err != nil || got.State != BrainProxyDown || got.Ver != ps.Ver {
		t.Fatal(got, err)
	}
}

func TestLateProbeAndWindowDoNotCrossRevision(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	f.limited(time.Now().Add(-time.Minute))
	old, reason := f.admit()
	if reason != "" {
		t.Fatal(reason)
	}
	tr, err := f.o.d.Ledger.BeginFor(f.ctx, old.Provider, "att", usage.ScopePrivate, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	old.BindTracker(tr)
	// 模拟清理已释放旧租约，而旧请求回调仍在路上。
	f.o.brain.endProbe(f.ctx, "claude", "att", probeNone, old)
	saveHot(t, pair, "renew", hotConfig+extraAPI, "new")
	if result := rt.Apply(f.ctx, "renew", false); !result.Applied {
		t.Fatal(result)
	}
	f.limited(time.Now().Add(-time.Minute))
	next, reason := f.admit()
	if reason != "" || next.ProviderRev == old.ProviderRev {
		t.Fatal(reason, next.ProviderRev)
	}
	f.o.brain.endProbe(f.ctx, "claude", "att", probeRecovered, old)
	f.o.brain.reportBound(f.ctx, old, brain.ErrRateLimited, time.Now().Add(time.Hour))
	tr.RateLimit(f.ctx, 0, brain.RateLimitReport{Status: "rejected", WindowName: "five_hour", ResetsAt: time.Now().Add(time.Hour)})
	if err := tr.Settle(f.ctx); err != nil {
		t.Fatal(err)
	}
	if p, err := f.o.d.Ledger.Pro(f.ctx, "claude"); err != nil || p.Rejected {
		t.Fatal(p, err)
	}
	if ps, err := f.o.brain.GetProvider(f.ctx, "claude"); err != nil || ps.State != BrainLimited || ps.Ver != next.stateVer || ps.ProbeAtt != "att" {
		t.Fatal(ps, err)
	}
	f.o.brain.endProbe(f.ctx, "claude", "att", probeRecovered, next)
	if ps, err := f.o.brain.GetProvider(f.ctx, "claude"); err != nil || ps.State != BrainHealthy || ps.ProbeAtt != "" {
		t.Fatal(ps, err)
	}
}

func TestModelFaultClearedByRebinding(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	old := rt.Snapshot()
	f.o.brain.reportBound(f.ctx, old, brain.ErrConfig, time.Time{})
	if _, reason := f.admit(); reason != "WAKE_BRAIN_DOWN" {
		t.Fatal(reason)
	}
	if _, err := rt.Switch(f.ctx, "claude", ModelOverrides{Chat: "fixed"}, true, "ops"); err != nil {
		t.Fatal(err)
	}
	if s, reason := f.admit(); reason != "" || s.ModelChat != "fixed" || s.ProviderRev != old.ProviderRev {
		t.Fatal(reason, s.target())
	}
	saveHot(t, pair, "back", hotConfig+extraAPI, "first")
	if result := rt.Apply(f.ctx, "back", false); !result.Applied {
		t.Fatal(result)
	}
	if s, reason := f.admit(); reason != "" || s.target() != old.target() {
		t.Fatal(reason, s.target())
	}
}

func TestLowTargetUsesItsOwnWindowAndProbe(t *testing.T) {
	f := routedFixture(t, "api:low")
	f.installRuntime(f.o.rt.Config(), brain.NewRegistry(
		&stubDriver{name: "claude", caps: fullCaps()},
		&stubDriver{name: "api:low", caps: fullCaps()},
	))
	f.window(.63, "allowed")
	for _, u := range []float64{.9, .68} {
		f.o.d.Ledger.SaveRateLimitReport(f.ctx, "api:low", "window", brain.RateLimitReport{
			WindowName: "five_hour", Status: "allowed", Utilization: &u, ResetsAt: time.Now().Add(time.Hour),
		})
		s, reason := f.admit()
		if s.Provider != "api:low" || u == .9 && reason != "WAKE_PRO_BRAKE" || u < .9 && reason != "" {
			t.Fatal(u, s.target(), reason)
		}
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		return f.o.brain.ReportProvider(f.ctx, tx, "api:low", BrainLimited, "limited", time.Now().Add(-time.Minute))
	}); err != nil {
		t.Fatal(err)
	}
	s, reason := f.admit()
	if reason != "" || s.Provider != "api:low" {
		t.Fatal(s.target(), reason)
	}
	if ps, err := f.o.brain.GetProvider(f.ctx, "api:low"); err != nil || ps.ProbeAtt != "att" {
		t.Fatal(ps, err)
	}
	if ps, err := f.o.brain.GetProvider(f.ctx, "claude"); err != nil || ps.ProbeAtt != "" || ps.State != BrainHealthy {
		t.Fatal(ps, err)
	}
	f.o.brain.endProbe(f.ctx, s.Provider, "att", probeRecovered, s)
}
