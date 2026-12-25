package wake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type nightClock struct{ at time.Time }

func (c nightClock) Now() time.Time { return c.at }

func (f *fx) installRuntime(cfg config.Config, reg *brain.Registry) {
	f.t.Helper()
	rt := NewRuntimeStore(f.db, cfg, reg, f.o.d.Ledger, f.o.d.Clock, nil)
	if err := rt.Init(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	f.o.rt, f.o.brain = rt, rt.states
}

func autonomyFixture(t *testing.T) *fx {
	f := setup(t)
	cfg := f.o.rt.Config()
	a := &cfg.Autonomy
	a.Enabled, a.AttentionEnabled, a.PlansEnabled, a.FreeTimeEnabled = true, true, true, true
	f.installRuntime(cfg, nil)
	return f
}

func TestQuietGate(t *testing.T) {
	f := autonomyFixture(t)
	cfg := f.o.rt.Config()
	s := &cfg.Schedule
	s.Enabled = true
	f.installRuntime(cfg, nil)
	now := time.Date(2026, 12, 20, 1, 0, 0, 0, shanghai)
	f.o.d.Clock = nightClock{now}
	end := now.Add(6*time.Hour + 30*time.Minute)
	if !QuietUntil(*s, now.Add(-90*time.Minute)).Equal(end) || !QuietUntil(*s, end).IsZero() {
		t.Fatal("quiet interval must be [23:30,07:30)")
	}
	for _, kind := range []string{KindPlan.Name, KindCheck.Name, KindFreeTime.Name} {
		if !f.o.quiet(f.ctx, nil, store.Wake{Kind: kind, Chat: f.chat}, now) {
			t.Fatal(kind)
		}
	}
	mention := store.Wake{Kind: KindMention.Name, Chat: core.GroupChat(2)}
	if !f.o.quiet(f.ctx, nil, mention, now) {
		t.Fatal("mention bypass")
	}
	s.QuietAllowMentions = true
	f.installRuntime(cfg, nil)
	if f.o.quiet(f.ctx, nil, mention, now) {
		t.Fatal("allowed mention blocked")
	}
	s.QuietAllowMentions = false
	f.installRuntime(cfg, nil)
	for _, expired := range []bool{true, false} {
		req := Request{Chat: f.chat, Kind: KindPlan.Name}
		if expired {
			req.Trigger.Deadline = store.Ms(end)
		}
		r, err := f.o.Enqueue(f.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		w := f.runNow(r.Wake)
		if expired {
			if w.State != StateCancelled || w.EndReason != "WAKE_EXPIRED" {
				t.Fatal(w)
			}
		} else if w.State != StateDeferred || w.DeferReason != "WAKE_QUIET_HOURS" || w.NotBefore.Before(end) || w.NotBefore.After(end.Add(10*time.Minute)) {
			t.Fatal(w)
		}
	}
	if w := f.runNow(f.enqueue(f.msg("夜间私聊")).Wake); w.State != StateSucceeded || f.brain.calls() != 1 {
		t.Fatalf("maintainer: %+v", w)
	}
}

func TestProBrakeT49(t *testing.T) {
	for _, u := range []float64{.599, .60, .62, .749, .75, .78, .899, .90, .92} {
		p := usage.ProState{Utilization: u}
		for kind, threshold := range map[string]float64{
			KindPlan.Name: .60, KindFreeTime.Name: .60, KindCheck.Name: .75,
			KindReflectionMain.Name: .75, KindReflectionSelf.Name: .75,
			KindPrivate.Name: .90, KindMention.Name: .90, KindFollowUp.Name: .90,
		} {
			if brake(kind, p) != (u >= threshold) {
				t.Fatalf("%s at %v", kind, u)
			}
		}
	}
	k := triggerKind(store.Trigger{Kind: KindCheck.Name, Floor: true})
	if k.Priority != 5 || k.Scope != usage.ScopeCheckFloor || Kinds[k.Name].Priority != 6 {
		t.Fatal(k)
	}
}

func TestActiveSlotReservation(t *testing.T) {
	o := autonomyFixture(t).o
	a := store.Wake{Kind: KindCheck.Name, Chat: core.GroupChat(1)}
	b := store.Wake{Kind: KindPlan.Name, Chat: core.GroupChat(2)}
	p := store.Wake{Kind: KindPrivate.Name, Chat: core.PrivateChat(3)}
	if !o.takeSlot(a) || o.takeSlot(b) || !o.takeSlot(p) {
		t.Fatal("active tasks occupied private slot")
	}
	o.releaseSlot(a.Chat)
	if !o.takeSlot(b) {
		t.Fatal("active slot not released")
	}
}

func TestActivePassiveConflict(t *testing.T) {
	f := autonomyFixture(t)
	req := Request{Kind: KindCheck.Name, Chat: f.chat, Trigger: store.Trigger{Floor: true}}
	a, err := f.o.Enqueue(f.ctx, req)
	if err != nil || a.Outcome != Created {
		t.Fatal(a, err)
	}
	fail := errors.New("scheduler failed")
	f.o.d.OnReturnToSchedule = func(context.Context, *store.Tx, store.Wake) error { return fail }
	if _, err := f.o.Enqueue(f.ctx, Request{Kind: KindPrivate.Name, Chat: f.chat}); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	var returned string
	f.o.d.OnReturnToSchedule = func(_ context.Context, _ *store.Tx, w store.Wake) error {
		returned = w.ID
		return nil
	}
	p := f.enqueue(f.msg("hello"))
	if returned != a.Wake || p.Outcome != Created {
		t.Fatal(returned, p)
	}
	if next, err := f.o.Enqueue(f.ctx, req); err != nil || next.Outcome != Returned || next.Wake != "" {
		t.Fatal(next, err)
	}
	w, _, err := store.Get[store.Wake](f.ctx, f.db, "wak_id=?", a.Wake)
	if err != nil || w.State != StateCancelled || w.Priority != 5 {
		t.Fatal(w, err)
	}
	// 模拟崩溃恢复：运行中的主动任务退回时已有私聊排队。
	returned = ""
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"state": StateRunning}, "wak_id=?", a.Wake)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.o.Recover(f.ctx); err != nil || returned != a.Wake {
		t.Fatal(returned, err)
	}
	if w := f.runNow(p.Wake); w.Kind != KindPrivate.Name || len(w.Triggers) != 1 || w.State != StateSucceeded {
		t.Fatal(w)
	}
}

func TestProBrakeQueue(t *testing.T) {
	for _, tc := range []struct {
		util float64
		kind string
	}{
		{.62, KindPlan.Name},
		{.78, KindCheck.Name},
		{.92, KindPrivate.Name},
	} {
		f := autonomyFixture(t)
		f.o.d.Ledger.SaveRateLimitReport(f.ctx, "claude", "att_limit", brain.RateLimitReport{
			WindowName: "five_hour", Status: "allowed", Utilization: &tc.util, ResetsAt: time.Now().Add(time.Hour),
		})
		snap := f.o.rt.Snapshot()
		if got, reason := f.admit(); tc.util == .62 && (reason != "" || got.ModelChat != snap.ModelChatLow) {
			t.Fatal("expected low model")
		}
		r, err := f.o.Enqueue(f.ctx, Request{Kind: tc.kind, Chat: f.chat})
		if err != nil {
			t.Fatal(err)
		}
		if w := f.runNow(r.Wake); w.State != StateDeferred || w.DeferReason != "WAKE_PRO_BRAKE" || f.brain.calls() != 0 {
			t.Fatal(w)
		}
	}
}

func TestCheckReadsButCannotSpeak(t *testing.T) {
	f := setup(t, ok("不应外发"))
	cfg := f.o.rt.Config()
	cfg.Autonomy.Enabled, cfg.Autonomy.AttentionEnabled = true, true
	f.installRuntime(cfg, nil)
	f.chat = core.GroupChat(30001)
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, f.chat, core.ChatGroup, "", time.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(f.ctx, f.chat, store.ChatActive, "test", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seq := f.msg("新消息")
	r, err := f.o.Enqueue(f.ctx, Request{Kind: KindCheck.Name, Chat: f.chat})
	if err != nil || r.Outcome != Created {
		t.Fatal(r, err)
	}
	w := f.runNow(r.Wake)
	ps, err := processed(f.ctx, f.db, f.chat)
	if err != nil || w.State != StateSucceeded || ps != seq {
		t.Fatal(w, ps, err)
	}
	got := f.o.d.Stager.(*fakeStager).got
	if len(got) != 1 || !got[0].Reply.Silent || len(got[0].Reply.Messages) != 0 {
		t.Fatal(got)
	}
	ds, err := f.db.DecisionsByReason(f.ctx, "ACTIVE_SEND_DISABLED")
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
}

func TestFixGateChecksWindowByKind(t *testing.T) {
	for _, tc := range []struct {
		kind string
		util float64
		stop bool
	}{
		{KindPlan.Name, .60, true},
		{KindFreeTime.Name, .60, true},
		{KindCheck.Name, .60, false},
		{KindCheck.Name, .75, true},
		{KindMention.Name, .75, false},
		{KindPrivate.Name, .90, true},
	} {
		f := autonomyFixture(t)
		f.o.d.Ledger.SaveRateLimitReport(f.ctx, "claude", "att_fix", brain.RateLimitReport{
			WindowName: "five_hour", Status: "allowed", Utilization: &tc.util, ResetsAt: time.Now().Add(time.Hour),
		})
		err := f.o.fixGateFor(f.ctx, "claude", "att_fix", tc.kind)
		if (err != nil) != tc.stop || f.o.FixGateFor(f.ctx, "claude") == nil {
			t.Fatal(tc, err)
		}
		f.installRuntime(f.o.rt.Config(), brain.NewRegistry(&stubDriver{name: "claude"}))
		if err := f.o.fixGateFor(f.ctx, "claude", "att_fix", tc.kind); err != nil {
			t.Fatal("driver without a rate limit window", err)
		}
	}
}

func TestActiveCoverLeavesPassiveQueued(t *testing.T) {
	f := autonomyFixture(t)
	seq := f.msg("明确触发")
	p := f.enqueue(seq)
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		return f.o.cover(f.ctx, tx, store.Wake{Chat: f.chat, Kind: KindCheck.Name, RangeToSeq: seq})
	}); err != nil {
		t.Fatal(err)
	}
	w, _, err := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", p.Wake)
	if err != nil || w.State != StateQueued || len(w.Triggers) != 1 || w.Triggers[0].MsgSeq != seq {
		t.Fatal(w, err)
	}
}

func TestFreeTimeSharesActiveSlot(t *testing.T) {
	f := autonomyFixture(t)
	o := f.o
	release, err := o.FreeTimeSlot(f.ctx)
	if release == nil || err != nil {
		t.Fatal(err)
	}
	for _, k := range []Kind{KindCheck, KindPlan} {
		if o.takeSlot(store.Wake{Kind: k.Name, Chat: core.GroupChat(1)}) {
			t.Fatal(k)
		}
	}
	if !o.takeSlot(store.Wake{Kind: KindPrivate.Name, Chat: f.chat}) {
		t.Fatal("私聊槽位被占用")
	}
	o.releaseSlot(f.chat)
	release()
	o.d.Config.Slots = 1
	r := f.enqueue(f.msg("优先私聊"))
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": 0}, "wak_id=?", r.Wake)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if release, err := o.FreeTimeSlot(f.ctx); err != nil || release != nil {
		t.Fatal("未让出单槽", err)
	}
}
