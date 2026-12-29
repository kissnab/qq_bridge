package output

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type stickerChannel struct {
	calls int
	msg   []map[string]any
}

func (c *stickerChannel) State() onebot.State { return onebot.StateOnline }
func (c *stickerChannel) DoLate(_ context.Context, action string, params any, _ func(onebot.Response)) (onebot.Response, error) {
	c.calls++
	c.msg = params.(map[string]any)["message"].([]map[string]any)
	return onebot.Response{Data: []byte(`{"message_id":42}`)}, nil
}

func TestStageAndSendSticker(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Stickers.Enabled = true
	p := ingest.New(ingest.Deps{DB: db, Identity: cfg.IdentityInfo(), Config: cfg})
	ch := &stickerChannel{}
	s := New(db, ch, p, cfg.IdentityInfo(), cfg, nil, nil)
	lib := sticker.New(db, dir, nil, cfg.Stickers, nil, nil)
	s.SetStickers(lib)
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".upload-test"), b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	row, err := lib.SaveFromTempFile(ctx, ".upload-test", "笑", "", "")
	if err != nil {
		t.Fatal(err)
	}
	chat := core.PrivateChat(maintQQ)
	stage := func(att string) store.Outbox {
		t.Helper()
		err := db.Write(ctx, func(tx *store.Tx) error {
			seq, _, err := tx.InsertMessage(ctx, store.Message{Chat: chat, PlatformID: "41"})
			if err != nil {
				return err
			}
			n, err := s.Stage(ctx, tx, wake.StageInput{Att: att, Chat: chat, Reply: brain.ChatReply{Messages: []brain.ReplyMessage{
				{StickerID: "stk_missing", Text: "[表情包 stk_missing]"}, {StickerID: row.ID, QuoteOf: seq},
			}}})
			if n != 1 {
				t.Errorf("staged %d", n)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		o, ok, err := store.Get[store.Outbox](ctx, db, "att_id=?", att)
		if err != nil || !ok || o.Kind != "sticker" || o.Text != row.ID {
			t.Fatal(o, err)
		}
		return o
	}
	o := stage("att_one")
	if ds, err := db.DecisionsByReason(ctx, "STICKER_NOT_FOUND"); err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	s.sendOne(ctx, o)
	if len(ch.msg) != 2 || ch.msg[0]["type"] != "reply" || ch.msg[1]["type"] != "image" {
		t.Fatal(ch.msg)
	}
	data := ch.msg[1]["data"].(map[string]any)
	if data["file"] != "base64://"+base64.StdEncoding.EncodeToString(b.Bytes()) || data["sub_type"] != 1 {
		t.Fatal(data)
	}
	s.succeeded(ctx, o, nil, "42", true)
	if got, _, err := lib.Get(ctx, row.ID); err != nil || got.UseCount != 1 || got.LastUsedAt.IsZero() {
		t.Fatal(got, err)
	}
	if m, ok, err := store.Get[store.Message](ctx, db, "out_id=?", o.ID); err != nil || !ok || len(m.Segments) != 2 || m.Segments[1].Type != "sticker" || m.Segments[1].Data["meaning"] != "笑" {
		t.Fatal(m, err)
	}
	missing := stage("att_two")
	if err := os.Remove(filepath.Join(dir, row.SHA256+row.Ext)); err != nil {
		t.Fatal(err)
	}
	s.sendOne(ctx, missing)
	if got, err := db.GetOutbox(ctx, missing.ID); err != nil || ch.calls != 1 || got.State != store.OutFailed || got.Reason != "STICKER_NOT_FOUND" {
		t.Fatal(got, err)
	}
}
