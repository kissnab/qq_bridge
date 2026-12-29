package ops

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestStickerCommands(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults()
	o := New(db, nil, nil, nil, nil, core.Identity{}, cfg, nil, nil)
	o.RegisterStickers(sticker.New(db, t.TempDir(), nil, cfg.Stickers, nil, nil))
	row := store.Sticker{ID: "stk_1", Meaning: "开心", Tags: "笑", UseCount: 3, SHA256: strings.Repeat("a", 64), MIME: "image/png", Ext: ".png"}
	if err := db.Write(ctx, func(tx *store.Tx) error { return store.Insert(ctx, tx, &row) }); err != nil {
		t.Fatal(err)
	}
	if got := o.Exec(ctx, EntryQQ, []string{"stickers"}, "test"); !strings.Contains(got, "stk_1 | 开心 | 笑 | 使用 3 次") {
		t.Fatal(got)
	}
	if got := o.Exec(ctx, EntryLocal, []string{"sticker", "del", row.ID}, "test"); !strings.Contains(got, "已删除") {
		t.Fatal(got)
	}
	if got := o.stickerCtl(ctx, StickerCtlRequest{Action: "get", ID: row.ID}); !got.NotFound {
		t.Fatal(got)
	}
}
