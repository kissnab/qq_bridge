package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestInternalFinalExposure(t *testing.T) {
	ctx := context.Background()
	history := def("history_search", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{
			{Text: strings.Repeat("a", 99), Sources: []string{"msg:1"}},
			{Text: "hidden", Sources: []string{"msg:2"}},
		}}, nil
	})
	plans := def("plan_list", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{{Text: "note", Sources: []string{"plan:p@v"}}}}, nil
	})
	history.Kinds = []string{"reflection_main"}
	plans.Kinds = history.Kinds
	g, db, url := setup(t, history, plans)
	err := db.Write(ctx, func(tx *store.Tx) error {
		l := visibility.ExposureLog{Ctx: ctx, Tx: tx, Att: "a", At: time.Now()}
		if err := l.BeginAttempt(); err != nil {
			return err
		}
		for _, id := range []string{"1", "2"} {
			if _, _, err := tx.InsertMessage(ctx, store.Message{Chat: core.GroupChat(123), PlatformID: id, Text: id}); err != nil {
				return err
			}
		}
		if err := store.Insert(ctx, tx, &store.PlanVersion{PlanID: "p", VerID: "v", ExposureComplete: false}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.PlanContactItem{PlanID: "p", VerID: "v", SourceType: "image", SourceRef: "2", SourceVer: "1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := g.Open(OpenSpec{Kind: "reflection_main", Att: "a", Ses: "temporary", Allowed: []string{history.Name, plans.Name}})
	defer g.Close("a")
	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for range 2 {
		if body, failed := call(t, cs, history.Name); failed || strings.Contains(body, "hidden") {
			t.Fatal(body)
		}
	}
	rows, err := store.List[store.SessionExposure](ctx, db, "", 0, "ses_id='att:a'")
	if err != nil || len(rows) != 1 || rows[0].SourceRef != "1" {
		t.Fatal(rows, err)
	}
	if _, failed := call(t, cs, plans.Name); failed {
		t.Fatal("plan_list")
	}
	a, ok, err := store.Get[store.AttemptExposure](ctx, db, "att_id='a'")
	if err != nil || !ok || a.ExposureComplete {
		t.Fatal(a, err)
	}
	if n, err := store.Count[store.SessionExposure](ctx, db, "ses_id='att:a' AND source_type='image' AND source_ref='2'"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
