package reflect

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type windowDriver struct{ fakeSoftDriver }

func (windowDriver) Capabilities() brain.Capabilities {
	return brain.Capabilities{SupportsRateLimitWindow: true}
}

func auxiliaryFixture(t *testing.T, limit int64) (*Service, *fake, *wake.Orchestrator) {
	t.Helper()
	s, f := setup(t)
	cfg := s.Config
	allow := true
	cfg.Brain.Antigravity.AllowProd = &allow
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"full": {APIKeyEnv: "FULL_KEY", ModelChat: "default", AllowProd: &allow},
	}
	cfg.Brain.Roles = config.BrainRolesConfig{
		Chat:              config.RoleTarget{Provider: "antigravity", Model: "main"},
		Reflection:        config.RoleTarget{Provider: "api:full", Model: "full"},
		ReflectionCompact: config.RoleTarget{Provider: "claude", Model: "compact"},
		FreeTime:          config.RoleTarget{Provider: "claude", Model: "free"},
	}
	reg := brain.NewRegistry(fakeSoftDriver{name: "antigravity"}, fakeSoftDriver{name: "api:full"}, windowDriver{fakeSoftDriver{name: "claude"}})
	budget := usage.DefaultConfig()
	budget.Limits[usage.ScopeReflection] = limit
	s.Ledger = usage.New(s.DB, budget, f, nil)
	s.Runtime = wake.NewRuntimeStore(s.DB, cfg, reg, s.Ledger, f, nil)
	check(t, s.Runtime.Init(t.Context()))
	o := wake.New(wake.Deps{DB: s.DB, Runtime: s.Runtime, Ledger: s.Ledger, Clock: f})
	s.Gate = o.ReflectionGate
	check(t, s.DB.Write(t.Context(), func(tx *store.Tx) error {
		return o.BrainStates().ReportProvider(t.Context(), tx, "antigravity", wake.BrainAuthFailed, "auth", time.Time{})
	}))
	return s, f, o
}

func TestReflectionRoutesByBudget(t *testing.T) {
	for _, tc := range []struct {
		limit int64
		provider, model string
	}{{280000, "api:full", "full"}, {279999, "claude", "compact"}} {
		t.Run(tc.model, func(t *testing.T) {
			ctx := t.Context()
			s, f, _ := auxiliaryFixture(t, tc.limit)
			u := .61
			s.Ledger.SaveRateLimitReport(ctx, "claude", "other", brain.RateLimitReport{
				WindowName: "five_hour", Status: "allowed", Utilization: &u, ResetsAt: f.now.Add(time.Hour),
			})
			var phases []string
			f.run = func(spec brain.RunSpec) bool {
				phases = append(phases, f.open.Kind)
				if spec.Provider != tc.provider || spec.Model != tc.model || spec.Driver != s.Runtime.Snapshot().Driver(tc.provider) ||
					!spec.NoPersist || spec.ResumeID != "" || spec.Usage == nil {
					t.Fatal(spec.Provider, spec.Model)
				}
				return true
			}
			check(t, s.Daily(ctx, store.Job{}))
			check(t, s.Run(ctx, "2026-12-09"))
			r := get[store.ReflectionRun](t, s, "run_id=?", "2026-12-09")
			if r.State != "succeeded" || r.Scale != tc.model || len(phases) != 2 || phases[0] != "reflection_main" || phases[1] != "reflection_self" {
				t.Fatal(r.State, r.Scale, phases)
			}
		})
	}
}

func TestFreeTimeBoundWindowScopeAndNoQQ(t *testing.T) {
	ctx := t.Context()
	s, f, o := auxiliaryFixture(t, 500000)
	s.Config.Autonomy.Enabled, s.Config.Autonomy.FreeTimeEnabled = true, true
	s.Config.Schedule.Enabled = false
	s.FreeSlot = o.FreeTimeSlot
	calls := 0
	s.Brain = freeBrain(func(c context.Context, spec brain.RunSpec) brain.Result {
		calls++
		if !core.QQForbidden(c) || !spec.NoPersist || spec.Provider != "claude" || spec.Model != "free" ||
			spec.Driver != s.Runtime.Snapshot().Driver("claude") {
			t.Fatal(spec.Provider, spec.Model)
		}
		r := get[store.Reservation](t, s, "att_id=?", spec.Att)
		if r.Scope != string(usage.ScopeFreeTime) {
			t.Fatal(r)
		}
		return brain.Result{OK: true, Runs: []brain.RunRecord{{Delivered: true, Provider: spec.Provider}}}
	})
	for _, u := range []float64{.60, .59} {
		s.Ledger.SaveRateLimitReport(ctx, "claude", "other", brain.RateLimitReport{
			WindowName: "five_hour", Status: "allowed", Utilization: &u, ResetsAt: f.now.Add(time.Hour),
		})
		check(t, s.FreeTime(ctx, store.Job{}))
		if u == .60 && calls != 0 {
			t.Fatal("free_time bypassed target brake")
		}
	}
	if n, err := store.Count[store.Outbox](ctx, s.DB, ""); err != nil || calls != 1 || n != 0 {
		t.Fatal(calls, n, err)
	}
}

func TestReflectionRotationDiscardsBatch(t *testing.T) {
	const base = `[identity]
self_qq=10001
maintainer_qq=10002
[onebot]
url="ws://localhost"
[brain.roles.chat]
provider="claude"
model="main"
`
	const aux = `[brain.api.aux]
base_url="https://example.com/v1"
api_key_env="AUX_KEY"
model_chat="review"
allow_prod=true
[brain.roles.reflection]
provider="api:aux"
model="review"
`
	for _, mode := range []string{"rotate", "remove", "before-publish"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, f := setup(t)
			dir := t.TempDir()
			pair := config.NewPair(filepath.Join(dir, "config.toml"), filepath.Join(dir, ".env"))
			save := func(id, body, key string) {
				lock, err := pair.Lock()
				check(t, err)
				defer lock.Close()
				check(t, pair.SaveLocked(id, []byte(body), []byte("ONEBOT_TOKEN=t\nCLAUDE_CODE_OAUTH_TOKEN=c\nAUX_KEY="+key+"\n")))
			}
			save("boot", base+aux, "one")
			cfg, sec, id, err := pair.Load("")
			check(t, err)
			factory := func(_ config.Config, _ config.Secrets, p string) brain.Driver {
				return &fakeSoftDriver{name: p}
			}
			reg := brain.NewRegistry(factory(cfg, sec, "claude"), factory(cfg, sec, "antigravity"), factory(cfg, sec, "api:aux"))
			s.Runtime = wake.NewRuntimeStore(s.DB, cfg, reg, nil, f, nil)
			s.Runtime.ConfigurePublication(pair, sec, id, factory)
			check(t, s.Runtime.Init(ctx))
			old := s.Runtime.Snapshot()
			want, calls := 1, 0
			if mode == "before-publish" {
				want = 2
			}
			f.run = func(spec brain.RunSpec) bool {
				calls++
				if spec.Driver != old.Driver("api:aux") || spec.Model != "review" {
					t.Fatal(spec.Provider, spec.Model)
				}
				if calls == want {
					body := base + aux
					if mode == "remove" {
						body = base
					}
					save("update", body, "two")
					if result := s.Runtime.Apply(ctx, "update", false); !result.Applied {
						t.Fatal(result)
					}
				}
				return true
			}
			check(t, s.Daily(ctx, store.Job{}))
			check(t, s.Run(ctx, "2026-12-09"))
			r := get[store.ReflectionRun](t, s, "run_id=?", "2026-12-09")
			batch := get[store.Batch](t, s, "bat_id=?", r.BatID)
			job := get[store.Job](t, s, "dedupe_key=? AND state='pending'", "reflection:"+r.RunID)
			if calls != want || r.State != "pending" || r.Retries != 0 || batch.State != "discarded" ||
				!job.DueAt.Equal(f.now.Add(2*time.Minute)) || old.Revision("api:aux") == s.Runtime.Snapshot().Revision("api:aux") {
				t.Fatal(calls, r.State, batch.State, job.DueAt)
			}
			if ds, err := s.DB.DecisionsByReason(ctx, "REFLECT_DEFERRED_BRAIN_DOWN"); err != nil || len(ds) != 1 {
				t.Fatal(ds, err)
			}
		})
	}
}

func TestSummaryCooldownAndDisableFollowConnection(t *testing.T) {
	ctx := t.Context()
	for _, class := range []brain.ErrorClass{brain.ErrServer, brain.ErrConfig} {
		t.Run(string(class), func(t *testing.T) {
			s, f, runner := summaryFixture(t, 500000)
			cfg := s.Config
			allow := true
			cfg.Brain.Antigravity.AllowProd = &allow
			cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "main"}
			cfg.Brain.Roles.Summary = config.RoleTarget{Provider: "antigravity", Model: "same"}
			install := func() {
				s.Runtime = wake.NewRuntimeStore(s.DB, cfg, runner.reg, nil, f, nil)
				check(t, s.Runtime.Init(ctx))
				o := wake.New(wake.Deps{DB: s.DB, Runtime: s.Runtime, Clock: f})
				s.Digest.(*digest.Service).State = o.BrainStates()
			}
			install()
			runner.class = class
			for _, id := range []string{"a", "b", "c"} {
				addSummarySession(t, s, id)
				if err := s.Summarize(ctx, id); err == nil {
					t.Fatal("expected failed or deferred summary", id)
				}
			}
			want := 2
			if class == brain.ErrConfig {
				want = 1
			}
			if runner.calls != want {
				t.Fatal(runner.calls)
			}
			cfg.Brain.Roles.Summary.Provider = "claude"
			install()
			runner.class = brain.ErrNone
			check(t, s.Summarize(ctx, "c"))
			if runner.calls != want+1 || get[store.Session](t, s, "ses_id=?", "c").SummaryAttempts != 1 {
				t.Fatal("same model blocked on another connection")
			}
		})
	}
}
