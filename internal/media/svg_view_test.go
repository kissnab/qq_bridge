package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/svg"
	"github.com/kissnab/claude_bridge/internal/store"
)

type svgResolver func(context.Context, onebot.AttachmentQuery) (onebot.ResolvedAttachment, error)

func (r svgResolver) Resolve(ctx context.Context, q onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
	return r(ctx, q)
}

func svgFixture(t *testing.T) *fx {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "svg.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := DefaultConfig(filepath.Join(dir, "media"))
	cfg.Queue = 1
	cfg.ResvgBin = filepath.Join(dir, "resvg")
	if err := os.WriteFile(cfg.ResvgBin, []byte(`#!/bin/sh
set -eu
for last do :; done
/bin/cp "$0.png" "$last"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ResvgBin+".png", pngBytes(8, 4), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			http.Error(w, "expired", 403)
		case "/unsafe":
			fmt.Fprint(w, "<svg><script/></svg>")
		case "/huge":
			fmt.Fprint(w, strings.Repeat(" ", svg.MaxBytes+1))
		case "/invalid":
			fmt.Fprint(w, "<html/>")
		default:
			fmt.Fprint(w, `<svg width="8" height="4"><text>可见</text><text display="none">隐藏</text></svg>`)
		}
	}))
	t.Cleanup(srv.Close)
	s := New(db, cfg, nil, nil)
	s.SetHTTPClient(srv.Client())
	return &fx{t: t, ctx: t.Context(), db: db, dir: cfg.Dir, g: core.GroupChat(1), s: s, url: srv.URL}
}

func (f *fx) svgMessage(chat core.ChatKey, name string, extra ...core.Segment) AttachmentIngestSpec {
	f.t.Helper()
	now := time.Now()
	a := AttachmentIngestSpec{OwnerType: "message_seg", Chat: chat, ExpectedKind: "svg",
		OrigName: name, File: name, FileID: "file-id", BusID: "42"}
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, chat, core.ChatGroup, "", now); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(f.ctx, chat, store.ChatActive, "test", now); err != nil {
			return err
		}
		segs := []core.Segment{{Type: "file", Data: map[string]any{"name": name, "file_id": a.FileID, "busid": a.BusID}}}
		seq, _, err := tx.InsertMessage(f.ctx, store.Message{Chat: chat, PlatformID: core.NewID("p"), Sender: "qq:1",
			Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now, Segments: append(segs, extra...)})
		if err != nil {
			return err
		}
		a.MsgSeq, a.OwnerID = seq, fmt.Sprintf("m%d#0", seq)
		ref := a.job().file.PendingRef(now)
		ref.State = "remote"
		return store.Insert(f.ctx, tx, &ref)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func TestSVGRemoteViewAndCleanup(t *testing.T) {
	f := svgFixture(t)
	a := f.svgMessage(f.g, "私密.SVG", core.Segment{Type: "mface"})
	calls := 0
	f.s.SetAttachmentResolver(svgResolver(func(_ context.Context, q onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
		calls++
		if q.Chat != a.Chat || q.SegType != "file" || q.FileID != a.FileID || q.BusID != a.BusID || q.HintURL != "" {
			t.Fatal(q)
		}
		return onebot.ResolvedAttachment{URL: f.url}, nil
	}))
	view := func(ref string) ViewResult {
		t.Helper()
		res, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	short := fmt.Sprintf("m%d", a.MsgSeq)
	id := view(a.OwnerID).MedID
	if id == "" || calls != 1 {
		t.Fatal(id, calls)
	}
	for _, ref := range []string{short, a.OwnerID, id} {
		res := view(ref)
		if !res.IsSVG || res.Image == nil || res.Image.MIME != "image/png" || res.ExtraText != "可见" ||
			res.MedID != id || res.MsgSeq != a.MsgSeq || calls != 1 {
			t.Fatal(ref, res)
		}
	}
	other := core.GroupChat(2)
	f.checkResolve(other, id, "MEDIA_NOT_FOUND")
	b := f.svgMessage(other, "另一个.svg")
	f.s.RememberHintURL(b.OwnerID, f.url)
	f.s.IngestAttachment(f.ctx, b)
	if len(f.s.jobs) != 1 {
		t.Fatal("missing background job")
	}
	f.s.save(f.ctx, <-f.s.jobs)
	file := f.checkResolve(f.g, id, "")
	if file.OrigName != a.OrigName || f.checkResolve(other, id, "").OrigName != b.OrigName ||
		file.Kind != "svg" || file.MIME != "image/svg+xml" || filepath.Ext(file.Path) != ".svg" {
		t.Fatal(file)
	}
	cache := filepath.Join(f.s.svgCacheDir(), file.SHA256+"_1024.png")
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 640, 640))); err != nil || buf.Len() <= maxEncodedSoft {
		t.Fatal(buf.Len(), err)
	}
	if err := os.WriteFile(f.s.cfg.ResvgBin+".png", buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	res := view(id)
	if res.Image == nil || res.Image.MIME != "image/jpeg" || res.ExtraText != "可见" {
		t.Fatal(res)
	}
	im, err := jpeg.Decode(bytes.NewReader(res.Image.Data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := im.At(0, 0).RGBA(); min(r, g, b) < 65000 {
		t.Fatal("expected white background")
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](f.ctx, tx, map[string]any{"recalled_at": store.Ms(time.Now())}, "msg_seq = ?", a.MsgSeq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{short, a.OwnerID, id} {
		if res := view(ref); res.Image != nil || res.Reason == "" {
			t.Fatal(ref, res)
		}
	}
	orphan := filepath.Join(f.s.svgCacheDir(), strings.Repeat("f", 64)+"_100.png")
	if err := os.WriteFile(orphan, []byte("unused"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.Cleanup(f.ctx, time.Now().Add(2*time.Hour)); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan retained", err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.Cleanup(f.ctx, time.Now().Add(f.s.cfg.Keep+time.Hour)); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal("cache retained", err)
	}
}

func TestSVGDownloadFailureAndQueue(t *testing.T) {
	f := svgFixture(t)
	for path, want := range map[string]string{"/unsafe": "unsafe_svg", "/invalid": "not_svg", "/huge": "too_large"} {
		a := f.svgMessage(f.g, "x.svg")
		f.s.RememberHintURL(a.OwnerID, f.url+path)
		res, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: a.OwnerID})
		ref := f.fileRef(a.OwnerID)
		if err != nil || res.Image != nil || ref.State != "failed" || ref.Reason != want || ref.MedID != "" ||
			want == "unsafe_svg" && res.Note != UnsafeSVGNote || want == "too_large" && res.Reason != "MEDIA_DECODE_LIMIT" {
			t.Fatal(path, ref, res, err)
		}
	}
	if count, err := store.Count[store.Media](f.ctx, f.db, ""); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if files, err := os.ReadDir(f.dir); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	a := f.svgMessage(f.g, "a.svg", core.Segment{Type: "image"})
	b := f.svgMessage(f.g, "b.svg")
	f.s.SetAttachmentResolver(svgResolver(func(context.Context, onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
		return onebot.ResolvedAttachment{URL: f.url}, nil
	}))
	f.s.RememberHintURL(a.OwnerID, f.url+"/old")
	f.s.IngestAttachment(f.ctx, a)
	f.s.IngestAttachment(f.ctx, b)
	if len(f.s.jobs) != 1 || f.fileRef(b.OwnerID).State != "remote" {
		t.Fatal("full queue lost remote ref")
	}
	if res, err := f.s.View(f.ctx, ViewSpec{Chat: f.g, Ref: fmt.Sprintf("m%d", a.MsgSeq)}); err != nil || res.ArgErr == "" {
		t.Fatal(res, err)
	}
	spec := ViewSpec{Chat: f.g, Ref: a.OwnerID}
	if res, err := f.s.View(f.ctx, spec); err != nil || res.Reason != "MEDIA_PENDING" {
		t.Fatal(res, err)
	}
	f.s.save(f.ctx, <-f.s.jobs)
	if res, err := f.s.View(f.ctx, spec); err != nil || res.Image == nil {
		t.Fatal(res, err)
	}
}

func TestSVGShortFetchHandsOffToWorker(t *testing.T) {
	f := svgFixture(t)
	a := f.svgMessage(f.g, "a.svg")
	spec := ViewSpec{Chat: f.g, Ref: a.OwnerID}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.s.SetAttachmentResolver(svgResolver(func(short context.Context, _ onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
		deadline, ok := short.Deadline()
		if !ok || time.Until(deadline) > 4*time.Second {
			t.Fatal("missing short deadline")
		}
		cancel()
		return onebot.ResolvedAttachment{}, short.Err()
	}))
	if res, err := f.s.View(ctx, spec); err != nil || res.Reason != "MEDIA_PENDING" || len(f.s.jobs) != 1 {
		t.Fatal(res, err, len(f.s.jobs))
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.FileRef](f.ctx, tx, map[string]any{"at": store.Ms(time.Now().Add(-2 * pendingWindow))},
			"owner_id = ?", a.OwnerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := f.s.View(f.ctx, spec); err != nil || res.Reason != "MEDIA_UNAVAILABLE" {
		t.Fatal(res, err)
	}
	f.s.RememberHintURL(a.OwnerID, f.url)
	f.s.save(f.ctx, <-f.s.jobs)
	if err := os.Remove(f.s.cfg.ResvgBin); err != nil {
		t.Fatal(err)
	}
	if res, err := f.s.View(f.ctx, spec); err != nil || res.Reason != "MEDIA_UNAVAILABLE" || res.Image != nil {
		t.Fatal(res, err)
	}
	if n, err := f.s.Cleanup(f.ctx, time.Now().Add(f.s.cfg.Keep+time.Hour)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if res, err := f.s.View(f.ctx, spec); err != nil || res.Reason != "MEDIA_EXPIRED" {
		t.Fatal(res, err)
	}
}
