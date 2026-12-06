package wake

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type fakeBrain struct {
	mu      sync.Mutex
	results []brain.Result
	specs   []brain.RunSpec
	block   chan struct{}
}

func (f *fakeBrain) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	f.specs = append(f.specs, spec)
	var r brain.Result
	if len(f.results) > 0 {
		r, f.results = f.results[0], f.results[1:]
	} else {
		r = ok("[沉默]")
	}
	f.mu.Unlock()
	if spec.BeforeDeliver != nil {
		if err := spec.BeforeDeliver(ctx, 0); err != nil {
			return brain.Result{ErrorClass: brain.ErrDeliveryRecordFailed, Runs: []brain.RunRecord{{}}}
		}
	}
	if len(r.Runs) == 0 {
		r.Runs = []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: r.OK, ResultJSON: []byte(`{}`)}}
	}
	if spec.Usage != nil {
		for _, run := range r.Runs {
			if run.Delivered {
				_ = spec.Usage.MarkDelivering(ctx, run.RunNo)
			}
			_ = spec.Usage.RunEnd(ctx, run.RunNo, run.Usage, run.ModelEnd, run.UsageKnown || r.OK)
		}
	}
	return r
}

func (f *fakeBrain) calls() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.specs) }

func ok(text string) brain.Result {
	silent := text == "[沉默]"
	var msgs []brain.ReplyMessage
	if !silent {
		msgs = []brain.ReplyMessage{{Text: text}}
	}
	return brain.Result{OK: true, ClaudeSessionID: "cs-1", Reply: brain.ChatReply{Silent: silent, Messages: msgs}}
}

func fail(c brain.ErrorClass) brain.Result {
	return brain.Result{ErrorClass: c, Runs: []brain.RunRecord{{Delivered: true, ResultJSON: []byte(`{}`)}}}
}

type fakeStager struct {
	mu  sync.Mutex
	got []StageInput
}

func (s *fakeStager) Stage(_ context.Context, _ *store.Tx, in StageInput) (int, error) {
	s.mu.Lock()
	s.got = append(s.got, in)
	s.mu.Unlock()
	return len(in.Reply.Messages), nil
}
func (s *fakeStager) Kick() {}

type fx struct {
	t     *testing.T
	ctx   context.Context
	db    *store.DB
	o     *Orchestrator
	brain *fakeBrain
	chat  core.ChatKey
}

func setup(t *testing.T, results ...brain.Result) *fx {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	os.WriteFile(filepath.Join(dir, "base.md"), []byte("你是 c小姐。"), 0o600)
	id := core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}
	cc := ctxbuild.DefaultConfig()
	cc.IdentityPath = filepath.Join(dir, "base.md")
	fb := &fakeBrain{results: results}
	cfg := DefaultConfig()
	cfg.BackoffDefault, cfg.BackoffServer = 10*time.Millisecond, 10*time.Millisecond
	o := New(Deps{DB: db, Brain: fb, Builder: ctxbuild.New(db, cc, id, nil), Ledger: usage.New(db, usage.DefaultConfig(), nil, nil),
		Stager: &fakeStager{}, Identity: id, Config: cfg})
	f := &fx{t: t, ctx: ctx, db: db, o: o, brain: fb, chat: id.MaintainerChat()}
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.EnsureChat(ctx, f.chat, core.ChatPrivate, "", time.Now())
		return err
	})
	return f
}

func (f *fx) msg(text string) int64 {
	var seq int64
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{Chat: f.chat, PlatformID: core.NewID("p"), Sender: core.QQPerson(10002), Origin: "realtime",
			Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": text}}}, Text: text, PlatformTime: time.Now(), ReceivedAt: time.Now()})
		return err
	})
	return seq
}

func (f *fx) enqueue(seq int64) EnqueueResult {
	f.t.Helper()
	r, err := f.o.Enqueue(f.ctx, Request{Kind: KindPrivate.Name, Chat: f.chat, Trigger: store.Trigger{Reason: "ROUTE_PRIVATE", MsgSeq: seq, Sender: core.QQPerson(10002)},
		NotBefore: time.Now()})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// runNow 跳过防抖，直接执行到唤醒结束。
func (f *fx) runNow(id string) store.Wake {
	f.t.Helper()
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id = ?", id)
		return err
	})
	f.o.schedule(f.ctx)
	f.o.wg.Wait()
	w, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", id)
	return w
}

func TestMergeAndCover(t *testing.T) {
	f := setup(t)
	a, b := f.msg("1"), f.msg("2")
	r1, r2 := f.enqueue(a), f.enqueue(b)
	if r1.Outcome != Created || r2.Outcome != Merged || r1.Wake != r2.Wake {
		t.Fatalf("%+v %+v", r1, r2)
	}
	w, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", r1.Wake)
	if len(w.Triggers) != 2 || w.Triggers[1].MsgSeq != b || w.OriginReason != "ROUTE_PRIVATE" {
		t.Fatalf("triggers %+v", w)
	}
	w = f.runNow(r1.Wake)
	if w.State != StateSucceeded {
		t.Fatalf("%+v", w)
	}
	// 已被处理的触发：入队时直接返回 Covered（03 §3.4 时点 2）
	if r := f.enqueue(a); r.Outcome != Covered {
		t.Fatalf("%+v", r)
	}
}

func TestRetryThenSucceed(t *testing.T) {
	f := setup(t, fail(brain.ErrCrash), ok("好"))
	w := f.runNow(f.enqueue(f.msg("在吗")).Wake)
	if w.State != StateSucceeded || f.brain.calls() != 2 {
		t.Fatalf("%+v calls=%d", w, f.brain.calls())
	}
	// 第一次失败的尝试已交付：会话 lost，第二次新建
	if f.brain.specs[1].ResumeID != "" {
		t.Fatal("should not resume a lost session")
	}
	ss, _ := store.List[store.Session](f.ctx, f.db, "opened_at", 0, "")
	if len(ss) != 2 || ss[0].State != "lost" || ss[1].State != "active" || ss[1].ClaudeSessionID != "cs-1" {
		t.Fatalf("sessions %+v", ss)
	}
}

func TestAbandonAdvancesPosition(t *testing.T) {
	f := setup(t, fail(brain.ErrInvalidOutput))
	seq := f.msg("在吗")
	w := f.runNow(f.enqueue(seq).Wake)
	cs, _, _ := store.Get[store.ChatState](f.ctx, f.db, "chat = ?", string(f.chat))
	if w.State != StateAbandoned || w.AttemptsCounted != 1 || cs.ProcessedSeq != seq {
		t.Fatalf("%+v %+v", w, cs)
	}
}

func TestTwoCountedFailuresAbandon(t *testing.T) {
	f := setup(t, fail(brain.ErrTimeout), fail(brain.ErrTimeout))
	w := f.runNow(f.enqueue(f.msg("在吗")).Wake)
	if w.State != StateAbandoned || w.AttemptsCounted != 2 {
		t.Fatalf("%+v", w)
	}
}

// 基础设施类错误不计次数；大脑状态变化后闸门挡住（03 §8）
func TestAuthDefers(t *testing.T) {
	f := setup(t, fail(brain.ErrAuth))
	w := f.runNow(f.enqueue(f.msg("在吗")).Wake)
	bs, _ := f.o.brain.Get(f.ctx)
	if w.State != StateDeferred || w.AttemptsCounted != 0 || bs.State != BrainAuthFailed || w.RangeToSeq != 0 {
		t.Fatalf("%+v %+v", w, bs)
	}
	// 闸门：大脑不是 healthy，不再启动 CLI
	f.runNow(w.ID)
	if f.brain.calls() != 1 {
		t.Fatalf("calls %d", f.brain.calls())
	}
	// 较轻的故障不能覆盖较重的（05 §6.3）
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error { return f.o.brain.Report(f.ctx, tx, BrainProxyDown, "x", time.Time{}) })
	bs, _ = f.o.brain.Get(f.ctx)
	if bs.State != BrainAuthFailed {
		t.Fatal(bs.State)
	}
}

func TestSessionLostRetriesNewSession(t *testing.T) {
	f := setup(t, ok("第一次"), fail(brain.ErrSessionLost), ok("新会话"))
	f.runNow(f.enqueue(f.msg("1")).Wake)
	w := f.runNow(f.enqueue(f.msg("2")).Wake)
	if w.State != StateSucceeded || f.brain.specs[1].ResumeID != "cs-1" || f.brain.specs[2].ResumeID != "" {
		t.Fatalf("%+v %+v", w, f.brain.specs)
	}
}

// 运行中的唤醒延期时，会话已有待执行的唤醒：并入它（03 §3.2）
func TestDeferMergesIntoPending(t *testing.T) {
	f := setup(t, fail(brain.ErrProxyUnavailable))
	f.brain.block = make(chan struct{})
	r1 := f.enqueue(f.msg("1"))
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id = ?", r1.Wake)
		return err
	})
	f.o.schedule(f.ctx)
	time.Sleep(100 * time.Millisecond)
	r2 := f.enqueue(f.msg("2")) // 运行期间到达：新建待执行的唤醒
	if r2.Outcome != Created || r2.Wake == r1.Wake {
		t.Fatalf("%+v", r2)
	}
	close(f.brain.block)
	f.o.wg.Wait()
	w1, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", r1.Wake)
	w2, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", r2.Wake)
	if w1.State != StateMerged || w1.MergedInto != w2.ID || len(w2.Triggers) != 2 {
		t.Fatalf("%+v\n%+v", w1, w2)
	}
}

// 启动恢复（03 §9.2）：已交付的尝试按 crash 计入，会话 lost；运行中的唤醒改回 queued
func TestRecover(t *testing.T) {
	f := setup(t)
	r := f.enqueue(f.msg("1"))
	now := time.Now()
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"state": StateRunning, "range_from_seq": 0, "range_to_seq": 1}, "wak_id = ?", r.Wake); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.Session{ID: "ses_x", Chat: f.chat, Model: "m", SystemHash: "h", SystemParts: []byte(`{}`), State: "active", OpenedAt: now, ModelUsage: []byte(`{}`)}); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.Batch{ID: "bat_x", AttID: "att_x", State: "open", CreatedAt: now}); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.Attempt{ID: "att_x", WakID: r.Wake, Seq: 1, SesID: "ses_x", BatID: "bat_x", State: "running", Delivery: "intended", StartedAt: now})
	})
	if err := f.o.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	w, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", r.Wake)
	s, _, _ := store.Get[store.Session](f.ctx, f.db, "ses_id = ?", "ses_x")
	a, _, _ := store.Get[store.Attempt](f.ctx, f.db, "att_id = ?", "att_x")
	b, _, _ := store.Get[store.Batch](f.ctx, f.db, "bat_id = ?", "bat_x")
	if w.State != StateQueued || w.AttemptsCounted != 1 || s.State != "lost" || a.State != "failed" || a.ErrorClass != "crash" || b.State != "discarded" {
		t.Fatalf("w=%+v s=%s a=%+v b=%s", w, s.State, a, b.State)
	}
}

// 暂停时闸门不放行（03 §4.2）
func TestPauseGate(t *testing.T) {
	f := setup(t)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.Pause{ID: 1, Until: time.Now().Add(time.Hour), At: time.Now()})
	})
	w := f.runNow(f.enqueue(f.msg("1")).Wake)
	if w.State != StateDeferred || w.DeferReason != "WAKE_PAUSED" || f.brain.calls() != 0 {
		t.Fatalf("%+v", w)
	}
}
