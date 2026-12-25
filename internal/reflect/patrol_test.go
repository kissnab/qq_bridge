package reflect

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestPatrolSummaryRequiresConfirmedSpeech(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	chat := core.GroupChat(30001)
	for _, id := range []string{"silent", "failed", "speaking"} {
		put(t, s, store.Session{ID: id, Chat: chat, State: "closed", CloseReason: "transient_chat_check",
			SystemParts: []byte("{}"), ModelUsage: []byte("{}")})
		put(t, s, store.Manifest{ID: id, SesID: id, AttID: id, Chat: chat, Delivery: "succeeded"})
		seq := message(t, s, chat, "群友"+id, f.now)
		put(t, s, store.ManifestItem{ManifestID: id, Kind: "msg", Key: fmt.Sprint(seq), Outcome: "included", DeliveryVerified: true})
	}
	s.Config.Reflect.MinEpisodeMsgs = 1
	for i, id := range []string{"failed", "first", "second"} {
		o := store.Outbox{ID: id, Source: "reply", SesID: "speaking", Chat: chat, State: store.OutPending, Ordinal: i}
		if id == "failed" {
			o.SesID, o.State = "failed", store.OutFailed
		}
		check(t, s.DB.Write(ctx, func(tx *store.Tx) error { return tx.InsertOutbox(ctx, o) }))
	}
	check(t, s.catchUp(ctx, &store.ReflectionRun{CutoffAt: f.now}))
	if n, err := store.Count[store.Job](ctx, s.DB, "dedupe_key LIKE 'summarize:%'"); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	for _, id := range []string{"silent", "failed"} {
		check(t, s.Summarize(ctx, id))
		get[store.Decision](t, s, "subject_id=? AND reason_code='EPISODE_TOO_SHORT'", id)
	}
	if err := s.Summarize(ctx, "speaking"); !errors.Is(err, scheduler.ErrPending) || f.input != "" {
		t.Fatal(err, f.input)
	}
	var replies []int64
	for i, id := range []string{"first", "second"} {
		check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
			if _, err := tx.UpdateOutbox(ctx, id, store.OutboxUpdate{To: store.OutSent, PlatformMessageID: id, SentAt: f.now}); err != nil {
				return err
			}
			seq, _, err := tx.InsertMessage(ctx, store.Message{Chat: chat, PlatformID: id, OutID: id, FromSelf: true,
				Sender: core.QQPerson(10001), Kind: core.KindChat, Text: "己方"+id, ReceivedAt: f.now, PlatformTime: f.now})
			if err != nil {
				return err
			}
			replies = append(replies, seq)
			if i == 0 {
				// 同一条也在上下文出现过，完整的确认回复只应出现一次。
				if err := store.Insert(ctx, tx, &store.ManifestItem{ManifestID: "speaking", Idx: 1, Kind: "msg",
					Key: fmt.Sprint(seq), Outcome: "partial", DeliveryVerified: true, RenderedExcerpt: "片段"}); err != nil {
					return err
				}
			}
			o, err := tx.GetOutbox(ctx, id)
			if err != nil {
				return err
			}
			return s.ScheduleTransientSummaryTx(ctx, tx, o)
		}))
		if n, err := store.Count[store.Job](ctx, s.DB, "dedupe_key='summarize:speaking'"); n != 1 || err != nil {
			t.Fatal(n, err)
		}
		if i == 0 {
			if err := s.Summarize(ctx, "speaking"); !errors.Is(err, scheduler.ErrPending) {
				t.Fatal(err)
			}
		}
	}
	check(t, s.Summarize(ctx, "speaking"))
	if strings.Count(f.input, "己方first") != 1 || !strings.Contains(f.input, "己方second") ||
		!strings.Contains(f.input, "群友speaking") || strings.Contains(f.input, "片段") {
		t.Fatal(f.input)
	}
	links, err := store.List[store.SourceLink](ctx, s.DB, "position", 0, "owner_type='episode_ver'")
	check(t, err)
	if len(links) != 3 || links[1].Position != replies[0] || links[2].Position != replies[1] {
		t.Fatal(links)
	}
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(f.now)}, "msg_seq=?", replies[1])
		return err
	}))
	rows, err := store.EpisodeSources(ctx, s.DB, "speaking")
	check(t, err)
	if len(rows) != 2 || rows[1].Seq != replies[0] {
		t.Fatal(rows)
	}
}
