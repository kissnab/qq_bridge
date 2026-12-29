package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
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

func TestViewImageReasonsRegistered(t *testing.T) {
	for _, code := range []core.ReasonCode{"MEDIA_NOT_FOUND", "MEDIA_NOT_VISIBLE", "MEDIA_PENDING", "MEDIA_EXPIRED",
		"MEDIA_UNAVAILABLE", "MEDIA_FILE_MISSING", "MEDIA_DECODE_LIMIT", "MEDIA_ENCODE_TOO_LARGE"} {
		if !core.ValidReason(code) {
			t.Error(code)
		}
	}
}

func TestSVGViewImage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "view.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := img.DefaultConfig(dir)
	cfg.CacheDir = filepath.Join(dir, "cache")
	cfg.ResvgBin = filepath.Join(dir, "mock")
	if err := os.WriteFile(cfg.ResvgBin, []byte("#!/bin/sh\nset -eu\nfor last do :; done\n/bin/cp \"$0.png\" \"$last\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	svc := img.New(db, cfg, nil, nil)
	provider := Provider{V: svc}
	g, now := core.GroupChat(1), time.Now()
	data := []byte(`<svg><title>图</title><text>&lt;中文&gt;</text><defs><text>隐藏</text></defs></svg>`)
	m := store.Media{ID: "med_svg", SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Kind: "svg",
		MIME: "image/svg+xml", Ext: ".svg", Size: int64(len(data)), CreatedAt: now, LastSeenAt: now}
	if err := os.WriteFile(svc.Path(m), data, 0600); err != nil {
		t.Fatal(err)
	}
	var seq int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, g, core.ChatGroup, "", now); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "svg", Sender: "qq:1",
			Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now,
			Segments: []core.Segment{{Type: "file", Data: map[string]any{"name": "foo.svg"}}}})
		if err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &m); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.FileRef{OwnerType: "message_seg", OwnerID: fmt.Sprintf("m%d#0", seq),
			Chat: g, MsgSeq: seq, Kind: "svg", MedID: m.ID, State: "saved", At: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	short := fmt.Sprintf("m%d", seq)
	call := func(ref string) gateway.Result {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"ref": ref})
		res, err := provider.run(ctx, gateway.Call{Chat: g, Args: args})
		if err != nil || len(res.Items) != 1 {
			t.Fatal(res, err)
		}
		return res
	}
	for _, size := range []int{16, 640} {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.NoCompression}
		if err := enc.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, size, size))); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ResvgBin+".png", buf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		mime := "image/png"
		if size == 640 {
			mime = "image/jpeg"
			if err := os.Remove(filepath.Join(cfg.CacheDir, "svg", m.SHA256+"_1024.png")); err != nil {
				t.Fatal(err)
			}
		}
		for _, ref := range []string{m.ID, short + "#0", short} {
			res := call(ref)
			item := res.Items[0]
			if ref == short {
				ref += "#0"
			}
			want := fmt.Sprintf("SVG 文件 %s（%dx%d）\nSVG 可见文字：图 ＜中文＞", ref, size, size)
			if item.Image == nil || item.Image.MIME != mime || item.Text != want || res.Meta["is_svg"] != true ||
				strings.Join(item.Sources, ",") != fmt.Sprintf("msg:%d,med:med_svg", seq) {
				t.Fatal(ref, item.Text, item.Sources, res.Meta)
			}
		}
	}
	if err := os.WriteFile(svc.Path(m), []byte("<svg><script/></svg>"), 0600); err != nil {
		t.Fatal(err)
	}
	if res := call(m.ID); res.Reason != "MEDIA_UNAVAILABLE" || res.Items[0].Control != gateway.CtlMediaUnsafeSVG ||
		gateway.Text(res.Items[0].Control) != img.UnsafeSVGNote {
		t.Fatal(res)
	}
	if err := db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.Recall(ctx, g, "svg", now, "test")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{short, m.ID} {
		if res := call(ref); res.Items[0].Image != nil || res.Items[0].Control != gateway.CtlNotFound {
			t.Fatal(res)
		}
	}
}
