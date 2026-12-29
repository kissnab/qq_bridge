package sticker

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

func library(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults().Stickers
	cfg.Enabled = true
	return New(db, t.TempDir(), media.New(db, media.DefaultConfig(t.TempDir()), nil, nil), cfg, nil, nil)
}

func picture(t *testing.T, width int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, width, 1))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestChatRequiresViewedVisibleImage(t *testing.T) {
	ctx := t.Context()
	s := library(t)
	b := picture(t, 2)
	m := store.Media{ID: "med_test", SHA256: fmt.Sprintf("%x", sha256.Sum256(b)), Ext: ".png", MIME: "image/png", Kind: "image"}
	if err := os.WriteFile(s.media.Path(m), b, 0600); err != nil {
		t.Fatal(err)
	}
	a := SaveChatSpec{Chat: core.GroupChat(1), SesID: "ses_a", Ref: "m1#0", Meaning: "笑"}
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		if _, _, err := tx.InsertMessage(ctx, store.Message{Chat: a.Chat, PlatformID: "123", Kind: core.KindChat, Segments: []core.Segment{{Type: "image"}}}); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &m); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.MediaRef{MsgSeq: 1, MedID: m.ID, State: "saved"}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.Injection{SesID: "other", Key: "msg:1", Kind: "tool_media"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveFromChat(ctx, a); !errors.Is(err, ErrNotViewed) {
		t.Fatal(err)
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.Injection{SesID: "msg_only", Key: "msg:1", Kind: "tool_media", Outcome: "included"}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.Injection{SesID: a.SesID, Key: "med:" + m.ID, Kind: "tool_media", Outcome: "included"})
	})
	if err != nil {
		t.Fatal(err)
	}
	single := a
	single.SesID = "msg_only"
	saved, err := s.SaveFromChat(ctx, single)
	if err != nil {
		t.Fatal(err)
	}
	id := saved.ID
	for _, ref := range []string{"m1#0", "m1", m.ID} {
		a.Ref = ref
		row, err := s.SaveFromChat(ctx, a)
		if err != nil || row.SourceChat != a.Chat || row.SourceMsgSeq != 1 || id != "" && id != row.ID {
			t.Fatal(row, err)
		}
		id = row.ID
		other := a
		other.Chat = core.PrivateChat(2)
		if _, err := s.SaveFromChat(ctx, other); err == nil {
			t.Fatal("cross-chat", ref)
		}
	}
	if err := s.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](ctx, tx, map[string]any{"segments_json": `[{"type":"image"},{"type":"image"}]`}, "msg_seq=1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveFromChat(ctx, single); !errors.Is(err, ErrNotViewed) {
		t.Fatal("ambiguous message contact", err)
	}
	if err := s.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(time.Now())}, "msg_seq=1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"m1", m.ID} {
		a.Ref = ref
		if _, err := s.SaveFromChat(ctx, a); err == nil {
			t.Fatal("recalled", a.Ref)
		}
	}
	if err := os.Remove(s.media.Path(m)); err != nil {
		t.Fatal(err)
	}
	if _, got, err := s.LoadForSend(ctx, id); err != nil || !bytes.Equal(got, b) {
		t.Fatal(err)
	}
	if rows, err := s.Search(ctx, "笑", 0); err != nil || len(rows) != 1 || rows[0].SourceChat != "" || rows[0].SourceMsgSeq != 0 {
		t.Fatal(rows, err)
	}
}

func TestImportLimitsSearchAndDelete(t *testing.T) {
	ctx := t.Context()
	s := library(t)
	cfg := s.Config()
	cfg.MaxCount = 2
	s.SetConfig(cfg)
	for _, name := range []string{"../a", "file.png", ".upload-../x", ".upload-x\\a", ".upload-a..b"} {
		if _, err := s.SaveFromTempFile(ctx, name, "a", "", ""); !errors.Is(err, ErrInvalid) {
			t.Fatal(name, err)
		}
	}
	save := func(b []byte, meaning string) (store.Sticker, error) {
		file := filepath.Join(s.dir, ".upload-test")
		if err := os.WriteFile(file, b, 0600); err != nil {
			t.Fatal(err)
		}
		row, err := s.SaveFromTempFile(ctx, filepath.Base(file), meaning, "开心,开心 笑，笑", "哈哈")
		if _, statErr := os.Stat(file); !os.IsNotExist(statErr) {
			t.Fatal("temp file left")
		}
		return row, err
	}
	var huge bytes.Buffer
	if err := png.Encode(&huge, image.NewGray(image.Rect(0, 0, 4001, 4000))); err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{huge.Bytes(), nil, []byte("hello"), picture(t, 4097), append(picture(t, 1), make([]byte, cfg.MaxBytes)...)} {
		if _, err := save(b, "笑"); !errors.Is(err, ErrInvalid) {
			t.Fatal(err)
		}
	}
	a, err := save(picture(t, 1), "a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := save(picture(t, 2), "b")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.dir, a.SHA256+a.Ext)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	dup, err := save(picture(t, 1), " <猫>\n")
	if err != nil || dup.ID != a.ID || dup.Meaning != "＜猫＞" || dup.Tags != "开心,笑" {
		t.Fatal(dup, err)
	}
	if _, _, err := s.LoadForSend(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := save(picture(t, 3), "c"); !errors.Is(err, ErrLibraryFull) {
		t.Fatal(err)
	}
	s.MarkUsed(ctx, b.ID)
	for query, first := range map[string]string{"": b.ID, "哈哈": b.ID, "猫 笑": a.ID} {
		rows, err := s.Search(ctx, query, 1)
		if err != nil || len(rows) != 1 || rows[0].ID != first || rows[0].UpdatedAt.IsZero() {
			t.Fatal(rows, err)
		}
	}
	if row, err := s.UpdateMeta(ctx, a.ID, strings.Repeat("猫", 100), "", ""); err != nil || len([]rune(row.Meaning)) != 80 {
		t.Fatal(row, err)
	}
	if err := s.Delete(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestConcurrentDedupAndUsage(t *testing.T) {
	ctx := t.Context()
	s := library(t)
	img := picture(t, 3)
	var wg sync.WaitGroup
	for i := range 8 {
		name := fmt.Sprintf(".upload-%d", i)
		if err := os.WriteFile(filepath.Join(s.dir, name), img, 0600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			row, err := s.SaveFromTempFile(ctx, name, "笑", "", "")
			if err != nil {
				t.Error(err)
				return
			}
			s.MarkUsed(ctx, row.ID)
		})
	}
	wg.Wait()
	rows, err := s.List(ctx, "")
	if err != nil || len(rows) != 1 || rows[0].UseCount != 8 {
		t.Fatal(rows, err)
	}
}

func TestStickerFileWhitelist(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, row := range []store.Sticker{
		{SHA256: "../" + hash, MIME: "image/png", Ext: ".png"},
		{SHA256: hash[:63], MIME: "image/png", Ext: ".png"},
		{SHA256: strings.Repeat("g", 64), MIME: "image/png", Ext: ".png"},
		{SHA256: hash, MIME: "image/svg+xml", Ext: ".svg"},
		{SHA256: hash, MIME: "image/png", Ext: ".png/../../secret"},
	} {
		if ValidFile(row) {
			t.Fatal(row)
		}
	}
}
