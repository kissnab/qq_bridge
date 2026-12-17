package wake

import (
	"context"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// stubDigester 记下被调用时主尝试的预留是否已经存在。
type stubDigester struct {
	f        *fx
	calls    int
	reserved bool
	err      error
}

func (d *stubDigester) Digest(ctx context.Context, in ctxbuild.DigestInput) (ctxbuild.DigestOutput, error) {
	d.calls++
	n, _ := store.Count[store.Reservation](ctx, d.f.db, "att_id = ? AND state = ?", in.ForAttempt, "open")
	d.reserved = n == 1
	if d.err != nil {
		return ctxbuild.DigestOutput{}, d.err
	}
	return ctxbuild.DigestOutput{Text: "前面大家在聊周末去哪里爬山，有人提议香山，还没有定下来。", RunID: "dig_test"}, nil
}

func (f *fx) backlogWake(d *stubDigester) string {
	f.o.d.Builder.SetDigester(d)
	var last int64
	for i := 0; i < 120; i++ {
		last = f.msg("积压的消息，内容比较长，用来把新消息的预算占满。" + strings.Repeat("补充", 30))
	}
	return f.enqueue(last).Wake
}

// 04 §4.7.2：主运行先预留，再生成概要；概要进入主运行的提示词
func TestDigestAfterMainReservation(t *testing.T) {
	f := setup(t, ok("嗯"))
	d := &stubDigester{f: f}
	w := f.runNow(f.backlogWake(d))
	if w.State != StateSucceeded || d.calls != 1 || !d.reserved {
		t.Fatalf("state %s calls %d reserved %v", w.State, d.calls, d.reserved)
	}
	if p := string(f.brain.specs[0].Prompt); !strings.Contains(p, "<digest ") || !strings.Contains(p, "还没有定下来") {
		t.Fatalf("no digest in prompt:\n%s", p[:min(len(p), 600)])
	}
	if n, _ := store.Count[store.Reservation](f.ctx, f.db, "state = ?", "open"); n != 0 {
		t.Fatal("open reservation")
	}
}

// AC-04-54、56：概要失败（额度不足、超时）只是没有概要，主运行照常
func TestDigestLocalFailureKeepsReply(t *testing.T) {
	f := setup(t, ok("嗯"))
	d := &stubDigester{f: f, err: &ctxbuild.DigestError{Reason: "CTX_DIGEST_BUDGET"}}
	w := f.runNow(f.backlogWake(d))
	if w.State != StateSucceeded || f.brain.calls() != 1 || strings.Contains(string(f.brain.specs[0].Prompt), "<digest") {
		t.Fatalf("%s calls %d", w.State, f.brain.calls())
	}
}

// AC-04-68：概要遇到共享故障（认证失败）：大脑状态变化，主运行不启动，尝试延期、不计次数，预留释放，会话不丢
func TestDigestSharedFaultStopsMainRun(t *testing.T) {
	f := setup(t, ok("不该运行"))
	d := &stubDigester{f: f, err: &ctxbuild.DigestError{Reason: "CTX_DIGEST_FAILED", Shared: brain.ErrAuth, Invoked: true}}
	w := f.runNow(f.backlogWake(d))
	bs, _ := f.o.brain.Get(f.ctx)
	if bs.State != BrainAuthFailed || f.brain.calls() != 0 || w.State != StateDeferred || w.AttemptsCounted != 0 {
		t.Fatalf("brain %s calls %d wake %+v", bs.State, f.brain.calls(), w)
	}
	if n, _ := store.Count[store.Reservation](f.ctx, f.db, "state = ?", "open"); n != 0 {
		t.Fatal("main reservation not released")
	}
	if n, _ := store.Count[store.Session](f.ctx, f.db, "state = ?", "lost"); n != 0 {
		t.Fatal("session lost")
	}
}

// 概要调用过模型之后，主运行之前再过一次闸门：期间暂停了就延期
func TestDigestRegate(t *testing.T) {
	f := setup(t, ok("不该运行"))
	d := &stubDigester{f: f, err: &ctxbuild.DigestError{Reason: "CTX_DIGEST_TIMEOUT", Invoked: true}}
	id := f.backlogWake(d)
	f.o.d.Builder.SetDigester(pauseThen{d, f})
	w := f.runNow(id)
	if f.brain.calls() != 0 || w.State != StateDeferred || w.AttemptsCounted != 0 {
		t.Fatalf("calls %d wake %+v", f.brain.calls(), w)
	}
	_ = usage.ScopeDigest
}

type pauseThen struct {
	d *stubDigester
	f *fx
}

func (p pauseThen) Digest(ctx context.Context, in ctxbuild.DigestInput) (ctxbuild.DigestOutput, error) {
	_ = p.f.o.Pause(ctx, Forever, "t")
	return p.d.Digest(ctx, in)
}

func TestContentBlockedDoesNotRetry(t *testing.T) {
	out, _, _, _ := (&Orchestrator{}).classOutcome(brain.ErrContentBlocked)
	if out != outAbandon {
		t.Fatalf("content blocked outcome=%v", out)
	}
}
