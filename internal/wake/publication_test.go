package wake

import (
	"context"
	"os"
	"slices"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
)

type drainingDriver struct {
	stubDriver
	calls, closed atomic.Int32
}

func (d *drainingDriver) Close() error {
	d.closed.Add(1)
	return nil
}

func (d *drainingDriver) Invoke(_ context.Context, req brain.InvokeRequest, _ brain.InvokeSink) brain.InvokeResult {
	d.calls.Add(1)
	text := "[沉默]\n其实想说"
	if req.Kind == "format_fix" && req.ExternalSessionID == "session" {
		text = "好"
	}
	return brain.InvokeResult{ExternalSessionID: "session", Delivered: true, HasResult: true, Text: text, NumTurns: 1}
}

func hotDriver(_ config.Config, _ config.Secrets, p string) brain.Driver {
	return &drainingDriver{stubDriver: stubDriver{name: p, caps: fullCaps()}}
}

const hotConfig = `[identity]
self_qq=10001
maintainer_qq=10002
[onebot]
url="ws://localhost"
[brain.roles.chat]
provider="claude"
model="chat"
`
const extraAPI = `[brain.api.other]
base_url="https://example.com/v1"
api_key_env="OTHER_KEY"
model_chat="other"
allow_prod=true
`

func saveHot(t *testing.T, pair config.Pair, id, cfg, key string) {
	t.Helper()
	lock, err := pair.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := pair.SaveLocked(id, []byte(cfg), []byte("ONEBOT_TOKEN=t\nCLAUDE_CODE_OAUTH_TOKEN="+key+"\nOTHER_KEY=x\n")); err != nil {
		t.Fatal(err)
	}
}

func hotRuntime(t *testing.T, f *fx) (*RuntimeStore, config.Pair) {
	t.Helper()
	dir := t.TempDir()
	pair := config.NewPair(filepath.Join(dir, "config.toml"), filepath.Join(dir, ".env"))
	saveHot(t, pair, "boot", hotConfig+extraAPI, "first")
	cfg, sec, id, err := pair.Load("")
	if err != nil {
		t.Fatal(err)
	}
	reg := brain.NewRegistry(hotDriver(cfg, sec, "claude"), hotDriver(cfg, sec, "antigravity"), hotDriver(cfg, sec, "api:other"))
	rt := NewRuntimeStore(f.db, cfg, reg, f.o.d.Ledger, f.o.d.Clock, nil)
	rt.ConfigurePublication(pair, sec, id, hotDriver)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.o.rt, f.o.brain = rt, rt.states
	return rt, pair
}

func TestPublicationDrainsThroughCorrection(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	engine := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, rt.reg)
	s, release := rt.Acquire("claude")
	old := s.Driver("claude").(*drainingDriver)
	start := make(chan struct{})
	done := make(chan brain.Result, 1)
	run := func(s RuntimeSnapshot, att string) brain.Result {
		return engine.Run(f.ctx, brain.RunSpec{Driver: s.Driver(s.Provider), Provider: s.Provider, Model: s.ModelChat,
			Wak: "hot", Att: att, Deadline: time.Now().Add(time.Minute), MaxTurns: 3})
	}
	go func() {
		<-start
		res := run(s, "old")
		release()
		done <- res
	}()
	saveHot(t, pair, "rotate", hotConfig+extraAPI, "second")
	result := rt.Apply(f.ctx, "rotate", false)
	next := rt.Snapshot()
	if !result.Applied || result.RestartNeeded || next.ProviderRev <= s.ProviderRev || old.closed.Load() != 0 ||
		next.Driver("antigravity") != s.Driver("antigravity") {
		t.Error(result)
	}
	if res := run(next, "new"); !res.OK || old.calls.Load() != 0 {
		t.Error("new driver not used", res)
	}
	close(start)
	if res := <-done; !res.OK || old.calls.Load() != 2 || old.closed.Load() != 1 {
		t.Fatal("old lease did not span correction", res)
	}
	for _, query := range []bool{false, true} {
		if replay := rt.Apply(f.ctx, "rotate", query); replay.Gen != next.Gen || !replay.Applied || rt.Snapshot().Gen != next.Gen {
			t.Fatal(replay)
		}
	}
}

func TestPublicationRollbackRevAndResume(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	initial := rt.Snapshot()
	if err := os.WriteFile(pair.ConfigPath, []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Reload(f.ctx, true); err == nil || rt.Snapshot().Gen != initial.Gen {
		t.Fatal("invalid config published")
	}
	saveHot(t, pair, "remove", hotConfig, "first")
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := f.o.brain.ReportLimitedProvider(f.ctx, tx, "claude", "rate_limited", time.Now().Add(time.Hour)); err != nil {
			return err
		}
		ses, _, _, err := f.o.chooseSession(f.ctx, tx, f.chat, "claude", "chat", "system", map[string]string{}, initial)
		if err != nil {
			return err
		}
		_, err = store.Update[store.Session](f.ctx, tx, map[string]any{"claude_session_id": "old"}, "ses_id=?", ses.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !rt.Apply(f.ctx, "remove", false).Applied {
		t.Fatal("remove")
	}
	removed := rt.Snapshot()
	if ps, _ := f.o.brain.GetProvider(f.ctx, "claude"); ps.State != BrainLimited || removed.Driver("api:other") != nil || removed.Revision("api:other") <= initial.Revision("api:other") {
		t.Fatal("lost limit or tombstone")
	}
	saveHot(t, pair, "readd", hotConfig+extraAPI, "second")
	if !rt.Apply(f.ctx, "readd", false).Applied {
		t.Fatal("readd")
	}
	next := rt.Snapshot()
	if next.Revision("api:other") <= removed.Revision("api:other") {
		t.Fatal("revision reused")
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		ses, fresh, _, err := f.o.chooseSession(f.ctx, tx, f.chat, "claude", "chat", "system", map[string]string{}, next)
		if !fresh || ses.ClaudeSessionID != "" {
			t.Error("resumed after rotation")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	saveHot(t, pair, "conflict", hotConfig, "third")
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainRuntime](f.ctx, tx, map[string]any{"gen": next.Gen+1}, "id=1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rt.Apply(f.ctx, "conflict", false).Applied || rt.Snapshot().Gen != next.Gen || rt.Snapshot().Driver("claude") != next.Driver("claude") {
		t.Fatal("failed CAS replaced runtime")
	}
}

func TestExplicitAndDirectedCheckIsolation(t *testing.T) {
	f := setup(t, brain.Result{OK: true}, brain.Result{OK: true})
	rt, pair := hotRuntime(t, f)
	saveHot(t, pair, "check", hotConfig+extraAPI+"[brain.roles.healthcheck]\nprovider='api:other'\nmodel='probe'\n", "first")
	if result := rt.Apply(f.ctx, "check", false); !result.Applied {
		t.Fatal(result)
	}
	f.report(BrainAuthFailed)
	for _, args := range [][]string{nil, {"api:other", "custom"}} {
		c, err := f.o.StartCheck(f.ctx, args...)
		if err != nil {
			t.Fatal(err)
		}
		model := "probe"
		if len(args) > 0 {
			model = args[1]
		}
		if out := c.Run(f.ctx); !strings.Contains(out, "api:other, "+model) || c.driver != rt.Snapshot().Driver("api:other") {
			t.Fatal(out)
		}
		if ps, _ := f.o.brain.GetProvider(f.ctx, "claude"); ps.State != BrainAuthFailed {
			t.Fatal("B cleared A")
		}
	}
	if _, err := f.o.StartCheck(f.ctx, "api:missing"); err == nil {
		t.Fatal("missing driver admitted")
	}
}

func TestMixedPublishAndLateCheck(t *testing.T) {
	f := setup(t, fail(brain.ErrAuth))
	rt, pair := hotRuntime(t, f)
	c, err := f.o.StartCheck(f.ctx, "api:other", "probe")
	if err != nil {
		t.Fatal(err)
	}
	mixed := strings.Replace(hotConfig, "ws://localhost", "ws://other", 1) + extraAPI
	saveHot(t, pair, "busy", mixed, "second")
	if result := rt.Apply(f.ctx, "busy", false); result.Applied || !result.RestartNeeded {
		t.Fatal(result)
	}
	// Simulate cleanup releasing the slot before a late runner returns.
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"check_att": ""}, "check_att=?", c.att)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	saveHot(t, pair, "mixed", strings.Replace(mixed, "example.com", "other.example", 1), "second")
	result := rt.Apply(f.ctx, "mixed", false)
	if !result.Applied || !result.RestartNeeded || len(result.ColdFields) != 1 || result.ColdFields[0] != "onebot" ||
		rt.Config().OneBot.URL != "ws://localhost" || rt.Snapshot().Revision(c.provider) == c.rev {
		t.Fatal(result)
	}
	c.Run(f.ctx)
	if ps, _ := f.o.brain.GetProvider(f.ctx, c.provider); ps.State != BrainHealthy {
		t.Fatal("late failure escaped fence")
	}
	saveHot(t, pair, "revert", hotConfig+extraAPI, "second")
	if back := rt.Apply(f.ctx, "revert", false); !back.Applied || back.RestartNeeded {
		t.Fatal(back)
	}
}

type pausedRunner struct {
	Brain
	entered chan brain.RunSpec
	resume chan struct{}
}

func (r pausedRunner) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	r.entered <- spec
	<-r.resume
	return r.Brain.Run(ctx, spec)
}

func TestWakeRetainsDriverUntilSettlement(t *testing.T) {
	f := setup(t, ok("收到"))
	rt, pair := hotRuntime(t, f)
	old := rt.Snapshot().Driver("claude").(*drainingDriver)
	runner := pausedRunner{f.brain, make(chan brain.RunSpec, 1), make(chan struct{})}
	f.o.d.Brain = runner
	id := f.enqueue(f.msg("你好")).Wake
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id=?", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.o.schedule(f.ctx)
	defer f.o.wg.Wait()
	defer func() {
		if runner.resume != nil {
			close(runner.resume)
		}
	}()
	select {
	case spec := <-runner.entered:
		if spec.Driver != old {
			t.Fatal("admission lost driver")
		}
		saveHot(t, pair, "during", hotConfig+extraAPI, "second")
		if !rt.Apply(f.ctx, "during", false).Applied || old.closed.Load() != 0 {
			t.Fatal("driver retired during attempt")
		}
		close(runner.resume)
		runner.resume = nil
		f.o.wg.Wait()
		if _, settled, err := f.db.GetSettlement(f.ctx, spec.Att); err != nil || !settled || old.closed.Load() != 1 {
			t.Fatal("missing settlement or close", err)
		}
	case <-time.After(5*time.Second):
		t.Fatal("attempt did not start")
	}
}

func TestHotAutonomyAdmission(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	check := func(enabled bool) {
		t.Helper()
		for _, kind := range []string{KindPlan.Name, KindCheck.Name, KindFreeTime.Name} {
			if f.o.enabled(kind, f.chat) != enabled {
				t.Fatal(kind, enabled)
			}
		}
	}
	check(false)
	const active = `[autonomy]
enabled=true
attention_enabled=true
plans_enabled=true
free_time_enabled=true
active_send_enabled=true
[schedule]
enabled=true
quiet_hours="21:30-06:30"
quiet_allow_mentions=true
`
	saveHot(t, pair, "on", hotConfig+extraAPI+active, "first")
	if res := rt.Apply(f.ctx, "on", false); !res.Applied || res.RestartNeeded {
		t.Fatal(res)
	}
	check(true)
	c := rt.Config()
	if !c.Autonomy.ActiveSendEnabled || !c.Schedule.QuietAllowMentions || c.Schedule.QuietHours != "21:30-06:30" {
		t.Fatal(c.Autonomy, c.Schedule)
	}
	saveHot(t, pair, "off", hotConfig+extraAPI+"[autonomy]\nenabled=false\napproval_enabled=true\n", "first")
	res := rt.Apply(f.ctx, "off", false)
	if !res.Applied || !res.RestartNeeded || len(res.ColdFields) != 1 || res.ColdFields[0] != "autonomy.approval_enabled" ||
		rt.Config().Autonomy.ApprovalEnabled || rt.Config().Schedule.Enabled {
		t.Fatal(res)
	}
	check(false)
}

func TestStickerPublicationAndKinds(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	for _, step := range []struct {
		id, extra string
		on bool
	}{{"enable", "[stickers]\nenabled=true\nmax_per_reply=2\n", true}, {"disable", "", false}} {
		saveHot(t, pair, step.id, hotConfig+extraAPI+step.extra, "first")
		result := rt.Apply(f.ctx, step.id, false)
		cfg := rt.Snapshot().Config().Stickers
		if !result.Applied || result.RestartNeeded || cfg.Enabled != step.on || step.on && cfg.MaxPerReply != 2 {
			t.Fatal(cfg, result)
		}
	}
	for name, k := range Kinds {
		for _, tool := range []string{"sticker_search", "sticker_save", "sticker_delete"} {
			if slices.Contains(k.Tools, tool) != slices.Contains(ChatKinds(), name) {
				t.Fatal(name, tool)
			}
		}
	}
}
