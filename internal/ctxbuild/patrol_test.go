package ctxbuild

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func patrolItem(seq int64) store.ManifestItem {
	return store.ManifestItem{Kind: "msg", Key: itoa(seq), Ref: "m" + itoa(seq) + "@1", Outcome: "included", DeliveryVerified: true}
}

// 各轮故意使用相同的毫秒时间，不能依赖 ID 字典序或时间戳来猜测先后。
func (f *fx) patrolManifest(id, track, delivery string, epoch, turn int64, items ...store.ManifestItem) {
	f.t.Helper()
	ses, state := id, "closed"
	if track == "main" {
		ses, state = "hot", "active"
	}
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.InsertIgnore(f.ctx, tx, &store.Session{
			ID: ses, Chat: f.g, State: state, Provider: "claude", SystemParts: []byte("{}"), ModelUsage: []byte("{}"),
		}); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.Manifest{
			ID: id, SesID: ses, AttID: "att_" + id, Chat: f.g, Delivery: delivery,
			CreatedAt: f.now, SubmittedAt: f.now, SettledAt: f.now,
		}); err != nil {
			return err
		}
		if track != "" {
			if err := store.Insert(f.ctx, tx, &store.ManifestItem{
				ManifestID: id, Idx: -1, Section: track, Kind: "route", Key: itoa(epoch), Ref: itoa(turn), Outcome: "included",
			}); err != nil {
				return err
			}
		}
		for i, it := range items {
			it.ManifestID, it.Idx = id, i
			if err := store.Insert(f.ctx, tx, &it); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) patrolRead(s PatrolReadSpec) []PatrolLine {
	f.t.Helper()
	lines, err := f.b.PatrolReadPrototype(f.ctx, s)
	if err != nil {
		f.t.Fatal(err)
	}
	return lines
}

func TestPatrolBoundariesAndMissingEvidence(t *testing.T) {
	f := setup(t)
	old := f.msg(other, "旧轮", nil)
	a := f.msg(other, "巡群 A", nil)
	b := f.msg(other, "巡群 B", nil)
	x := f.msg(other, "不应出现", nil)
	s := PatrolReadSpec{Chat: f.g, Session: "hot", ChatEpoch: 2, Turn: 10, FromSeq: x, Start: f.now, Budget: 500}
	const track = "transient_chat_check"
	f.patrolManifest("first", "main", "succeeded", 2, 1)
	f.patrolManifest("old", track, "succeeded", 2, 2, patrolItem(old))
	f.patrolManifest("last", "main", "succeeded", 2, 3)
	f.patrolManifest("missing", "", "succeeded", 2, 4, patrolItem(x))
	f.patrolManifest("wrong", track, "succeeded", 1, 4, patrolItem(x))
	f.patrolManifest("failed", track, "failed", 2, 5, patrolItem(x))
	f.patrolManifest("submitted", track, "submitted", 2, 6, patrolItem(x))
	f.patrolManifest("future", track, "succeeded", 2, 10, patrolItem(x))
	f.patrolManifest("normal", "closed", "succeeded", 2, 7, patrolItem(x))
	if lines := f.patrolRead(s); len(lines) != 0 {
		t.Fatal(lines)
	}
	f.patrolManifest("z", track, "succeeded", 2, 7, patrolItem(a))
	f.patrolManifest("a", track, "succeeded", 2, 8, patrolItem(b), patrolItem(a))
	f.patrolManifest("failed-main", "main", "failed", 2, 9)
	lines := f.patrolRead(s)
	if len(lines) != 2 || lines[0].Seq != a || lines[1].Seq != b || lines[0].Manifest != "a" {
		t.Fatal(lines)
	}
	s.FromSeq = a
	if lines := f.patrolRead(s); len(lines) != 1 || lines[0].Seq != a {
		t.Fatal(lines)
	}
	s.Start = f.now.Add(-time.Millisecond)
	if lines := f.patrolRead(s); len(lines) != 0 {
		t.Fatal(lines)
	}
	s.Start, s.Session = f.now, "cold"
	if lines := f.patrolRead(s); len(lines) != 0 {
		t.Fatal(lines)
	}
}

func TestPatrolVisibilityExcerptVersionAndBudget(t *testing.T) {
	f := setup(t)
	seen := f.msg(other, "主聊已读", nil)
	recall := f.msg(other, "撤回", func(m *store.Message) { m.RecalledAt = f.now })
	foreign := f.msg(other, "他群", func(m *store.Message) { m.Chat = core.GroupChat(42) })
	stale := f.msg(other, "新版本", func(m *store.Message) { m.ContentVer = 2 })
	unverified := patrolItem(f.msg(other, "未交付", nil))
	unverified.DeliveryVerified = false
	stub := patrolItem(f.msg(other, "占位", nil))
	stub.Outcome = "stub"
	part := patrolItem(f.msg(other, "绝密全文", nil))
	part.Kind, part.Outcome, part.RenderedExcerpt = "backfill", "partial", "可见片段"
	last := f.msg(other, "<tag>"+strings.Repeat("长", 60), nil)
	f.patrolManifest("main", "main", "succeeded", 3, 1, patrolItem(seen))
	f.patrolManifest("p", "transient_chat_check", "succeeded", 3, 2,
		patrolItem(seen), patrolItem(recall), patrolItem(foreign), patrolItem(stale), unverified, stub, part, patrolItem(last))
	s := PatrolReadSpec{Chat: f.g, Session: "hot", ChatEpoch: 3, Turn: 3, FromSeq: last, Start: f.now, Budget: 500}
	lines := f.patrolRead(s)
	if len(lines) != 2 || !strings.Contains(lines[0].Text, "可见片段") || strings.Contains(lines[0].Text, "绝密") ||
		!strings.Contains(lines[1].Text, "&lt;tag&gt;") {
		t.Fatal(lines)
	}
	s.Budget = 25
	lines = f.patrolRead(s)
	if len(lines) != 1 || lines[0].Seq != last || Tokens(lines[0].Text) > s.Budget || !utf8.ValidString(lines[0].Text) {
		t.Fatal(lines)
	}
	s.Budget = 0
	if len(f.patrolRead(s)) != 0 {
		t.Fatal("zero budget")
	}
}

func TestPatrolConfirmedReplyOnly(t *testing.T) {
	f := setup(t)
	f.patrolManifest("main", "main", "succeeded", 1, 1)
	f.patrolManifest("p", "transient_chat_check", "succeeded", 1, 2)
	var end int64
	for _, id := range []string{"ok", "pending", "unknown", "late", "recalled", "other"} {
		end = f.msg(self, id, func(m *store.Message) {
			m.OutID, m.PlatformID = id, "pid_"+id
			if id == "recalled" {
				m.RecalledAt = f.now
			}
		})
		o := store.Outbox{ID: id, Source: "reply", Chat: f.g, SesID: "p", AttID: "att_p",
			PlatformMessageID: "pid_" + id, State: store.OutSent, SentAt: f.now}
		switch id {
		case "pending", "unknown":
			o.State = store.OutState(id)
		case "other":
			o.AttID = "unrelated"
		case "late":
			o.SentAt = f.now.Add(time.Second)
		}
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error { return tx.InsertOutbox(f.ctx, o) }); err != nil {
			t.Fatal(err)
		}
	}
	s := PatrolReadSpec{Chat: f.g, Session: "hot", ChatEpoch: 1, Turn: 3, FromSeq: end, Start: f.now, Budget: 500}
	lines := f.patrolRead(s)
	if len(lines) != 1 || !lines[0].Self || !strings.Contains(lines[0].Text, "ok") {
		t.Fatal(lines)
	}
	s.Start = f.now.Add(2 * time.Second)
	if lines := f.patrolRead(s); len(lines) != 2 || !strings.Contains(lines[1].Text, "late") {
		t.Fatal(lines)
	}
	if n, err := store.Count[store.Injection](f.ctx, f.db, ""); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestPatrolNeedsMainEpochAndUniqueOrder(t *testing.T) {
	f := setup(t)
	seq := f.msg(other, "可见", nil)
	s := PatrolReadSpec{Chat: f.g, Session: "hot", ChatEpoch: 4, Turn: 8, FromSeq: seq, Start: f.now, Budget: 100}
	f.patrolManifest("prev", "main", "succeeded", 3, 1)
	f.patrolManifest("check", "transient_chat_check", "succeeded", 4, 5, patrolItem(seq))
	if lines := f.patrolRead(s); len(lines) != 0 {
		t.Fatal("missing baseline in current epoch", lines)
	}
	f.patrolManifest("base", "main", "succeeded", 4, 2)
	f.patrolManifest("collision", "transient_chat_check", "succeeded", 4, 5, patrolItem(seq))
	if lines, err := f.b.PatrolReadPrototype(f.ctx, s); err == nil || len(lines) != 0 {
		t.Fatal("ambiguous order", lines, err)
	}
}
