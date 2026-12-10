package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

func testPNG(t *testing.T, c color.RGBA) ([]byte, string) {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			im.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, im); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	h := sha256.Sum256(b)
	return b, hex.EncodeToString(h[:])
}

func TestReplaySpaceMediaIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	svc := New(db, nil, dir, DefaultConfig(), nil, nil)
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	b1, sha1 := testPNG(t, color.RGBA{R: 255, A: 255})
	b2, sha2 := testPNG(t, color.RGBA{G: 255, A: 255})
	bMissing, shaMissing := testPNG(t, color.RGBA{B: 255, A: 255})
	bFuture, shaFuture := testPNG(t, color.RGBA{R: 120, G: 120, B: 120, A: 255})

	// 生产 data/media/ 存在 shaMissing，但样例目录故意不放（验证绝不回退读生产目录，IMG-02）
	prodDir := filepath.Join(dir, "media")
	_ = os.MkdirAll(prodDir, 0o700)
	_ = os.WriteFile(filepath.Join(prodDir, shaMissing+".png"), bMissing, 0o600)

	smpID := "smp_vis"
	smpMedDir := filepath.Join(dir, "samples", smpID, "media")
	_ = os.MkdirAll(smpMedDir, 0o700)
	_ = os.WriteFile(filepath.Join(smpMedDir, sha1+".png"), b1, 0o600)
	_ = os.WriteFile(filepath.Join(smpMedDir, sha2+".png"), b2, 0o600)
	_ = os.WriteFile(filepath.Join(smpMedDir, shaFuture+".png"), bFuture, 0o600)

	smp := store.Sample{ID: smpID, Source: "chat", State: "ready", ContentHash: "h1"}
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_ = store.Insert(ctx, tx, &smp)
		_ = store.Insert(ctx, tx, &store.SampleMedia{SmpID: smpID, SHA256: sha1, Name: sha1 + ".png", Size: int64(len(b1))})
		_ = store.Insert(ctx, tx, &store.SampleMedia{SmpID: smpID, SHA256: sha2, Name: sha2 + ".png", Size: int64(len(b2))})
		_ = store.Insert(ctx, tx, &store.SampleMedia{SmpID: smpID, SHA256: shaFuture, Name: shaFuture + ".png", Size: int64(len(bFuture))})
		// seq 1：同一条消息两张图（segIdx 1 和 2）
		_ = store.Insert(ctx, tx, &store.SampleMessage{
			SmpID: smpID, Seq: 1, Speaker: "other", Alias: "甲", At: t0,
			Segments: []core.Segment{
				{Type: "text", Data: map[string]any{"text": "两张图"}},
				{Type: "image", Data: map[string]any{"sha256": sha1}},
				{Type: "image", Data: map[string]any{"sha256": sha2}},
			},
		})
		// seq 2：样例缺文件但生产有同 SHA
		_ = store.Insert(ctx, tx, &store.SampleMessage{
			SmpID: smpID, Seq: 2, Speaker: "other", Alias: "乙", At: t0.Add(time.Minute),
			Segments: []core.Segment{{Type: "image", Data: map[string]any{"sha256": shaMissing}}},
		})
		// seq 3：截止点之后的消息且引用独有 SHA（不应出现在空间中，文件也不得复制到空间目录，V-C02）
		_ = store.Insert(ctx, tx, &store.SampleMessage{
			SmpID: smpID, Seq: 3, Speaker: "other", Alias: "丙", At: t0.Add(2 * time.Minute),
			Segments: []core.Segment{{Type: "image", Data: map[string]any{"sha256": shaFuture}}},
		})
		return nil
	})

	spaceDir := filepath.Join(dir, "space")
	sp, base1, err := svc.build(ctx, spaceDir, point{smp: smp, seq: 2, kind: "mention"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sp.db.Close() })

	// 1. seq 1 两张图均可读；即使删掉原始样本目录里的文件，已快照到空间目录的图仍可读（V-C02）
	_ = os.Remove(filepath.Join(smpMedDir, sha1+".png"))
	r1, err := sp.mediaSource.View(ctx, media.ViewSpec{Chat: spaceChat, Ref: "m1#1"})
	if err != nil || r1.Image == nil {
		t.Fatalf("m1#1 snapshot should remain readable even if sample file later removed: %+v err=%v", r1, err)
	}
	r2, err := sp.mediaSource.View(ctx, media.ViewSpec{Chat: spaceChat, Ref: "m1#2"})
	if err != nil || r2.Image == nil {
		t.Fatalf("m1#2 should be readable: %+v err=%v", r2, err)
	}
	// 2. 候选间样本文件被移除后重建第二个空间：BaseHash 必须不同，防相同基线下看到不同图（V-C02）
	sp2, base2, err := svc.build(ctx, filepath.Join(dir, "space2"), point{smp: smp, seq: 2, kind: "mention"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sp2.db.Close() })
	if base2 == base1 {
		t.Fatalf("BaseHash must change when sample media disappears between builds: %s", base1)
	}
	// 3. seq 2 样例缺文件：即使生产存在同 SHA 也必须不可用
	rMiss, _ := sp.mediaSource.View(ctx, media.ViewSpec{Chat: spaceChat, Ref: "m2#0"})
	if rMiss.Image != nil || rMiss.Reason != "MEDIA_UNAVAILABLE" {
		t.Fatalf("missing sample media must NOT fall back to prod, got %+v", rMiss)
	}
	// 4. 截止点后 seq 3 不存在于回放空间，且其独有原图文件绝不出现在空间目录中（V-C02）
	rAfter, _ := sp.mediaSource.View(ctx, media.ViewSpec{Chat: spaceChat, Ref: "m3#0"})
	if rAfter.Image != nil || rAfter.Reason != "MEDIA_NOT_VISIBLE" {
		t.Fatalf("post-cutoff message must not be visible, got %+v", rAfter)
	}
	if _, err := os.Stat(filepath.Join(spaceDir, "media", shaFuture+".png")); !os.IsNotExist(err) {
		t.Fatalf("post-cutoff unique image must NOT be copied into space media dir, stat err=%v", err)
	}
	// 5. BatchStatus 一致
	st, _ := sp.mediaSource.BatchStatus(ctx, []int64{1, 2}, t0)
	if st[ctxbuild.MediaRefKey{Seq: 1, SegIdx: 1}] != ctxbuild.MediaSaved || st[ctxbuild.MediaRefKey{Seq: 2, SegIdx: 0}] != ctxbuild.MediaFailed {
		t.Fatalf("unexpected BatchStatus: %+v", st)
	}
}

func TestFromChatPreservesEmojiSummaryIntoReplaySpace(t *testing.T) {
	// V-C06：FromChat -> build -> 渲染保留经匿名化处理的表情包摘要
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "fc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	svc := New(db, nil, dir, DefaultConfig(), nil, nil)
	svc.SetRuntime(Runtime{Identity: core.Identity{SelfQQ: 999}})
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	g := core.GroupChat(77)

	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, _ = tx.EnsureChat(ctx, g, core.ChatGroup, "群", t0)
		_, _, _ = tx.SetChatStatus(ctx, g, store.ChatActive, "test", t0)
		_, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: g, PlatformID: "p1", Sender: "qq:123", SenderName: "张三", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{{Type: "image", Data: map[string]any{"summary": "[张三点赞]", "emoji_id": "e42"}}},
		})
		return nil
	})

	out, err := svc.FromChat(ctx, g, t0.Add(-time.Minute), t0.Add(time.Minute), "emoji-test")
	if err != nil {
		t.Fatal(err)
	}
	smpID := out[len("样例 "):strings.Index(out, "：")]
	smp, _, _ := store.Get[store.Sample](ctx, db, "smp_id = ?", smpID)
	sp, _, err := svc.build(ctx, filepath.Join(dir, "space-emoji"), point{smp: smp, seq: 1, kind: "mention"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sp.db.Close() })

	b := ctxbuild.New(sp.db, ctxbuild.DefaultConfig(), spaceIdentity, fixedClock{t0.Add(time.Minute)})
	b.SetMediaStatus(sp.mediaSource)
	hOff, err := b.History(ctx, ctxbuild.HistorySpec{Chat: spaceChat, Limit: 5, VisionEnabled: false})
	if err != nil || len(hOff.Msgs) == 0 {
		t.Fatalf("history failed: %+v err=%v", hOff, err)
	}
	// 摘要中的真实昵称“张三”应被匿名化，且仍以“[表情包：...点赞]”形式保留
	if strings.Contains(hOff.Msgs[0].Text, "张三") || !strings.Contains(hOff.Msgs[0].Text, "[表情包：") || !strings.Contains(hOff.Msgs[0].Text, "点赞]") {
		t.Fatalf("expected anonymized emoji summary in replay render, got: %s", hOff.Msgs[0].Text)
	}
}
