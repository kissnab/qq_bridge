package sticker

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestHotToolsAndPrivateSources(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults().Stickers
	lib := sticker.New(db, t.TempDir(), nil, cfg, nil, nil)
	p := Provider{Library: lib, Kinds: []string{"chat_private"}}
	g := gateway.New(db, nil, nil)
	g.Register(p)
	spec := gateway.OpenSpec{Att: "a", Kind: "chat_private", Allowed: []string{"sticker_save", "sticker_search", "sticker_delete"}}
	for _, enabled := range []bool{false, true, false} {
		cfg.Enabled = enabled
		lib.SetConfig(cfg)
		_, names := g.Open(spec)
		g.Close(spec.Att)
		if enabled && len(names) != 3 || !enabled && len(names) != 0 {
			t.Fatal(names)
		}
	}
	cfg.Enabled = true
	lib.SetConfig(cfg)
	row := store.Sticker{ID: "stk_1", Meaning: "笑", Tags: "开心", SourceChat: "qq:g:999", SourceMsgSeq: 888, SHA256: strings.Repeat("a", 64), MIME: "image/png", Ext: ".png"}
	if err := db.Write(ctx, func(tx *store.Tx) error { return store.Insert(ctx, tx, &row) }); err != nil {
		t.Fatal(err)
	}
	got, err := p.search(ctx, gateway.Call{Args: []byte(`{"query":"开心"}`)})
	if err != nil || len(got.Items) != 1 || got.Items[0].Text != "stk_1 | 笑 | 标签：开心" || strings.Join(got.Items[0].Sources, "") != row.ID {
		t.Fatal(got, err)
	}
	del, err := p.remove(ctx, gateway.Call{Args: []byte(`{"stk_id":"stk_1"}`)})
	if err != nil || del.Reason != "STICKER_DELETED" {
		t.Fatal(del, err)
	}
}
