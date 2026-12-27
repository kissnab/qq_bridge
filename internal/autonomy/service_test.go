package autonomy

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type clock struct { at time.Time }
func (c *clock) Now() time.Time { return c.at }

type fixture struct {
	*Service
	t *testing.T
	ctx context.Context
	clock *clock
	chat core.ChatKey
	limits map[usage.Scope]int64
}

func setup(t *testing.T, enabled bool) *fixture {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults()
	cfg.Autonomy.Enabled, cfg.Autonomy.AttentionEnabled = enabled, enabled
	c := &clock{time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local)}
	u := usage.DefaultConfig()
	u.PriorityGuardEnabled = enabled
	ledger := usage.New(db, u, c, nil)
	s := &Service{DB: db, Config: cfg, Clock: c, Ledger: ledger, Sched: scheduler.New(db, c, nil)}
	rt := wake.NewRuntimeStore(db, cfg, nil, ledger, c, nil)
	if err := rt.Init(ctx); err != nil {
		t.Fatal(err)
	}
	s.Wake = wake.New(wake.Deps{DB: db, Clock: c, Runtime: rt, Ledger: ledger, Active: s, OnReturnToSchedule: s.Return})
	s.Register()
	f := &fixture{s, t, ctx, c, core.GroupChat(10001), u.Limits}
	f.status(store.ChatActive)
	f.must(s.Recover(ctx))
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) status(status store.ChatStatus) {
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := tx.EnsureChat(f.ctx, f.chat, core.ChatGroup, "测试群", f.clock.Now())
		if err != nil {
			return err
		}
		_, c, err := tx.SetChatStatus(f.ctx, f.chat, status, "test", f.clock.Now())
		if err != nil {
			return err
		}
		return f.OnEpochChanged(f.ctx, tx, f.chat, c.ChatEpoch)
	}))
}

func (f *fixture) job() store.Job {
	rows, err := store.List[store.Job](f.ctx, f.DB, "", 0, "kind = ? AND chat = ? AND state = 'pending'", JobChatCheck, f.chat)
	f.must(err)
	if len(rows) != 1 {
		f.t.Fatal(rows)
	}
	return rows[0]
}

func (f *fixture) poll() {
	j := f.job()
	f.clock.at = j.DueAt
	f.must(f.Sched.RunInline(f.ctx, j.DedupeKey, scheduler.Handler{Kind: JobChatCheck, Run: f.Check, Timeout: time.Minute}))
}

func (f *fixture) runtime() store.AttentionRuntime {
	r, ok, err := store.Get[store.AttentionRuntime](f.ctx, f.DB, "chat = ?", f.chat)
	f.must(err)
	if !ok {
		f.t.Fatal("missing runtime")
	}
	return r
}

func (f *fixture) reason(code core.ReasonCode) {
	d, err := f.DB.DecisionsByReason(f.ctx, code)
	f.must(err)
	if len(d) == 0 {
		f.t.Fatal(code)
	}
}

func (f *fixture) msg(self bool) int64 {
	var seq int64
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{Chat: f.chat, PlatformID: core.NewID("p"),
			Sender: core.QQPerson(12345), Kind: core.KindChat, FromSelf: self, Origin: "realtime",
			Segments: []core.Segment{{Type:"text", Data: map[string]any{"text":"你好"}}}, Text:"你好",
			PlatformTime: f.clock.Now(), ReceivedAt: f.clock.Now()})
		return err
	}))
	return seq
}

func (f *fixture) stage(kind string, m int64) string {
	id := core.NewID("bat")
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.Batch{ID: id, AttID: core.NewID("att"), State:"open", CreatedAt: f.clock.Now()})
	}))
	f.must(f.StageAttention(f.ctx, gateway.Call{Kind: kind, Chat: f.chat, BatID: id, CanWriteBatch: true}, f.chat, m, "私密备注"))
	return id
}

func (f *fixture) publish(id string, abort error) error {
	s := &memory.Service{PublishAttentionTx: f.PublishAttentionTx}
	return f.DB.Write(f.ctx, func(tx *store.Tx) error {
		n, err := s.PublishBatchTx(f.ctx, tx, id, f.clock.Now())
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("missing publish")
		}
		return abort
	})
}

func TestAttentionBatchAndPrivacy(t *testing.T) {
	f := setup(t, true)
	discarded := f.stage("chat_mention", 20)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Batch](f.ctx, tx, map[string]any{"state": "discarded"}, "bat_id = ?", discarded)
		return err
	}))
	if !errors.Is(f.publish(discarded, nil), memory.ErrWriteFenced) {
		t.Fatal("discarded batch published")
	}
	first, stale := f.stage("chat_mention", 1), f.stage("reflection_main", 42)
	f.reason("ATTENTION_CLAMPED")
	before := f.job()
	stop := errors.New("discard")
	if !errors.Is(f.publish(first, stop), stop) || !f.job().DueAt.Equal(before.DueAt) || f.runtime().SettingVer != "" {
		t.Fatal("rollback")
	}
	f.must(f.publish(first, nil))
	st, _, err := store.Get[store.AttentionState](f.ctx, f.DB, "chat = ?", f.chat)
	f.must(err)
	if st.IntervalMin != 15 || st.VerID != f.runtime().SettingVer || f.job().DueAt.Sub(f.clock.Now()) != 15*time.Minute {
		t.Fatal(st)
	}
	var conflict *memory.ConflictError
	if !errors.As(f.publish(stale, nil), &conflict) {
		t.Fatal("stale base accepted")
	}
	f.must(f.publish(f.stage("reflection_main", 37), nil))
	rows, err := f.List(f.ctx, "reflection_main")
	f.must(err)
	if len(rows) != 1 || rows[0].Note != "私密备注" {
		t.Fatal(rows)
	}
	b := ctxbuild.New(f.DB, ctxbuild.DefaultConfig(), core.Identity{SelfQQ: 99999}, f.clock)
	b.AttentionEnabled = f.Allows
	seq := f.msg(false)
	res, err := b.Build(f.ctx, ctxbuild.BuildSpec{Chat: f.chat, Att: core.NewID("att"), Ses: core.NewID("ses"), NewSession: true, ToSeq: seq, Triggers: []int64{seq}})
	f.must(err)
	p := string(res.Prompt)
	if strings.Contains(p,"私密备注") || !strings.Contains(p,"37 分钟") || !strings.Contains(p,"10:37") || !strings.Contains(p,"attention_set") || !strings.Contains(p,"热聊") || strings.Contains(p,"无需重复设置") {
		t.Fatal(p)
	}
}

func TestEmptyBackoff(t *testing.T) {
	f := setup(t, true)
	for i, d := range []time.Duration{2*time.Hour, 4*time.Hour, 4*time.Hour} {
		if i == 1 {
			f.msg(true)
		}
		f.poll()
		if r := f.runtime(); r.EmptyStreak != int64(i+1) || f.job().DueAt.Sub(f.clock.Now()) != d {
			t.Fatal(r)
		}
	}
	f.reason("CHECK_NO_NEW_MSG")
	n, err := store.Count[store.Reservation](f.ctx, f.DB, "1=1")
	f.must(err)
	if n != 0 || f.runtime().PendingWak != "" {
		t.Fatal("unexpected usage")
	}
}

func TestFloorAndEpoch(t *testing.T) {
	f := setup(t, true)
	f.limits[usage.ScopeCheck] = 0
	seq := f.msg(false)
	f.poll()
	r := f.runtime()
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", r.PendingWak)
	f.must(err)
	if !ok || w.Priority != 5 || !w.Triggers[0].Floor {
		t.Fatal(w)
	}
	f.reason("CHECK_GUARANTEE_USED")
	w.RangeToSeq = seq
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"state": wake.StateSucceeded}, "wak_id = ?", w.ID); err != nil {
			return err
		}
		return f.Finish(f.ctx, tx, w, true)
	}))
	f.msg(false)
	f.poll()
	f.reason("CHECK_BUDGET_LIMIT")
	old := f.job()
	f.status(store.ChatLeft)
	f.status(store.ChatActive)
	f.must(f.Check(f.ctx, old))
	f.reason("CHECK_EPOCH_STALE")
	if f.runtime().ChatEpoch <= r.ChatEpoch || f.job().ID == old.ID {
		t.Fatal("revived old job")
	}
	f.limits[usage.ScopeTotal] = 0
	f.msg(false)
	f.poll()
	f.reason("CHECK_GUARANTEE_DEFERRED")
	if f.runtime().PendingWak != "" {
		t.Fatal("reserved despite total limit")
	}
}

func TestLastContactConcurrent(t *testing.T) {
	f := setup(t, true)
	f.Config.Autonomy.ActiveSendEnabled = true
	f.Config.Autonomy.ActiveSendGlobalDaily = 1
	var won atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 2 {
		f.chat = core.GroupChat(int64(20000+i))
		f.status(store.ChatActive)
		w := store.Wake{ID: core.NewID("wak"), Chat: f.chat, Kind: JobChatCheck, Triggers: []store.Trigger{{ChatEpoch: f.runtime().ChatEpoch}}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var ok bool
			err := f.DB.Write(f.ctx, func(tx *store.Tx) error {
				var err error
				ok, err = f.ReserveContactTx(f.ctx, tx, w)
				return err
			})
			if err != nil {
				t.Error(err)
			} else if ok {
				won.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if won.Load() != 1 {
		t.Fatal(won.Load())
	}
	f.must(f.Recover(f.ctx))
	n, err := store.Count[store.AutonomyEvent](f.ctx, f.DB, "state = 'reserved'")
	f.must(err)
	if n != 0 {
		t.Fatal(n)
	}
}

func TestDisabled(t *testing.T) {
	f := setup(t, false)
	f.must(f.Sched.Recover(f.ctx))
	n, err := store.Count[store.Job](f.ctx, f.DB, "1=1")
	f.must(err)
	if n != 0 {
		t.Fatal(n)
	}
	r, err := f.Wake.Enqueue(f.ctx, wake.Request{Chat: f.chat, Kind: JobChatCheck})
	f.must(err)
	if r.Outcome != wake.Returned {
		t.Fatal(r)
	}
}

func TestCheckWithdrawalAndRetry(t *testing.T) {
	f := setup(t, true)
	f.msg(false)
	f.poll()
	id := f.runtime().PendingWak
	if id == "" {
		t.Fatal("missing check")
	}
	res, err := f.Wake.Enqueue(f.ctx, wake.Request{Kind: wake.KindMention.Name, Chat: f.chat})
	f.must(err)
	if res.Outcome != wake.Created || f.runtime().PendingWak != "" {
		t.Fatal(res)
	}
	f.poll()
	n, err := store.Count[store.AutonomyEvent](f.ctx, f.DB, "state = 'reserved'")
	f.must(err)
	if n != 0 || f.runtime().FailureStreak != 0 {
		t.Fatal("withdrawal leaked quota")
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"state": wake.StateCancelled}, "wak_id = ?", res.Wake)
		return err
	}))
	f.poll()
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", f.runtime().PendingWak)
	f.must(err)
	if !ok {
		t.Fatal("missing retry")
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return f.Finish(f.ctx, tx, w, false) }))
	if f.runtime().FailureStreak != 1 || f.job().DueAt.Sub(f.clock.Now()) != 2*time.Hour {
		t.Fatal(f.runtime())
	}
}

func TestContactSettlement(t *testing.T) {
	f := setup(t, true)
	w := store.Wake{ID: core.NewID("wak"), Kind: JobChatCheck, Chat: f.chat, State: wake.StateSucceeded,
		Triggers: []store.Trigger{{ChatEpoch: f.runtime().ChatEpoch}}}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		if ok, err := f.ReserveContactTx(f.ctx, tx, w); err != nil || ok {
			return errors.New("default send allowed")
		}
		return store.Insert(f.ctx, tx, &w)
	}))
	f.Config.Autonomy.ActiveSendEnabled = true
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		ok, err := f.ReserveContactTx(f.ctx, tx, w)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("contact refused")
		}
		for i := range 2 {
			o := store.Outbox{ID: core.NewID("out"), WakID: w.ID, Chat: f.chat, Ordinal: i, State: store.OutPending, ExpiresAt: f.clock.Now().Add(time.Minute)}
			if err := store.Insert(f.ctx, tx, &o); err != nil {
				return err
			}
		}
		if err := f.ReserveMessagesTx(f.ctx, tx, w); err != nil {
			return err
		}
		rows, err := store.List[store.Outbox](f.ctx, tx, "ordinal", 0, "wak_id = ?", w.ID)
		if err != nil {
			return err
		}
		for i, o := range rows {
			if ok, err := f.BeforeSend(f.ctx, tx, o); !ok || err != nil {
				return errors.New("send refused")
			}
			state := []store.OutState{store.OutFailed, store.OutUnknown}[i]
			if _, err := tx.UpdateOutbox(f.ctx, o.ID, store.OutboxUpdate{From: store.OutPending, To: state}); err != nil {
				return err
			}
			if err := f.SettleSend(f.ctx, tx, o, state); err != nil {
				return err
			}
			if err := f.SettleSend(f.ctx, tx, o, store.OutSent); err != nil {
				return err
			}
		}
		return nil
	}))
	for state, want := range map[string]int64{"consumed": 2,"released": 1,"reserved": 0} {
		n, err := store.Count[store.AutonomyEvent](f.ctx, f.DB, "state = ?", state)
		f.must(err)
		if n != want {
			t.Fatal(state, n)
		}
	}
	if !f.runtime().CooldownUntil.After(f.clock.Now()) {
		t.Fatal("missing cooldown")
	}
}

func TestFloorScanAndQuiet(t *testing.T) {
	f := setup(t, true)
	f.msg(false)
	f.clock.at = f.clock.at.Add(10 * time.Hour)
	f.must(f.Scan(f.ctx, store.Job{}))
	f.must(f.Scan(f.ctx, store.Job{}))
	f.poll()
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", f.runtime().PendingWak)
	f.must(err)
	if !ok || w.Priority != 5 {
		t.Fatal(w)
	}
	f.status(store.ChatLeft)
	f.status(store.ChatActive)
	f.msg(false)
	f.Config.Schedule.Enabled = true
	f.Config.Schedule.QuietHours = "23:00-07:30"
	f.clock.at = time.Date(2026, 12, 22, 23, 30, 0, 0, time.FixedZone("CST", 8*3600))
	end := wake.QuietUntil(f.Config.Schedule, f.clock.Now())
	f.must(f.Check(f.ctx, f.job()))
	f.reason("CHECK_QUIET_HOURS")
	if d := f.job().DueAt.Sub(end); d < 0 || d > 10*time.Minute {
		t.Fatal(d)
	}
}

func TestCheckReadOnlyThrottleAndDenyReasons(t *testing.T) {
	f := setup(t, true)
	f.Config.Autonomy.ActiveSendEnabled = true
	f.Config.Autonomy.ActiveSendPerChatDaily = 1
	f.Config.Autonomy.ActiveSendGlobalDaily = 5

	// 1) 首轮巡群并发出 1 次主动联系，消耗掉单群日限
	f.msg(false)
	f.poll()
	w1, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", f.runtime().PendingWak)
	f.must(err)
	if !ok {
		t.Fatal("missing first check wake")
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		ok, err := f.ReserveContactTx(f.ctx, tx, w1)
		if err != nil || !ok {
			t.Fatalf("first ReserveContactTx failed: ok=%v err=%v", ok, err)
		}
		if err := store.Insert(f.ctx, tx, &store.Outbox{
			ID: "out_1", WakID: w1.ID, Chat: f.chat, Source: "reply", State: store.OutPending,
			Text: "hi", ExpiresAt: f.clock.Now().Add(time.Hour),
		}); err != nil {
			return err
		}
		if err := f.ReserveMessagesTx(f.ctx, tx, w1); err != nil {
			return err
		}
		o, _, err := store.Get[store.Outbox](f.ctx, tx, "out_id = ?", "out_1")
		if err != nil {
			return err
		}
		if err := f.SettleSend(f.ctx, tx, o, store.OutSent); err != nil {
			return err
		}
		if _, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"state": wake.StateSucceeded}, "wak_id = ?", w1.ID); err != nil {
			return err
		}
		return f.Finish(f.ctx, tx, w1, true)
	}))

	// 冷却期内应判定为只读且返回 ACTIVE_SEND_COOLDOWN
	if !f.IsCheckReadOnly(f.ctx, f.chat) {
		t.Fatal("expected read-only after daily active contact limit")
	}
	f.clock.at = f.clock.at.Add(65 * time.Minute)
	// 超过冷却期但单群主动联系已满，应返回 ACTIVE_SEND_DAILY_LIMIT
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		reason, err := f.ActiveSendDenyReasonTx(f.ctx, tx, w1)
		if err != nil {
			return err
		}
		if reason != "ACTIVE_SEND_DAILY_LIMIT" {
			t.Fatalf("want ACTIVE_SEND_DAILY_LIMIT, got %q", reason)
		}
		return nil
	}))

	// 2) 新消息到来但距离上次巡群未满 3 小时，应触发 CHECK_READONLY_THROTTLED 降频推迟
	f.msg(false)
	f.must(f.Check(f.ctx, f.job()))
	f.reason("CHECK_READONLY_THROTTLED")
	if f.runtime().PendingWak != "" {
		t.Fatalf("expected throttled check without pending wake, got %q", f.runtime().PendingWak)
	}

	// 3) 推进到 3 小时之后，允许低频只读巡群入队
	f.clock.at = f.clock.at.Add(2 * time.Hour)
	f.must(f.Check(f.ctx, f.job()))
	if f.runtime().PendingWak == "" {
		t.Fatal("expected low-frequency read-only check after 3h")
	}
}

func TestCheckCooldownReasons(t *testing.T) {
	for _, mode := range []string{"reserved", "cooldown"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, true)
			f.msg(false)
			until := f.job().DueAt.Add(20 * time.Minute)
			f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
				if mode == "reserved" {
					return reserve(f.ctx, tx, contact, f.chat, "sending", f.clock.Now())
				}
				_, err := store.Update[store.AttentionRuntime](f.ctx, tx, map[string]any{
					"cooldown_until": store.Ms(until),
					"updated_at":     store.Ms(f.clock.Now()),
				}, "chat=?", f.chat)
				return err
			}))
			f.poll()
			f.reason("CHECK_COOLDOWN")
			rows, err := f.DB.DecisionsByReason(f.ctx, "CHECK_DAILY_LIMIT")
			f.must(err)
			if !core.ValidReason("CHECK_COOLDOWN") || len(rows) != 0 || f.runtime().PendingWak != "" ||
				mode == "cooldown" && !f.job().DueAt.Equal(until) {
				t.Fatal(rows, f.runtime())
			}
		})
	}
}

func TestCheckReturnReasons(t *testing.T) {
	for _, reason := range []string{"WAKE_BRAIN_DOWN", "WAKE_PRO_BRAKE", "WAKE_DEFERRED:budget"} {
		for _, priority := range []int{5, 6} {
			want := core.ReasonCode("CHECK_BRAIN_DOWN")
			if reason == "WAKE_DEFERRED:budget" {
				want = "CHECK_BUDGET_LIMIT"
			}
			if priority == 5 {
				want = "CHECK_GUARANTEE_DEFERRED"
			}
			t.Run(reason+"/"+string(want), func(t *testing.T) {
				f := setup(t, true)
				f.msg(false)
				f.poll()
				w := store.Wake{Kind: JobChatCheck, Chat: f.chat, ID: f.runtime().PendingWak, Priority: priority, DeferReason: reason}
				if w.ID == "" || !core.ValidReason(want) {
					t.Fatal(w, want)
				}
				f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
					// 当天已用过保底，使预算不足分支直接延期。
					if _, err := store.Update[store.AttentionRuntime](f.ctx, tx, map[string]any{
						"floor_day":  day(f.clock.Now()),
						"updated_at": store.Ms(f.clock.Now()),
					}, "chat=?", f.chat); err != nil {
						return err
					}
					return f.Return(f.ctx, tx, w)
				}))
				for _, code := range []core.ReasonCode{"CHECK_BRAIN_DOWN", "CHECK_BUDGET_LIMIT", "CHECK_GUARANTEE_DEFERRED"} {
					rows, err := f.DB.DecisionsByReason(f.ctx, code)
					f.must(err)
					if (len(rows) > 0) != (code == want) {
						t.Fatal(code, want, rows)
					}
				}
			})
		}
	}
}

func TestPublishAttentionDuringCheck(t *testing.T) {
	f := setup(t, true)
	f.msg(false)
	f.poll()
	before := f.runtime()
	f.must(f.publish(f.stage("reflection_main", 24), nil))
	after := f.runtime()
	n, err := store.Count[store.Job](f.ctx, f.DB, "kind=? AND state IN ('pending','running')", JobChatCheck)
	f.must(err)
	if before.PendingWak == "" || before.PendingWak != after.PendingWak || !before.NextDueAt.Equal(after.NextDueAt) ||
		after.SettingVer == "" || n != 0 {
		t.Fatal(before, after, n)
	}
	f.clock.at = f.clock.at.Add(time.Minute)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		return f.Finish(f.ctx, tx, store.Wake{ID: after.PendingWak, Chat: f.chat, Kind: JobChatCheck}, true)
	}))
	if f.runtime().PendingWak != "" || f.job().DueAt.Sub(f.clock.Now()) != 24*time.Minute {
		t.Fatal(f.runtime())
	}
}

func TestPublishAttentionHonorsCooldown(t *testing.T) {
	f := setup(t, true)
	until := f.clock.Now().Add(45 * time.Minute)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.AttentionRuntime](f.ctx, tx, map[string]any{
			"cooldown_until": store.Ms(until),
			"updated_at":     store.Ms(f.clock.Now()),
		}, "chat=?", f.chat)
		return err
	}))
	f.must(f.publish(f.stage("chat_mention", 20), nil))
	if !f.runtime().NextDueAt.Equal(until) || !f.job().DueAt.Equal(until) {
		t.Fatal(f.runtime(), f.job())
	}
}

func TestHotAttentionDefaultsAndAllowList(t *testing.T) {
	f := setup(t, true)
	c := f.Config
	c.Autonomy.CheckDefaultInterval.Duration = 28 * time.Minute
	f.must(f.ApplyHotConfig(f.ctx, c))
	if f.job().DueAt.Sub(f.clock.Now()) != 28*time.Minute {
		t.Fatal(f.job())
	}
	f.must(f.publish(f.stage("chat_mention", 22), nil))
	c.Autonomy.CheckDefaultInterval.Duration = 32 * time.Minute
	f.must(f.ApplyHotConfig(f.ctx, c))
	if f.job().DueAt.Sub(f.clock.Now()) != 22*time.Minute {
		t.Fatal("explicit interval lost")
	}
	c.Autonomy.AttentionAllowChats = []string{string(core.GroupChat(99999))}
	f.must(f.ApplyHotConfig(f.ctx, c))
	n, err := store.Count[store.Job](f.ctx, f.DB, "kind=? AND state='pending'", JobChatCheck)
	f.must(err)
	if f.Allows(f.chat) || n != 0 {
		t.Fatal(n)
	}
	c.Autonomy.AttentionAllowChats = nil
	f.must(f.ApplyHotConfig(f.ctx, c))
	if !f.Allows(f.chat) || f.job().DueAt.Sub(f.clock.Now()) != 22*time.Minute {
		t.Fatal(f.runtime())
	}
}
