package visibility

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestMediaPlanVisibility(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "plan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	chat := core.GroupChat(10)
	if err := db.Write(ctx, func(tx *store.Tx) error {
		now := time.Now()
		seq, _, err := tx.InsertMessage(ctx, store.Message{Chat: chat, PlatformID: "a", Kind: core.KindChat,
			Origin: "realtime", Sender: core.QQPerson(11), ReceivedAt: now, PlatformTime: now})
		if err != nil {
			return err
		}
		item := store.PlanContactItem{PlanID: "p", VerID: "v", SourceType: "media", SourceChat: chat,
			SourceRef: strconv.FormatInt(seq, 10), SourceVer: "1"}
		if err := store.Insert(ctx, tx, &item); err != nil {
			return err
		}
		if !PlanVisible(ctx, tx, "p", "v", true, chat) || PlanVisible(ctx, tx, "p", "v", true, core.GroupChat(20)) ||
			PlanVisible(ctx, tx, "p", "v", false, chat) {
			t.Error("unexpected plan visibility")
		}
		if _, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(now)}, "msg_seq=?", seq); err != nil {
			return err
		}
		if PlanVisible(ctx, tx, "p", "v", true, chat) {
			t.Error("recalled media remained visible")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
