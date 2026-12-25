package ctxbuild

import (
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/store"
)

func TestPatrolBuildDeliveryAndReferences(t *testing.T) {
	f := setup(t)
	quote := f.msg(other, "原始话题", nil)
	a := f.msg(other, "先聊", func(m *store.Message) { m.ReplyToSeq = quote })
	b := f.msg(other, "再聊", nil)
	const track = "transient_chat_check"
	f.patrolManifest("base", "main", "succeeded", 1, 1)
	f.patrolManifest("z", track, "succeeded", 1, 2, patrolItem(a))
	f.patrolManifest("a", track, "succeeded", 1, 3, patrolItem(b))
	var end int64
	for _, state := range []string{"sent", "pending", "unknown", "failed"} {
		end = f.msg(self, "答复"+state, func(m *store.Message) {
			m.OutID, m.PlatformID = state, "pid"+state
		})
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			return tx.InsertOutbox(f.ctx, store.Outbox{ID: state, Source: "reply", Chat: f.g, SesID: "a", AttID: "att_a",
				Ordinal: int(end), PlatformMessageID: "pid" + state, State: store.OutState(state), SentAt: f.now})
		}); err != nil {
			t.Fatal(err)
		}
	}
	late := f.msg(self, "晚到回声", func(m *store.Message) { m.OutID, m.PlatformID = "late", "latepid" })
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		return tx.InsertOutbox(f.ctx, store.Outbox{ID: "late", Source: "reply", Chat: f.g, SesID: "a", AttID: "att_a",
			Ordinal: int(late), PlatformMessageID: "latepid", State: store.OutSent, SentAt: f.now})
	}); err != nil {
		t.Fatal(err)
	}
	last := f.msg(other, "为什么", nil)
	p, res := f.build(BuildSpec{Ses: "hot", Att: "resume", FromSeq: end, ToSeq: last})
	_, rest, found := strings.Cut(p, "<patrol_context>")
	block, _, closed := strings.Cut(rest, "</patrol_context>")
	if !found || !closed || !strings.Contains(block, "先聊") || strings.Index(block, "再聊") <= strings.Index(block, "先聊") ||
		!strings.Contains(block, "巡群已发送") || !strings.Contains(block, "答复sent") || strings.Count(block, "答复") != 1 ||
		strings.Contains(block, "晚到回声") || strings.Count(p, "晚到回声") != 1 || !strings.Contains(p, "<quoted>") || !strings.Contains(p, "原始话题") {
		t.Fatal(p)
	}
	resolver := f.b.NewResolver(f.ctx, "resume", "hot", f.g, res.ManifestID)
	if seq, ok, _ := resolver.Resolve("m" + itoa(a)); !ok || seq != a {
		t.Fatal(seq, ok)
	}
	if _, ok, _ := resolver.Resolve("m" + itoa(end)); ok {
		t.Fatal("未送达消息不可引用")
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := f.b.MarkSubmitted(f.ctx, tx, res.ManifestID, f.now); err != nil {
			return err
		}
		return f.b.Settle(f.ctx, tx, res.ManifestID, true)
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Count[store.SessionExposure](f.ctx, f.db, "ses_id='hot' AND source_type='message' AND source_ref=?", itoa(b)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Injection](f.ctx, f.db, "ses_id='hot' AND kind='backfill'"); err != nil || n != 3 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.ManifestItem](f.ctx, f.db, "manifest_id=? AND idx=-1 AND item_ref='4' AND section='main'", res.ManifestID); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	f.patrolManifest("repeat", track, "succeeded", 1, 5, patrolItem(a))
	next, r := f.build(BuildSpec{Ses: "hot", FromSeq: last, ToSeq: last})
	if _, ok, _ := f.b.NewResolver(f.ctx, "next", "hot", f.g, r.ManifestID).Resolve("m" + itoa(a)); !ok || strings.Contains(next, "<patrol_context>") {
		t.Fatal(next)
	}
}

func TestPatrolBuildPrivacyBudgetAndReplay(t *testing.T) {
	f := setup(t)
	f.b.cfg.PatrolBackfill = 65
	a := f.msg(other, "已撤回", func(m *store.Message) { m.RecalledAt = f.now })
	b := f.msg(other, "已更改", func(m *store.Message) { m.ContentVer = 2 })
	c := f.msg(other, strings.Repeat("长", 200), nil)
	f.patrolManifest("base", "main", "succeeded", 1, 1)
	f.patrolManifest("p", "transient_chat_check", "succeeded", 1, 2, patrolItem(a), patrolItem(b), patrolItem(c))
	spec := BuildSpec{Ses: "hot", FromSeq: c, ToSeq: c}
	p, res := f.build(spec)
	it, ok, err := store.Get[store.ManifestItem](f.ctx, f.db, "manifest_id=? AND section='patrol_backfill'", res.ManifestID)
	if err != nil || !ok || it.Key != itoa(c) || it.Outcome != "partial" || it.RenderedExcerpt == "" ||
		!strings.Contains(p, it.RenderedExcerpt) || it.Tokens > 65 {
		t.Fatal(p, it, err)
	}
	f.b.cfg.PatrolBackfill = 600
	p, _ = f.build(spec)
	if strings.Contains(p, "已撤回") || strings.Contains(p, "已更改") || !strings.Contains(p, "长") {
		t.Fatal(p)
	}
	spec.Cutoff = c
	if p, _ := f.build(spec); strings.Contains(p, "<patrol_context>") {
		t.Fatal(p)
	}
	spec.Cutoff, spec.NewSession = 0, true
	if p, _ := f.build(spec); strings.Contains(p, "<patrol_context>") {
		t.Fatal(p)
	}
}

func TestPatrolRecallWhilePreparing(t *testing.T) {
	f := setup(t)
	seq := f.msg(other, "等待交付", nil)
	f.patrolManifest("base", "main", "succeeded", 1, 1)
	f.patrolManifest("check", "transient_chat_check", "succeeded", 1, 2, patrolItem(seq))
	_, built := f.build(BuildSpec{Ses: "hot", FromSeq: seq, ToSeq: seq})
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](f.ctx, tx, map[string]any{"recalled_at": store.Ms(f.now)}, "msg_seq=?", seq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		return f.b.MarkSubmitted(f.ctx, tx, built.ManifestID, f.now)
	}); err == nil {
		t.Fatal("交付前撤回后应重新组装上下文")
	}
	if _, ok, _ := f.b.NewResolver(f.ctx, "att", "hot", f.g, built.ManifestID).Resolve("m" + itoa(seq)); ok {
		t.Fatal("不应再允许引用已撤回的补读消息")
	}
}
