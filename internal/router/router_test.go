package router

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type fakeEnq struct {
	mu   sync.Mutex
	db   *store.DB
	reqs []wake.Request
}

// Enqueue 模拟 03：每次新建一条唤醒（写入 wakes，02 从这里计数）。
func (f *fakeEnq) Enqueue(ctx context.Context, req wake.Request) (wake.EnqueueResult, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	w := store.Wake{ID: core.NewID("wak"), Kind: req.Kind, Chat: req.Chat, State: "succeeded", Triggers: []store.Trigger{req.Trigger},
		CreatedAt: time.Now(), FirstTriggerAt: time.Now(), OriginPerson: string(req.Trigger.Sender), OriginReason: string(req.Trigger.Reason)}
	err := f.db.Write(ctx, func(tx *store.Tx) error { return store.Insert(ctx, tx, &w) })
	return wake.EnqueueResult{Wake: w.ID, Outcome: wake.Created}, err
}

func (f *fakeEnq) n() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reqs) }

type fx struct {
	sch *scheduler.Scheduler
	t   *testing.T
	ctx context.Context
	db  *store.DB
	r   *Router
	enq *fakeEnq
	g   core.ChatKey
}

func setup(t *testing.T) *fx {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	enq := &fakeEnq{db: db}
	cfg := DefaultConfig()
	cfg.IgnoredSenders = []int64{30009}
	f := &fx{t: t, ctx: ctx, db: db, enq: enq, g: core.GroupChat(30001),
		r: New(db, enq, core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}, cfg, nil, nil), sch: scheduler.New(db, nil, nil)}
	f.r.SetJobs(f.sch)
	_ = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, f.g, core.ChatGroup, "", time.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(ctx, f.g, store.ChatActive, "t", time.Now())
		return err
	})
	return f
}

func (f *fx) msg(sender int64, mod func(*store.Message)) int64 {
	m := store.Message{Chat: f.g, PlatformID: core.NewID("p"), Sender: core.QQPerson(sender), Origin: "realtime", Kind: core.KindChat,
		Text: "x", PlatformTime: time.Now(), ReceivedAt: time.Now()}
	if mod != nil {
		mod(&m)
	}
	var seq int64
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, m)
		return err
	})
	return seq
}

func (f *fx) lastReason(seq int64) core.ReasonCode {
	ds, _ := f.db.Decisions(f.ctx, "message", "m"+itoa(seq))
	if len(ds) == 0 {
		return ""
	}
	return ds[len(ds)-1].Reason
}

func TestRules(t *testing.T) {
	f := setup(t)
	cases := []struct {
		mod  func(*store.Message)
		from int64
		want core.ReasonCode
	}{
		{nil, 20001, "ROUTE_HOLD"},
		{func(m *store.Message) { m.AtMe = true }, 20001, "ROUTE_AT_ME"},
		{func(m *store.Message) { m.ReplyToMe = true }, 20001, "ROUTE_REPLY_TO_ME"},
		{func(m *store.Message) { m.NameMention = true }, 20001, "ROUTE_NAME_MENTION"},
		{func(m *store.Message) { m.AtMe = true }, 30009, "ROUTE_IGNORED_SENDER"},
		{func(m *store.Message) {
			m.AtMe, m.Origin, m.PlatformTime = true, "backfill", time.Now().Add(-3*time.Hour)
		}, 20001, "ROUTE_STALE_BACKFILL"},
	}
	for _, c := range cases {
		seq := f.msg(c.from, c.mod)
		f.r.OnMessage(f.ctx, seq)
		if got := f.lastReason(seq); got != c.want {
			t.Errorf("got %s want %s", got, c.want)
		}
	}
}

// 按人限制：10 分钟内第 6 次起推迟（02 §5）；维护者不受限
func TestPersonLimit(t *testing.T) {
	f := setup(t)
	for i := 0; i < 6; i++ {
		seq := f.msg(20001, func(m *store.Message) { m.AtMe = true })
		f.r.OnMessage(f.ctx, seq)
		if i == 5 && f.lastReason(seq) != "ROUTE_PERSON_LIMIT" {
			t.Fatalf("6th: %s", f.lastReason(seq))
		}
	}
	if f.enq.n() != 5 {
		t.Fatalf("enqueued %d", f.enq.n())
	}
	// 推迟写成 route_delayed 任务；再来一条替换为最新的那条，仍然只有一个（02 §5.2）
	last := f.msg(20001, func(m *store.Message) { m.AtMe = true })
	f.r.OnMessage(f.ctx, last)
	js, _ := store.List[store.Job](f.ctx, f.db, "", 0, "kind = ? AND state = ?", JobDelayed, "pending")
	if len(js) != 1 || string(js[0].Payload) != `{"msg_seq":`+itoa(last)+`}` || js[0].DueAt.Before(time.Now().Add(9*time.Minute)) {
		t.Fatalf("jobs %+v", js)
	}
	// 到期时限制仍满：由 02 再次推迟，不直接调用 03（AC-09-17）
	if err := f.r.DelayedHandler().Run(f.ctx, js[0]); err != nil || f.enq.n() != 5 || f.lastReason(last) != "ROUTE_PERSON_LIMIT" {
		t.Fatalf("resubmit: %v %d %s", err, f.enq.n(), f.lastReason(last))
	}
	// 会话停用时取消推迟中的触发
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error { return f.r.OnDeactivated(f.ctx, tx, f.g) })
	if n, _ := store.Count[store.Job](f.ctx, f.db, "kind = ? AND state = ?", JobDelayed, "pending"); n != 0 {
		t.Fatalf("pending after deactivate: %d", n)
	}
	for i := 0; i < 8; i++ {
		f.r.OnMessage(f.ctx, f.msg(10002, func(m *store.Message) { m.AtMe = true }))
	}
	if f.enq.n() != 13 {
		t.Fatalf("maintainer limited: %d", f.enq.n())
	}
}

// 接话跟进：窗口按发出时间打开；链长用完后关闭；非跟进的回复发出后链重新开始（02 §4）
func TestFollowUpChain(t *testing.T) {
	f := setup(t)
	f.r.cfg.FollowInterval = 0
	seq := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, seq)
	if f.lastReason(seq) != "ROUTE_HOLD" {
		t.Fatal("no window yet")
	}
	f.r.OnSent(f.ctx, f.g, "out_1", wake.KindMention.Name, time.Now())
	for i := 0; i < 6; i++ {
		s := f.msg(20001, nil)
		f.r.OnMessage(f.ctx, s)
		if f.lastReason(s) != "ROUTE_FOLLOW_UP" {
			t.Fatalf("follow-up %d: %s", i, f.lastReason(s))
		}
		f.r.OnSent(f.ctx, f.g, "out_x", wake.KindFollowUp.Name, time.Now()) // 她在跟进中回复：延长窗口，链继续
	}
	s := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, s)
	if f.lastReason(s) != "FOLLOWUP_CHAIN_LIMIT" {
		t.Fatalf("chain: %s", f.lastReason(s))
	}
	// 有人 @ 她，她回复发出后链重新开始
	f.r.OnSent(f.ctx, f.g, "out_2", wake.KindMention.Name, time.Now().Add(time.Millisecond))
	time.Sleep(5 * time.Millisecond)
	s = f.msg(20001, nil)
	f.r.OnMessage(f.ctx, s)
	if f.lastReason(s) != "ROUTE_FOLLOW_UP" {
		t.Fatalf("after restart: %s", f.lastReason(s))
	}
}

// 引用晚到使一条消息变成“引用她”，补全通知重复两次：只提交一次（AC-02-27）
func TestEnrichedOnce(t *testing.T) {
	f := setup(t)
	seq := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, seq)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](f.ctx, tx, map[string]any{"reply_to_me": true}, "msg_seq = ?", seq)
		return err
	})
	f.r.OnEnriched(f.ctx, seq)
	f.r.OnEnriched(f.ctx, seq)
	if f.enq.n() != 1 {
		t.Fatalf("enqueued %d", f.enq.n())
	}
}

func TestInputDebounceAndExtend(t *testing.T) {
	f := setup(t)
	cfg := DefaultConfig()
	cfg.InputDebounce = 40 * time.Millisecond
	cfg.InputDebounceMax = 150 * time.Millisecond
	f.r = New(f.db, f.enq, core.Identity{SelfQQ: 10001, MaintainerQQ: 99999}, cfg, nil, nil)
	t.Cleanup(f.r.Stop)

	s1 := f.msg(20001, func(m *store.Message) { m.AtMe = true })
	f.r.OnMessage(f.ctx, s1)
	if f.enq.n() != 0 {
		t.Fatalf("should debounce first message, got %d", f.enq.n())
	}
	time.Sleep(15 * time.Millisecond)
	// 同人紧接着发普通群消息：顺延防抖，不提前入队
	s2 := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, s2)
	time.Sleep(30 * time.Millisecond)
	if f.enq.n() != 0 {
		t.Fatalf("should extend debounce for same sender, got %d", f.enq.n())
	}
	time.Sleep(30 * time.Millisecond)
	if f.enq.n() != 1 {
		t.Fatalf("expected 1 merged enqueue after debounce, got %d", f.enq.n())
	}
}

func TestOnSilentOpensBriefWindow(t *testing.T) {
	f := setup(t)
	cfg := DefaultConfig()
	cfg.SilentFollowWindow = 60 * time.Second
	cfg.FollowInterval = 0
	f.r = New(f.db, f.enq, core.Identity{SelfQQ: 10001, MaintainerQQ: 99999}, cfg, nil, nil)
	t.Cleanup(f.r.Stop)

	// 群里被 @ 后沉默：打开短暂等待窗口，随后普通群消息可触发 follow_up
	f.r.OnSilent(f.ctx, f.g, "wak_1", wake.KindMention.Name, time.Now())
	s := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, s)
	if f.lastReason(s) != "ROUTE_FOLLOW_UP" {
		t.Fatalf("expected ROUTE_FOLLOW_UP after silent mention, got %s", f.lastReason(s))
	}
}

func TestFollowUpSilentNotCountedAndConsecutiveSilentCloses(t *testing.T) {
	f := setup(t)
	f.r.cfg.FollowInterval = 0
	f.r.cfg.ChainMax = 2
	f.r.cfg.SilentCloseCount = 3

	f.r.OnSent(f.ctx, f.g, "out_init", wake.KindMention.Name, time.Now())

	// 第 1 次跟进：开口发言（计入链长 = 1）
	s1 := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, s1)
	if f.lastReason(s1) != "ROUTE_FOLLOW_UP" {
		t.Fatalf("follow 1: %s", f.lastReason(s1))
	}
	f.r.OnSent(f.ctx, f.g, "out_f1", wake.KindFollowUp.Name, time.Now())

	// 连续 2 次跟进输出 [沉默]：不占 ChainMax 额度，也不提前关窗
	for i := 0; i < 2; i++ {
		s := f.msg(20001, nil)
		f.r.OnMessage(f.ctx, s)
		if f.lastReason(s) != "ROUTE_FOLLOW_UP" {
			t.Fatalf("silent follow %d: %s", i, f.lastReason(s))
		}
		var lastWake store.Wake
		ws, _ := store.List[store.Wake](f.ctx, f.db, "created_at DESC", 1, "chat = ?", string(f.g))
		lastWake = ws[0]
		f.r.OnSilent(f.ctx, f.g, lastWake.ID, wake.KindFollowUp.Name, time.Now())
	}

	// 再来 1 次跟进并开口（此时链长仍只=1<2，放行；开口后连续沉默计数归零，链长变 2）
	sSpeak := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, sSpeak)
	if f.lastReason(sSpeak) != "ROUTE_FOLLOW_UP" {
		t.Fatalf("spoken after 2 silents should pass, got %s", f.lastReason(sSpeak))
	}
	f.r.OnSent(f.ctx, f.g, "out_f2", wake.KindFollowUp.Name, time.Now())

	// 此时模拟中途收到 @她（即使被合并为 WAKE_COVERED，不经 OnSent(mention)），链长也应立即重置！
	time.Sleep(5 * time.Millisecond)
	sAt := f.msg(20001, func(m *store.Message) { m.AtMe = true })
	f.r.OnMessage(f.ctx, sAt)
	if f.lastReason(sAt) != "ROUTE_AT_ME" {
		t.Fatalf("mention: %s", f.lastReason(sAt))
	}
	// 重置后模拟跟进轮连续 3 次 [沉默]：前 2 次放行，第 3 次沉默后立刻提前关窗！
	for i := 0; i < 3; i++ {
		time.Sleep(2 * time.Millisecond)
		s := f.msg(20001, nil)
		f.r.OnMessage(f.ctx, s)
		if f.lastReason(s) != "ROUTE_FOLLOW_UP" {
			t.Fatalf("post-reset follow %d: %s", i, f.lastReason(s))
		}
		ws, _ := store.List[store.Wake](f.ctx, f.db, "created_at DESC", 1, "chat = ?", string(f.g))
		f.r.OnSilent(f.ctx, f.g, ws[0].ID, wake.KindFollowUp.Name, time.Now())
	}
	// 窗口已因连续 3 次沉默提前关闭，下一条普通群消息进入 ROUTE_HOLD
	sAfter := f.msg(20001, nil)
	f.r.OnMessage(f.ctx, sAfter)
	if f.lastReason(sAfter) != "ROUTE_HOLD" {
		t.Fatalf("expected ROUTE_HOLD after 3 consecutive silents, got %s", f.lastReason(sAfter))
	}
	fs, ok, _ := store.Get[store.FollowupState](f.ctx, f.db, "chat = ?", string(f.g))
	if !ok || fs.ClosedReason != "FOLLOWUP_SILENT_CLOSE" {
		t.Fatalf("expected closed_reason=FOLLOWUP_SILENT_CLOSE, got %+v", fs)
	}
}
