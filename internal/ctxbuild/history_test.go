package ctxbuild

import (
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// AC-04-17、AC-04-51、AC-04-49：只查当前会话的聊天消息；命令、system_suspect、别的会话都查不到
func TestHistoryScope(t *testing.T) {
	f := setup(t)
	hit := f.msg(other, "周末去爬山吗", nil)
	f.msg(maint, "/status 爬山", func(m *store.Message) { m.Kind = core.KindCommand })
	f.msg(self, "爬山的系统消息", func(m *store.Message) { m.Kind = core.KindSystemSuspect })
	f.msg(other, "别的群也说爬山", func(m *store.Message) { m.Chat = core.GroupChat(30002) })
	res, err := f.b.History(f.ctx, HistorySpec{Att: "att_1", TcID: "tc_1", Chat: f.g, Query: "爬山"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Msgs) != 1 || res.Msgs[0].Seq != hit || !strings.Contains(res.Msgs[0].Text, "周末去爬山吗") {
		t.Fatalf("%+v", res)
	}
	if n, _ := store.Count[store.AttemptRef](f.ctx, f.db, "att_id = ? AND msg_seq = ? AND tc_id = ?", "att_1", hit, "tc_1"); n != 0 {
		t.Fatal("未交付时不能登记 attempt_refs")
	}
}

// around、before；AC-04-36：命中很多长消息时不超过上限，消息边界完整，标明还有更多
func TestHistoryAroundBeforeAndCap(t *testing.T) {
	f := setup(t)
	var seqs []int64
	for i := 0; i < 30; i++ {
		i := i
		seqs = append(seqs, f.msg(other, strings.Repeat("长消息", 200), func(m *store.Message) { m.PlatformTime = f.now.Add(time.Duration(i-30) * time.Hour) }))
	}
	res, _ := f.b.History(f.ctx, HistorySpec{Chat: f.g, Around: seqs[10], Limit: 3})
	if len(res.Msgs) != 3 || res.Msgs[0].Seq != seqs[9] || res.Msgs[2].Seq != seqs[11] {
		t.Fatalf("around %+v", res.Msgs)
	}
	res, _ = f.b.History(f.ctx, HistorySpec{Chat: f.g, Before: f.now.Add(-25 * time.Hour), Limit: 2})
	if len(res.Msgs) != 2 || res.Msgs[1].Seq != seqs[4] || !res.More {
		t.Fatalf("before %+v", res.Msgs)
	}
	res, _ = f.b.History(f.ctx, HistorySpec{Chat: f.g, Query: "长消息"})
	total := 0
	for _, m := range res.Msgs {
		total += Tokens(m.Text)
		if !strings.HasSuffix(m.Text, "</msg>") || !m.Partial {
			t.Fatalf("boundary %q", m.Text[len(m.Text)-20:])
		}
	}
	if total > 2000 || !res.More || res.Msgs[len(res.Msgs)-1].Seq != seqs[29] {
		t.Fatalf("cap total=%d more=%v n=%d", total, res.More, len(res.Msgs))
	}
}

func TestHistoryCutoffBeforeLimitAndSingleAround(t *testing.T) {
	f := setup(t)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Chat](f.ctx, tx, map[string]any{"status": store.ChatActive}, "chat = ?", string(f.g))
		return err
	})
	hit := f.msg(other, "needle", func(m *store.Message) { m.ReceivedAt = f.now.Add(-time.Minute) })
	late := f.msg(other, "needle", func(m *store.Message) { m.ReceivedAt = f.now })
	for i := 0; i < 205; i++ {
		f.msg(other, "needle", func(m *store.Message) { m.ReceivedAt = f.now.Add(time.Minute) })
	}
	spec := HistorySpec{Reflection: true, Chat: f.g, Query: "needle", Cutoff: late, CutoffAt: store.Ms(f.now)}
	res, err := f.b.History(f.ctx, spec)
	if err != nil || len(res.Msgs) != 1 || res.Msgs[0].Seq != hit {
		t.Fatal(res, err)
	}
	spec.Query, spec.Ref = "", late
	if _, err = f.b.History(f.ctx, spec); err != ErrAfterCutoff {
		t.Fatal(err)
	}
	res, err = f.b.History(f.ctx, HistorySpec{Chat: f.g, Around: hit, Limit: 1})
	if err != nil || len(res.Msgs) != 1 || res.Msgs[0].Seq != hit {
		t.Fatal(res, err)
	}
}

func TestInternalClippingEarlierAndHistory(t *testing.T) {
	f := setup(t)
	body := strings.Repeat("长", 300) + "SECRET"
	first := f.msg(self, body, func(m *store.Message) {
		m.Segments = []core.Segment{{Type: "long", Data: map[string]any{"text": body}}}
	})
	second := f.msg(other, "SECRET", func(m *store.Message) {
		m.Segments = []core.Segment{{Type: "forward"}}
		m.ForwardState, m.ForwardCount = "done", 20
	})
	last := f.msg(other, "现在", nil)
	prompt, built := f.build(BuildSpec{NewSession: true, FromSeq: second, ToSeq: last})
	h, err := f.b.History(f.ctx, HistorySpec{Chat: f.g})
	if err != nil || len(h.Msgs) != 3 || h.Msgs[0].Seq != first || !h.Msgs[0].Partial || !h.Msgs[1].Partial {
		t.Fatal(h, err)
	}
	rows, err := store.List[store.ManifestItem](f.ctx, f.db, "idx", 0, "manifest_id=? AND section='earlier'", built.ManifestID)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if row.Outcome != "partial" || row.RenderedExcerpt == "" || !strings.Contains(prompt, row.RenderedExcerpt) || strings.Contains(row.RenderedExcerpt, "SECRET") {
			t.Fatal(row)
		}
	}
}
