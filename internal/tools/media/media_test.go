package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	img "github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestViewImageFileID(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "tools.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := img.DefaultConfig(dir)
	cfg.MaxEdge = 8
	svc := img.New(db, cfg, nil, nil)
	g, now := core.GroupChat(1), time.Now()
	m := store.Media{ID: "med_test", Kind: "image", MIME: "image/png", SHA256: strings.Repeat("a", 64), Ext: ".png", CreatedAt: now, LastSeenAt: now}
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 16, 8))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svc.Path(m), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	var seq int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, g, core.ChatGroup, "群", now); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "p", Kind: core.KindChat, Sender: "qq:1",
			Origin: "realtime", PlatformTime: now, ReceivedAt: now, Segments: []core.Segment{{Type: "forward"}}})
		if err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &m); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.FileRef{OwnerType: "forward_node", OwnerID: fmt.Sprintf("m%d:fn0#0", seq),
			Chat: g, MsgSeq: seq, MedID: m.ID, State: "saved", At: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	p := Provider{V: svc}
	call := gateway.Call{Chat: g, Args: json.RawMessage(`{"ref":"med_test"}`)}
	res, err := p.run(ctx, call)
	if err != nil || len(res.Items) != 1 || res.Items[0].Image == nil {
		t.Fatal(res, err)
	}
	item := res.Items[0]
	if item.Text != "图片 med_test（8x4）" || strings.Join(item.Sources, ",") != fmt.Sprintf("msg:%d,med:med_test", seq) {
		t.Fatal(item.Text, item.Sources)
	}
	if size, err := jpeg.DecodeConfig(bytes.NewReader(item.Image.Data)); err != nil || size.Width != 8 || size.Height != 4 || item.Image.MIME != "image/jpeg" {
		t.Fatal(size, err)
	}
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.Recall(ctx, g, "p", now, "test"); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.FileRef{OwnerType: "generated", OwnerID: "gen",
			Chat: g, MedID: m.ID, State: "saved", At: now})
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := p.run(ctx, call); err != nil || len(res.Items) != 1 || strings.Join(res.Items[0].Sources, ",") != "med:med_test" {
		t.Fatal(res, err)
	}
	call.Chat = core.GroupChat(2)
	if res, err := p.run(ctx, call); err != nil || res.Reason != "MEDIA_NOT_FOUND" || len(res.Items) != 1 || res.Items[0].Image != nil {
		t.Fatal(res, err)
	}
}
