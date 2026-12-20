package autonomy

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func planFixture(t *testing.T) *fixture {
	f := setup(t, true)
	f.Config.Autonomy.PlansEnabled = true
	f.Config.Autonomy.ActiveSendEnabled = true
	f.Config.Identity.MaintainerQQ = 777
	rt := wake.NewRuntimeStore(f.DB, f.Config, nil, f.Ledger, f.clock, nil)
	f.must(rt.Init(f.ctx))
	f.Wake = wake.New(wake.Deps{DB: f.DB, Runtime: rt, Clock: f.clock, Ledger: f.Ledger, Active: f.Service, OnReturnToSchedule: f.Return})
	return f
}

func (f *fixture) admit(chat core.ChatKey) {
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		typ, _, _ := core.ParseChat(chat)
		if _, err := tx.EnsureChat(f.ctx, chat, typ, "", f.clock.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(f.ctx, chat, store.ChatActive, "test", f.clock.Now())
		return err
	}))
}

func (f *fixture) planCall() gateway.Call {
	c := gateway.Call{Att: core.NewID("att"), Kind: "free_time", BatID: core.NewID("bat"), CanWriteBatch: true}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		l := visibility.ExposureLog{Ctx: f.ctx, Tx: tx, Att: c.Att, At: f.clock.Now()}
		if err := l.BeginAttempt(); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.Batch{ID: c.BatID, AttID: c.Att, State: "open", CreatedAt: f.clock.Now()})
	}))
	return c
}

func (f *fixture) publishPlan(c gateway.Call) error {
	m := memory.Service{PublishPlanTx: f.PublishPlanTx}
	return f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := m.PublishBatchTx(f.ctx, tx, c.BatID, f.clock.Now())
		return err
	})
}

func (f *fixture) createPlan(c gateway.Call, chat core.ChatKey, expiry time.Duration) string {
	now := f.clock.Now()
	end := now.Add(expiry)
	note := "私密备注"
	id, err := f.StagePlan(f.ctx, c, "create", PlanArgs{Target: chat, Due: &now, Expires: &end, Note: &note})
	f.must(err)
	f.must(f.publishPlan(c))
	return id
}

func (f *fixture) plan(id string) store.Plan {
	p, ok, err := store.Get[store.Plan](f.ctx, f.DB, "plan_id=?", id)
	f.must(err)
	if !ok {
		f.t.Fatal(id)
	}
	return p
}

func (f *fixture) due(id string) store.Job {
	j, ok, err := store.Get[store.Job](f.ctx, f.DB, "state='pending' AND dedupe_key=?", f.plan(id).JobKey)
	f.must(err)
	if !ok {
		f.t.Fatal("missing job", id)
	}
	return j
}

func (f *fixture) dispatched(id string) store.Wake {
	d, ok, err := store.Get[store.PlanDispatch](f.ctx, f.DB, "plan_id=? AND ver_id=?", id, f.plan(id).VerID)
	f.must(err)
	if !ok {
		f.t.Fatal("missing dispatch", id)
	}
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id=?", d.WakID)
	f.must(err)
	if !ok {
		f.t.Fatal("missing wake", d)
	}
	return w
}

func TestPlanScopeEpochAndStalePublish(t *testing.T) {
	f := planFixture(t)
	id := f.createPlan(f.planCall(), f.chat, time.Hour)
	c := f.planCall()
	c.Kind, c.Chat = "chat_private", core.PrivateChat(12345)
	f.admit(c.Chat)
	for _, key := range []string{id, "pln_missing"} {
		for _, op := range []string{"update", "cancel"} {
			if _, err := f.StagePlan(f.ctx, c, op, PlanArgs{ID: key}); !errors.Is(err, ErrPlanTarget) {
				t.Fatal(op, err)
			}
		}
		if rows, err := f.ListPlans(f.ctx, c, PlanArgs{ID: key}); len(rows) > 0 || !errors.Is(err, ErrPlanTarget) {
			t.Fatal(rows, err)
		}
	}
	if _, err := f.StagePlan(f.ctx, c, "create", PlanArgs{Target: f.chat}); !errors.Is(err, ErrPlanTarget) {
		t.Fatal(err)
	}
	if rows, err := f.ListPlans(f.ctx, c, PlanArgs{Target: f.chat}); len(rows) > 0 || !errors.Is(err, ErrPlanTarget) {
		t.Fatal(rows, err)
	}
	if rows, err := f.ListPlans(f.ctx, c, PlanArgs{}); len(rows) > 0 || err != nil {
		t.Fatal(rows, err)
	}
	old := f.plan(id)
	c = f.planCall()
	next := f.clock.Now().Add(time.Hour)
	_, err := f.StagePlan(f.ctx, c, "update", PlanArgs{ID: id, Due: &next})
	f.must(err)
	f.status(store.ChatLeft)
	f.status(store.ChatActive)
	if p := f.plan(id); p.State != "invalid" || p.VerID == old.VerID || p.TargetEpoch == f.runtime().ChatEpoch {
		t.Fatal(p)
	}
	var conflict *memory.ConflictError
	if err := f.publishPlan(c); !errors.As(err, &conflict) {
		t.Fatal(err)
	}
	f.reason("PLAN_INVALIDATED")
}

func TestPlanRecoveryMergeAndPassive(t *testing.T) {
	f := planFixture(t)
	expired := f.createPlan(f.planCall(), f.chat, time.Hour)
	a := f.createPlan(f.planCall(), f.chat, 10*time.Hour)
	b := f.createPlan(f.planCall(), f.chat, 11*time.Hour)
	old := f.due(b)
	c := f.planCall()
	due := f.clock.Now().Add(time.Minute)
	end := due.Add(12*time.Hour)
	_, err := f.StagePlan(f.ctx, c, "update", PlanArgs{ID: b, Due: &due, Expires: &end})
	f.must(err)
	f.must(f.publishPlan(c))
	f.must(f.PlanDue(f.ctx, old))
	f.reason("PLAN_SUPERSEDED")
	f.clock.at = f.clock.at.Add(8*time.Hour)
	f.must(f.Recover(f.ctx))
	if f.plan(expired).State != "expired" {
		t.Fatal("expired plan resurrected")
	}
	if n, err := store.Count[store.PlanNotification](f.ctx, f.DB, "plan_id=?", expired); err != nil || n != 0 {
		t.Fatal("过期不能提前确认通知", n, err)
	}
	job := f.due(a)
	f.must(f.PlanDue(f.ctx, job))
	f.must(f.Recover(f.ctx))
	f.must(f.PlanDue(f.ctx, job))
	w := f.dispatched(a)
	if w.ID != f.dispatched(b).ID || len(w.Triggers) != 2 {
		t.Fatal(w)
	}
	f.reason("PLAN_MERGED")
	r, err := f.Wake.Enqueue(f.ctx, wake.Request{Chat: f.chat, Kind: wake.KindMention.Name, Trigger: store.Trigger{MsgSeq: 1}})
	f.must(err)
	if r.Wake == w.ID {
		t.Fatal("mixed wakes")
	}
	f.must(f.PlanDue(f.ctx, f.due(a)))
	if !f.due(a).DueAt.After(f.clock.Now()) {
		t.Fatal("passive queue bypass")
	}
}

func TestPlanQuietMaintainer(t *testing.T) {
	f := planFixture(t)
	f.Config.Schedule.Enabled = true
	f.clock.at = time.Date(2026, 12, 20, 1, 0, 0, 0, time.FixedZone("CST", 8*3600))
	chat := core.PrivateChat(777)
	f.admit(chat)
	short := f.createPlan(f.planCall(), chat, 6*time.Hour + 30*time.Minute)
	long := f.createPlan(f.planCall(), chat, 9*time.Hour)
	f.must(f.PlanDue(f.ctx, f.due(short)))
	f.must(f.PlanDue(f.ctx, f.due(long)))
	if f.plan(short).State != "expired" {
		t.Fatal(short)
	}
	d := f.due(long).DueAt.Sub(f.clock.Now())
	if d < 390*time.Minute || d >= 400*time.Minute {
		t.Fatal(d)
	}
	r, err := f.Wake.Enqueue(f.ctx, wake.Request{Chat: chat, Kind: wake.KindPrivate.Name, Trigger: store.Trigger{MsgSeq: 1}})
	f.must(err)
	if r.Outcome != wake.Created {
		t.Fatal(r)
	}
}

func TestPlanExposureRecallAndInheritance(t *testing.T) {
	f := planFixture(t)
	seq := f.msg(false)
	c := f.planCall()
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		l := visibility.ExposureLog{Ctx: f.ctx, Tx: tx, Att: c.Att, Ses: "att:" + c.Att, At: f.clock.Now()}
		for range 2 {
			l.Add("message", strconv.FormatInt(seq, 10), "")
		}
		return l.Finish()
	}))
	id := f.createPlan(c, f.chat, time.Hour)
	read := gateway.Call{Kind: "chat_check", Chat: f.chat}
	rows, err := f.ListPlans(f.ctx, read, PlanArgs{})
	f.must(err)
	if len(rows) != 1 || rows[0].Note == "" {
		t.Fatal(rows)
	}
	next := f.planCall()
	now := f.clock.Now()
	_, err = f.StagePlan(f.ctx, next, "update", PlanArgs{ID: id, Due: &now})
	f.must(err)
	f.must(f.publishPlan(next))
	if !f.plan(id).ExposureComplete {
		t.Fatal("lost provenance")
	}
	f.must(f.PlanDue(f.ctx, f.due(id)))
	w := f.dispatched(id)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Message](f.ctx, tx, map[string]any{"recalled_at": store.Ms(now)}, "msg_seq=?", seq); err != nil {
			return err
		}
		ps, err := f.PlanContextTx(f.ctx, tx, w, "att")
		if err == nil && (len(ps) != 1 || ps[0].Note != "") {
			return errors.New("recalled source delivered")
		}
		return err
	}))
	f.reason("PLAN_NOTE_WITHHELD")
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return f.Finish(f.ctx, tx, w, true) }))
	if f.plan(id).State != "skipped" {
		t.Fatal("silent plan")
	}
	f.reason("PLAN_SKIPPED")
}

func TestPlanPrivateNoReply(t *testing.T) {
	f := planFixture(t)
	chat := core.PrivateChat(12345)
	f.admit(chat)
	for _, target := range []core.ChatKey{chat, f.chat} {
		for range 2 {
			f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
				w := store.Wake{ID: core.NewID("wak"), Chat: target, Kind: planEvent, State: wake.StateSucceeded, Triggers: []store.Trigger{}, CreatedAt: f.clock.Now()}
				if err := store.Insert(f.ctx, tx, &w); err != nil {
					return err
				}
				if err := reserve(f.ctx, tx, contact, target, w.ID, f.clock.Now()); err != nil {
					return err
				}
				return settle(f.ctx, tx, contact, w.ID, true, f.clock.Now())
			}))
		}
	}
	id := f.createPlan(f.planCall(), chat, time.Hour)
	f.must(f.PlanDue(f.ctx, f.due(id)))
	f.reason("PLAN_NO_REPLY_PAUSED")
	group := f.createPlan(f.planCall(), f.chat, time.Hour)
	f.must(f.PlanDue(f.ctx, f.due(group)))
	f.dispatched(group)
	f.clock.at = f.clock.at.Add(2*time.Minute)
	f.chat = chat
	f.msg(false)
	f.must(f.PlanDue(f.ctx, f.due(id)))
	f.dispatched(id)
}

func TestPlanDailyLastConcurrent(t *testing.T) {
	f := planFixture(t)
	f.Config.Autonomy.PlanDailyGlobal = 1
	other := core.GroupChat(222)
	f.admit(other)
	a := f.createPlan(f.planCall(), f.chat, time.Hour)
	b := f.createPlan(f.planCall(), other, time.Hour)
	var wg sync.WaitGroup
	for _, j := range []store.Job{f.due(a), f.due(b)} {
		wg.Go(func() {
			if err := f.PlanDue(context.Background(), j); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	n, err := store.Count[store.PlanDispatch](f.ctx, f.DB, "state='queued'")
	f.must(err)
	if n != 1 {
		t.Fatal(n)
	}
	f.reason("PLAN_RATE_LIMITED")
}

func TestPlanGrantRevokedAfterQueue(t *testing.T) {
	f := planFixture(t)
	c := f.planCall()
	src := core.PrivateChat(12345)
	f.admit(src)
	grant := store.Grant{GrantID: "grant1", MemID: "m", MemVerID: "v", TargetScope: "chat", TargetChat: f.chat, Action: "allow", CreatedAt: f.clock.Now()}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		seq, _, err := tx.InsertMessage(f.ctx, store.Message{Chat: src, Sender: core.QQPerson(12345), PlatformID: "source", Text: "private", ReceivedAt: f.clock.Now()})
		if err != nil {
			return err
		}
		ref := strconv.FormatInt(seq, 10)
		grant.CoveredSources = []string{ref}
		v := store.MemoryVersion{MemID: "m", VerID: "v", SourceChat: src, Provider: core.QQPerson(12345), Visibility: "private", Op: "create",
			Tags: []string{}, Subjects: []string{}, Scope: []byte("[]"), MergedFrom: []store.MergedRef{}, CreatedAt: f.clock.Now()}
		if err := store.Insert(f.ctx, tx, &v); err != nil {
			return err
		}
		if err := memory.UpsertEntityHeadTx(f.ctx, tx, "memory", "m", "v", false, f.clock.Now(), "bat"); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.SourceLink{OwnerType: "memory_ver", OwnerID: "v", SourceType: "message", SourceRef: ref,
			Provider: v.Provider, SourceChat: src, Visibility: "private"}); err != nil {
				return err
			}
		l := visibility.ExposureLog{Ctx: f.ctx, Tx: tx, Att: c.Att, Ses: "att:" + c.Att, At: f.clock.Now()}
		l.Add("memory", "m", "v")
		return l.Finish()
	}))
	id := f.createPlan(c, f.chat, time.Hour)
	p := f.plan(id)
	if visibility.PlanVisible(f.ctx, f.DB, id, p.VerID, true, f.chat) {
		t.Fatal("private memory leaked")
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return store.Insert(f.ctx, tx, &grant) }))
	if !visibility.PlanVisible(f.ctx, f.DB, id, p.VerID, true, f.chat) {
		t.Fatal("valid grant rejected")
	}
	f.must(f.PlanDue(f.ctx, f.due(id)))
	w := f.dispatched(id)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		grant.GrantID, grant.Action = "grant2", "revoke"
		grant.CreatedAt = grant.CreatedAt.Add(time.Millisecond)
		if err := store.Insert(f.ctx, tx, &grant); err != nil {
			return err
		}
		ps, err := f.PlanContextTx(f.ctx, tx, w, "a")
		if err == nil && (len(ps) != 1 || ps[0].Note != "") {
			return errors.New("grant not rechecked")
		}
		return err
	}))
	f.reason("PLAN_NOTE_WITHHELD")
}

func TestPlanLegacyAndMaintainer(t *testing.T) {
	f := planFixture(t)
	owner := core.PrivateChat(777)
	f.admit(owner)
	for _, target := range []core.ChatKey{f.chat, owner} {
		c := f.planCall()
		c.Chat, c.Kind, c.Ses = target, "chat_follow_up", core.NewID("ses")
		f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
			return store.Insert(f.ctx, tx, &store.Session{ID: c.Ses, Chat: target, State: "active", SystemParts: []byte("{}"), ModelUsage: []byte("{}"), OpenedAt: f.clock.Now()})
		}))
		id := f.createPlan(c, target, time.Hour)
		f.must(f.PlanDue(f.ctx, f.due(id)))
		w := f.dispatched(id)
		f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
			ps, err := f.PlanContextTx(f.ctx, tx, w, "a")
			if err != nil {
				return err
			}
			if len(ps) != 1 || (ps[0].Note != "") != (target == owner) {
				return errors.New("legacy disclosure")
			}
			return f.Finish(f.ctx, tx, w, false)
		}))
		if f.plan(id).State != "failed" {
			t.Fatal("retry exhaustion")
		}
	}
	f.reason("PLAN_NOTE_WITHHELD")
}

func TestPlanSilentWakeLifecycle(t *testing.T) {
	f := planFixture(t)
	b := f.installRunner()
	id := f.createPlan(f.planCall(), f.chat, time.Hour)
	f.must(f.PlanDue(f.ctx, f.due(id)))
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.Wake.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for end := time.Now().Add(5*time.Second); time.Now().Before(end); {
		if f.plan(id).State == "skipped" {
			if b.calls.Load() != 1 {
				t.Fatal("duplicate judgment")
			}
			return
		}
		time.Sleep(5*time.Millisecond)
	}
	t.Fatal("plan did not finish", f.plan(id))
}

func TestPlanCancelMergedAndCompleted(t *testing.T) {
	f := planFixture(t)
	a := f.createPlan(f.planCall(), f.chat, time.Hour)
	b := f.createPlan(f.planCall(), f.chat, time.Hour)
	f.must(f.PlanDue(f.ctx, f.due(a)))
	c := f.planCall()
	_, err := f.StagePlan(f.ctx, c, "cancel", PlanArgs{ID: a})
	f.must(err)
	f.must(f.publishPlan(c))
	w := f.dispatched(b)
	if f.plan(a).State != "cancelled" || len(w.Triggers) != 1 {
		t.Fatal(w)
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := f.PlanContextTx(f.ctx, tx, w, "att"); err != nil {
			return err
		}
		if err := tx.InsertOutbox(f.ctx, store.Outbox{ID: "out", Chat: f.chat, WakID: w.ID, State: store.OutPending, ExpiresAt: f.clock.Now().Add(time.Minute)}); err != nil {
			return err
		}
		return f.Finish(f.ctx, tx, w, true)
	}))
	if f.plan(b).State != "completed" {
		t.Fatal("expected completed")
	}
}

func TestPlanLimitsAndDisabledRecovery(t *testing.T) {
	f := planFixture(t)
	f.Config.Autonomy.PlanMaxPerChat = 1
	id := f.createPlan(f.planCall(), f.chat, time.Hour)
	c := f.planCall()
	now := f.clock.Now()
	if _, err := f.StagePlan(f.ctx, c, "create", PlanArgs{Target: f.chat, Due: &now}); !errors.Is(err, ErrPlanLimit) {
		t.Fatal(err)
	}
	end := now.Add(73*time.Hour)
	if _, err := f.StagePlan(f.ctx, c, "update", PlanArgs{ID: id, Expires: &end}); err == nil {
		t.Fatal("expiry cap")
	}
	p := f.plan(id)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return f.Sched.CancelByKey(f.ctx, tx, p.JobKey) }))
	f.Config.Autonomy.PlansEnabled = false
	f.must(f.Recover(f.ctx))
	n, err := store.Count[store.Job](f.ctx, f.DB, "kind='plan_due' AND state='pending'")
	f.must(err)
	if n != 0 || f.plan(id).State != "scheduled" {
		t.Fatal(n)
	}
	f.Config.Autonomy.PlansEnabled = true
	f.must(f.Recover(f.ctx))
	f.due(id)
}
