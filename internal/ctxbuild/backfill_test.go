package ctxbuild

import (
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/store"
)

func TestBackfillQuotableInResumedSession(t *testing.T) {
	f := setup(t)
	seq := f.msg(other, "旧消息", nil)
	cut := seq
	for i := 0; i < 15; i++ {
		cut = f.msg(other, "较近的消息", nil)
	}
	_, built := f.build(BuildSpec{Att: "att_first", Ses: "ses_1", NewSession: true, FromSeq: cut, ToSeq: cut})
	if strings.Contains(string(built.Prompt), "旧消息") {
		t.Fatal("测试前提：旧消息不在 earlier 范围内")
	}
	if _, err := f.b.History(f.ctx, HistorySpec{Att: "att_first", Manifest: built.ManifestID, TcID: "tc_one", Chat: f.g, Around: seq}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error { return f.b.Settle(f.ctx, tx, built.ManifestID, true) }); err != nil {
		t.Fatal(err)
	}
	last := f.msg(other, "新消息", nil)
	_, next := f.build(BuildSpec{Att: "att_next", Ses: "ses_1", FromSeq: cut, ToSeq: last})
	ref := "m" + itoa(seq)
	_, can, reason := f.b.NewResolver(f.ctx, "att_next", "ses_1", f.g, next.ManifestID).Resolve(ref)
	if !can {
		t.Fatalf("同一 Claude 会话上轮 history_search 读过 %s，下轮引用被拒：%s", ref, reason)
	}
	if strings.Contains(string(next.Prompt), "旧消息") {
		t.Fatal("测试前提：旧消息不应本轮自动注入")
	}
}
