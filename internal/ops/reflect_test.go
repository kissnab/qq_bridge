package ops

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

type reflectAdminStub struct { runs int; retryDay string; rollback string }

func (s *reflectAdminStub) ScheduleNow(context.Context) (string, error) {
	s.runs++
	return "scheduled", nil
}

func (s *reflectAdminStub) RetryDay(_ context.Context, day string) (string, error) {
	s.retryDay = day
	return "retried", nil
}

func (s *reflectAdminStub) Rollback(_ context.Context, id string) error {
	s.rollback = id
	return nil
}

func TestReflectCommands(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	o := New(db, nil, nil, nil, nil, core.Identity{}, config.Defaults(), nil, nil)
	a := &reflectAdminStub{}
	o.RegisterReflect(a)
	confirm := func(entry Entry, args ...string) {
		out := o.Exec(ctx, entry, args, "test")
		_, suffix, found := strings.Cut(out, "/confirm ")
		if !found {
			t.Fatal(out)
		}
		o.Exec(ctx, entry, []string{"confirm", strings.Fields(suffix)[0]}, "test")
	}
	confirm(EntryQQ, "reflect", "now")
	o.Exec(ctx, EntryLocal, []string{"reflect", "now"}, "test")
	confirm(EntryLocal, "mind", "rollback", "v1")
	if a.runs != 2 || a.rollback != "v1" {
		t.Fatal(a)
	}
	if out := o.Exec(ctx, EntryQQ, []string{"mind", "diff", "v1"}, "test"); !strings.Contains(out, "仅限本机") {
		t.Fatal(out)
	}
}
