package ops

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestFamiliaritySourcesAndQQPrivacy(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.PersonFamiliarityState{
			Person: "qq:1", Level: "L3", UpdatedDay: "2026-12-09", Reason: "隐藏正文",
		})
	}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.MemoryDisclosure.PersonFamiliarity["qq:2"] = "L2"
	o := &Ops{db: db, cmds: map[string]*Command{}, LiveConfig: func() config.Config { return cfg }}
	o.RegisterMemory(&disclosureAdminStub{})
	cmd := o.cmds["familiarity"]
	if cmd == nil || !cmd.QQ || !cmd.Local {
		t.Fatal(cmd)
	}
	for _, entry := range []Entry{EntryQQ, EntryLocal} {
		out, err := cmd.Run(ctx, Request{Entry: entry})
		if err != nil || strings.Contains(out, "隐藏正文") != (entry == EntryLocal) ||
			!strings.Contains(out, "qq:1 L3 复盘演进 2026-12-09") || !strings.Contains(out, "qq:2 L2 维护者基线") {
			t.Fatal(out, err)
		}
	}
	cfg.MemoryDisclosure.LockedPeople = []string{"qq:1"}
	out, err := cmd.Run(ctx, Request{Entry: EntryQQ})
	if err != nil || !strings.Contains(out, "qq:1 L1 维护者锁定") || strings.Contains(out, "隐藏正文") {
		t.Fatal(out, err)
	}
}
