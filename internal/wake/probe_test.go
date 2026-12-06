package wake

import (
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func (f *fx) limited(retryAt time.Time) {
	f.t.Helper()
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := f.o.brain.Report(f.ctx, tx, BrainLimited, "rate_limited", retryAt); err != nil {
			return err
		}
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"retry_at": store.Ms(retryAt)}, "provider = ?", "claude")
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) groupWake() string {
	f.t.Helper()
	g := core.GroupChat(30001)
	var seq int64
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, g, core.ChatGroup, "", time.Now()); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(f.ctx, g, store.ChatActive, "t", time.Now()); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{Chat: g, PlatformID: core.NewID("p"), Sender: core.QQPerson(20001), Origin: "realtime",
			Kind: core.KindChat, Text: "x", AtMe: true, PlatformTime: time.Now(), ReceivedAt: time.Now()})
		return err
	})
	r, err := f.o.Enqueue(f.ctx, Request{Kind: KindMention.Name, Chat: g, Trigger: store.Trigger{Reason: "ROUTE_AT_ME", MsgSeq: seq, Sender: core.QQPerson(20001)}})
	if err != nil {
		f.t.Fatal(err)
	}
	return r.Wake
}

func (f *fx) wake(id string) store.Wake {
	w, _, _ := store.Get[store.Wake](f.ctx, f.db, "wak_id = ?", id)
	return w
}

// 两个会话同时想探测：只有一个取得租约；探测成功后恢复 healthy（03 §4.3、AC-05-11）
func TestProbeLeaseSingle(t *testing.T) {
	f := setup(t)
	f.limited(time.Now().Add(-time.Second))
	a := f.enqueue(f.msg("在吗")).Wake
	b := f.groupWake()
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id IN ?", []string{a, b})
		return err
	})
	f.brain.block = make(chan struct{})
	f.o.schedule(f.ctx)
	bs, _ := f.o.brain.Get(f.ctx)
	wa, wb := f.wake(a), f.wake(b)
	running, deferred := wa, wb
	if wb.State == StateRunning {
		running, deferred = wb, wa
	}
	if bs.ProbeAtt == "" || running.State != StateRunning || !running.Probe || deferred.State != StateDeferred || deferred.DeferReason != "WAKE_BRAIN_DOWN" {
		t.Fatalf("lease %q a=%s/%s b=%s/%s", bs.ProbeAtt, wa.State, wa.DeferReason, wb.State, wb.DeferReason)
	}
	close(f.brain.block)
	f.o.wg.Wait()
	bs, _ = f.o.brain.Get(f.ctx)
	if bs.State != BrainHealthy || bs.ProbeAtt != "" || !bs.RetryAt.IsZero() || bs.Backoff != 0 {
		t.Fatalf("after probe %+v", bs)
	}
	if f.wake(running.ID).State != StateSucceeded {
		t.Fatal(f.wake(running.ID).State)
	}
}

// 探测被拒绝：保持 limited，退避从 30 分钟加倍；没有结论：5 分钟后再探；retry_at 未到不探测
func TestProbeOutcomes(t *testing.T) {
	f := setup(t, fail(brain.ErrRateLimited), fail(brain.ErrRateLimited), fail(brain.ErrServer))
	f.limited(time.Now().Add(-time.Second))
	id := f.enqueue(f.msg("在吗")).Wake
	near := func(got time.Time, want time.Duration) bool {
		d := time.Until(got) - want
		return d > -time.Minute && d < time.Minute
	}
	check := func(step string, want time.Duration, backoff time.Duration) {
		t.Helper()
		bs, _ := f.o.brain.Get(f.ctx)
		if bs.State != BrainLimited || bs.ProbeAtt != "" || !near(bs.RetryAt, want) || time.Duration(bs.Backoff)*time.Millisecond != backoff {
			t.Fatalf("%s: %+v", step, bs)
		}
		if w := f.wake(id); w.State != StateDeferred {
			t.Fatalf("%s: wake %s", step, w.State)
		}
	}
	f.runNow(id)
	check("rejected 1", 30*time.Minute, 30*time.Minute)
	// retry_at 未到：不探测
	f.runNow(id)
	if f.brain.calls() != 1 {
		t.Fatalf("probed early: %d", f.brain.calls())
	}
	f.limited(time.Now().Add(-time.Second))
	f.runNow(id)
	check("rejected 2", time.Hour, time.Hour)
	f.limited(time.Now().Add(-time.Second))
	f.runNow(id) // server：没有结论，重试时重新取租约，retry_at 未到，延期
	check("inconclusive", 5*time.Minute, time.Hour)
	if f.brain.calls() != 3 || f.wake(id).AttemptsCounted != 1 {
		t.Fatalf("calls %d counted %d", f.brain.calls(), f.wake(id).AttemptsCounted)
	}
}

// 探测期间另一个槽位报告了更严重的故障：结束时只释放租约，不改回 healthy（03 §4.3 第 3 步）
func TestProbeNoRecoverAfterWorseFault(t *testing.T) {
	f := setup(t)
	f.limited(time.Now().Add(-time.Second))
	id := f.enqueue(f.msg("在吗")).Wake
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](f.ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id = ?", id)
		return err
	})
	f.brain.block = make(chan struct{})
	f.o.schedule(f.ctx)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error { return f.o.brain.Report(f.ctx, tx, BrainAuthFailed, "auth", time.Time{}) })
	close(f.brain.block)
	f.o.wg.Wait()
	bs, _ := f.o.brain.Get(f.ctx)
	if bs.State != BrainAuthFailed || bs.ProbeAtt != "" {
		t.Fatalf("%+v", bs)
	}
}

// AC-03-23：带私聊信息的会话空闲 15 分钟，没有新唤醒，session_sweep 将其关闭；没有私聊信息的不动
func TestSweepSessions(t *testing.T) {
	f := setup(t)
	now := time.Now()
	priv := store.Session{ID: "ses_a", Chat: f.chat, Model: "m", State: "active", OpenedAt: now.Add(-time.Hour), LastUsedAt: now.Add(-15 * time.Minute),
		FirstPrivateInjectionAt: now.Add(-20 * time.Minute), SystemParts: []byte(`{}`), ModelUsage: []byte(`{}`)}
	plain := store.Session{ID: "ses_b", Chat: core.GroupChat(30001), Model: "m", State: "active", OpenedAt: now.Add(-time.Hour), LastUsedAt: now.Add(-15 * time.Minute), SystemParts: []byte(`{}`), ModelUsage: []byte(`{}`)}
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := store.Insert(f.ctx, tx, &priv); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &plain)
	})
	if err := f.o.SweepSessions(f.ctx); err != nil {
		t.Fatal(err)
	}
	a, _, _ := store.Get[store.Session](f.ctx, f.db, "ses_id = ?", "ses_a")
	b, _, _ := store.Get[store.Session](f.ctx, f.db, "ses_id = ?", "ses_b")
	if a.State != "closed" || a.CloseReason != "privacy" || b.State != "active" {
		t.Fatalf("%s/%s %s", a.State, a.CloseReason, b.State)
	}
}
