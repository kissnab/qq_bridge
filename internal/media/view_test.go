package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func makePNGBytes(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeGIFBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.White, color.RGBA{R: 255, A: 255}}
	f1 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	f2 := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &gif.GIF{Image: []*image.Paletted{f1, f2}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

func TestEstimateImageTokens(t *testing.T) {
	if got := EstimateImageTokens(1024, 1024); got != 1948 {
		t.Fatalf("1024x1024 est=%d want 1948", got)
	}
	if got := EstimateImageTokens(1024, 768); got != 1511 {
		t.Fatalf("1024x768 est=%d want 1511", got)
	}
}

func TestPrepareImageResizeGIFAndBombGuard(t *testing.T) {
	dir := t.TempDir()

	// 1. 大图等比缩放到 1024，白底合成 JPEG
	bigPath := filepath.Join(dir, "big.png")
	if err := os.WriteFile(bigPath, makePNGBytes(t, 2000, 1000, color.NRGBA{R: 20, G: 100, B: 200, A: 128}), 0o600); err != nil {
		t.Fatal(err)
	}
	prep, reason, err := PrepareImage(bigPath, 1024, 82)
	if err != nil || reason != "" || prep == nil {
		t.Fatalf("PrepareImage big: prep=%v reason=%q err=%v", prep, reason, err)
	}
	if prep.OrigW != 2000 || prep.OrigH != 1000 || prep.Width != 1024 || prep.Height != 512 || prep.MIME != "image/jpeg" || prep.IsGIF {
		t.Fatalf("unexpected big prep: %+v", prep)
	}

	// 2. GIF 首帧
	gifPath := filepath.Join(dir, "anim.gif")
	if err := os.WriteFile(gifPath, makeGIFBytes(t, 120, 80), 0o600); err != nil {
		t.Fatal(err)
	}
	gp, reason, err := PrepareImage(gifPath, 1024, 82)
	if err != nil || reason != "" || gp == nil || !gp.IsGIF {
		t.Fatalf("PrepareImage gif: gp=%+v reason=%q err=%v", gp, reason, err)
	}

	// 3. 解压炸弹头（仅写 PNG IHDR 声明 20000x20000 并更新 IHDR CRC32，不分配真实像素内存）
	bomb := makePNGBytes(t, 2, 2, color.White)
	// PNG IHDR 宽高在偏移 16..23，CRC32 在偏移 29..33（覆盖偏移 12..29 即 "IHDR"+13字节数据）
	binary.BigEndian.PutUint32(bomb[16:20], 20000)
	binary.BigEndian.PutUint32(bomb[20:24], 20000)
	binary.BigEndian.PutUint32(bomb[29:33], crc32.ChecksumIEEE(bomb[12:29]))
	bombPath := filepath.Join(dir, "bomb.png")
	if err := os.WriteFile(bombPath, bomb, 0o600); err != nil {
		t.Fatal(err)
	}
	_, reason, err = PrepareImage(bombPath, 1024, 82)
	if err != nil || reason != "MEDIA_DECODE_LIMIT" {
		t.Fatalf("bomb guard: reason=%q err=%v, want MEDIA_DECODE_LIMIT", reason, err)
	}
}

func TestViewVisibilityAndBoundaries(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: t0}
	mediaDir := filepath.Join(dir, "media")
	_ = os.MkdirAll(mediaDir, 0o700)
	svc := New(db, DefaultConfig(mediaDir), clk, nil)

	imgBytes := makePNGBytes(t, 64, 48, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	sumBytes := sha256.Sum256(imgBytes)
	sum := hex.EncodeToString(sumBytes[:])
	_ = os.WriteFile(filepath.Join(mediaDir, sum+".png"), imgBytes, 0o600)

	gA, gB := core.GroupChat(100), core.GroupChat(200)
	var seqMulti, seqSingle, seqB, seqRecalled, seqPending int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		_, _ = tx.EnsureChat(ctx, gA, core.ChatGroup, "A", t0)
		_, _ = tx.EnsureChat(ctx, gB, core.ChatGroup, "B", t0)
		med := store.Media{ID: "med_1", SHA256: sum, MIME: "image/png", Ext: ".png", Size: int64(len(imgBytes)), Width: 64, Height: 48, CreatedAt: t0, LastSeenAt: t0}
		if err := store.Insert(ctx, tx, &med); err != nil {
			return err
		}
		// 文字 + 两张图（segIdx 1 和 2）
		seqMulti, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: gA, PlatformID: "p1", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "看图"}}, {Type: "image"}, {Type: "image"}},
		})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqMulti, SegIdx: 1, MedID: "med_1", State: "saved", At: t0})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqMulti, SegIdx: 2, MedID: "med_1", State: "expired", At: t0})

		// 单图消息（segIdx 1）
		seqSingle, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: gA, PlatformID: "p2", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "hi"}}, {Type: "image"}},
		})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqSingle, SegIdx: 1, MedID: "med_1", State: "saved", At: t0})

		// 群 B 同图
		seqB, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: gB, PlatformID: "p3", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{{Type: "image"}},
		})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqB, SegIdx: 0, MedID: "med_1", State: "saved", At: t0})

		// 已撤回消息
		seqRecalled, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: gA, PlatformID: "p4", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0, RecalledAt: t0,
			Segments: []core.Segment{{Type: "image"}},
		})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqRecalled, SegIdx: 0, MedID: "med_1", State: "saved", At: t0})

		// 保存中（无 media_refs）
		seqPending, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: gA, PlatformID: "p5", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{{Type: "image"}},
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// 正常查看 segIdx 1
	r, err := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqMulti) + "#1"})
	if err != nil || r.Image == nil || r.MedID != "med_1" {
		t.Fatalf("expected image, got %+v err=%v", r, err)
	}
	// segIdx 2 已过期
	r, _ = svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqMulti) + "#2"})
	if r.Image != nil || r.Reason != "MEDIA_EXPIRED" {
		t.Fatalf("expected MEDIA_EXPIRED, got %+v", r)
	}
	// 指向文字段（segIdx 0）或越界 -> ArgErr
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqMulti) + "#0"}); r.ArgErr == "" {
		t.Fatalf("expected ArgErr for text seg, got %+v", r)
	}
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqMulti) + "#9"}); r.ArgErr == "" {
		t.Fatalf("expected ArgErr for oob seg, got %+v", r)
	}
	// 简写：多图报错，单图成功
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqMulti)}); r.ArgErr == "" {
		t.Fatalf("expected ArgErr for shorthand multi-image, got %+v", r)
	}
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqSingle)}); r.Image == nil || r.SegIdx != 1 {
		t.Fatalf("expected shorthand single-image success, got %+v", r)
	}
	// 跨会话同图 -> MEDIA_NOT_VISIBLE
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqB) + "#0"}); r.Image != nil || r.Reason != "MEDIA_NOT_VISIBLE" {
		t.Fatalf("cross-chat should be denied, got %+v", r)
	}
	// 已撤回 -> MEDIA_NOT_VISIBLE
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqRecalled) + "#0"}); r.Image != nil || r.Reason != "MEDIA_NOT_VISIBLE" {
		t.Fatalf("recalled should be denied, got %+v", r)
	}
	// 保存中 <60s -> MEDIA_PENDING; >=60s -> MEDIA_UNAVAILABLE
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqPending) + "#0"}); r.Reason != "MEDIA_PENDING" {
		t.Fatalf("expected MEDIA_PENDING, got %+v", r)
	}
	clk.now = t0.Add(65 * time.Second)
	if r, _ := svc.View(ctx, ViewSpec{Chat: gA, Ref: "m" + itoa64(seqPending) + "#0"}); r.Reason != "MEDIA_UNAVAILABLE" {
		t.Fatalf("expected MEDIA_UNAVAILABLE after 60s, got %+v", r)
	}
}

func TestCleanupConcurrentResaveAndOrphanRepublish(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	now := t0.Add(40 * 24 * time.Hour)
	clk := &fakeClock{now: now}
	mediaDir := filepath.Join(dir, "media")
	_ = os.MkdirAll(mediaDir, 0o700)
	cfg := DefaultConfig(mediaDir)
	cfg.Keep = 30 * 24 * time.Hour
	svc := New(db, cfg, clk, nil)

	imgBytes := makePNGBytes(t, 32, 32, color.RGBA{R: 50, G: 150, B: 200, A: 255})
	sumBytes := sha256.Sum256(imgBytes)
	sum := hex.EncodeToString(sumBytes[:])
	filePath := filepath.Join(mediaDir, sum+".png")
	_ = os.WriteFile(filePath, imgBytes, 0o600)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(imgBytes)
	}))
	t.Cleanup(srv.Close)
	svc.SetHTTPClient(srv.Client())

	g := core.GroupChat(1)
	var seqOld, seqNew int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, _ = tx.EnsureChat(ctx, g, core.ChatGroup, "G", t0)
		_, _, _ = tx.SetChatStatus(ctx, g, store.ChatActive, "test", t0)
		_ = store.Insert(ctx, tx, &store.Media{ID: "med_old", SHA256: sum, MIME: "image/png", Ext: ".png", Size: int64(len(imgBytes)), Width: 32, Height: 32, CreatedAt: t0, LastSeenAt: t0})
		seqOld, _, _ = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "p1", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0, Segments: []core.Segment{{Type: "image"}}})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqOld, SegIdx: 0, MedID: "med_old", State: "saved", At: t0})
		seqNew, _, _ = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "p2", Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now, Segments: []core.Segment{{Type: "image"}}})
		return nil
	})

	// IMG-01 竞态 1：Cleanup 选出 med_old 为 TTL 候选后，并发执行同 SHA save 刷新 last_seen_at
	svc.beforeEvict = func(medID string) {
		if medID == "med_old" {
			svc.save(ctx, job{seq: seqNew, idx: 0, url: srv.URL})
		}
	}
	evicted, err := svc.Cleanup(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if evicted != 0 {
		t.Fatalf("refreshed media should NOT be evicted, evicted=%d", evicted)
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Fatalf("media file should remain readable: %v", err)
	}
	if ref, ok, _ := store.Get[store.MediaRef](ctx, db, "msg_seq = ? AND seg_idx = ?", seqNew, 0); !ok || ref.State != "saved" {
		t.Fatalf("new ref should remain saved: ok=%v ref=%+v", ok, ref)
	}

	// IMG-01 竞态 2：旧孤儿文件在孤儿扫描前被并发重新发布，扫描不应误删
	orphanBytes := makePNGBytes(t, 16, 16, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	osSumB := sha256.Sum256(orphanBytes)
	osSum := hex.EncodeToString(osSumB[:])
	orphanName := osSum + ".png"
	orphanPath := filepath.Join(mediaDir, orphanName)
	_ = os.WriteFile(orphanPath, orphanBytes, 0o600)
	oldTime := now.Add(-3 * time.Hour)
	_ = os.Chtimes(orphanPath, oldTime, oldTime)

	orphanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(orphanBytes)
	}))
	t.Cleanup(orphanSrv.Close)
	svc.SetHTTPClient(orphanSrv.Client())

	var seqOrphan int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		seqOrphan, _, _ = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "p3", Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now, Segments: []core.Segment{{Type: "image"}}})
		return nil
	})
	svc.beforeEvict = nil
	svc.beforeOrphanRemove = func(name string) {
		if name == orphanName {
			svc.save(ctx, job{seq: seqOrphan, idx: 0, url: orphanSrv.URL})
		}
	}
	if _, err := svc.Cleanup(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphanPath); err != nil {
		t.Fatalf("republished orphan file should NOT be deleted: %v", err)
	}
	if ref, ok, _ := store.Get[store.MediaRef](ctx, db, "msg_seq = ? AND seg_idx = ?", seqOrphan, 0); !ok || ref.State != "saved" {
		t.Fatalf("republished orphan ref should be saved: ok=%v ref=%+v", ok, ref)
	}
}

func itoa64(v int64) string {
	return string([]byte(fmtInt(v)))
}

func fmtInt(v int64) string {
	if v == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	return string(b[i:])
}
