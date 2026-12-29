package ctxbuild

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestVisionRenderingReplyRefAndHistory(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "ctx.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	b := New(db, DefaultConfig(), core.Identity{SelfQQ: 999}, nil)
	g := core.GroupChat(1)

	var seqOld, seqReply int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, _ = tx.EnsureChat(ctx, g, core.ChatGroup, "群", t0)
		// 旧消息：很长的前置文字 + 一张已保存图片（segIdx 1）
		seqOld, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: g, PlatformID: "p1", Sender: "qq:1", SenderName: "甲", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{
				{Type: "text", Data: map[string]any{"text": "这是一段非常非常非常非常非常非常非常长的前置文字说明用来触发引用截断"}},
				{Type: "image"},
			},
		})
		_ = store.Insert(ctx, tx, &store.MediaRef{MsgSeq: seqOld, SegIdx: 1, MedID: "med_1", State: "saved", At: t0})

		// 新消息：引用旧消息并 @她 + 发了一张保存中图片（segIdx 2）
		seqReply, _, _ = tx.InsertMessage(ctx, store.Message{
			Chat: g, PlatformID: "p2", Sender: "qq:2", SenderName: "乙", Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: time.Now(),
			AtMe: true, ReplyToSeq: seqOld,
			Segments: []core.Segment{
				{Type: "reply"},
				{Type: "text", Data: map[string]any{"text": "这张图啥意思"}},
				{Type: "image"},
			},
		})
		return nil
	})

	// 1. visionEnabled = true：被引用旧图即使文本被截断也保留 m<seqOld>#1；保存中图片带稳定引用
	src := newSource(ctx, db, b.mediaSource(), time.Now())
	r := &renderer{b: b, src: src, attrMax: 20, visionEnabled: true}
	mReply, _ := db.GetMessage(ctx, seqReply)
	out, _ := r.body(mReply)
	if !strings.Contains(out, "m"+itoa(seqOld)+"#1") {
		t.Fatalf("replyRef should preserve old image ref even when truncated, got: %s", out)
	}
	if !strings.Contains(out, "m"+itoa(seqReply)+"#2") || !strings.Contains(out, "正在保存") {
		t.Fatalf("pending direct image should include stable ref and saving note, got: %s", out)
	}

	// 2. visionEnabled = false：出现“当前模式暂不能看图”降级文案且不出现 view_image（V-C05）
	rOff := &renderer{b: b, src: src, attrMax: 20, visionEnabled: false}
	offOut, _ := rOff.body(mReply)
	if strings.Contains(offOut, "view_image") || !strings.Contains(offOut, "当前模式暂不能看图") {
		t.Fatalf("visionEnabled=false should render degraded image notice: %s", offOut)
	}

	// 3. History 共享状态查询与 visionEnabled
	hOn, err := b.History(ctx, HistorySpec{Chat: g, Limit: 5, VisionEnabled: true})
	if err != nil || len(hOn.Msgs) == 0 || !strings.Contains(hOn.Msgs[0].Text, "m"+itoa(seqOld)+"#1") {
		t.Fatalf("History with VisionEnabled=true should render image ref, got: %+v err=%v", hOn, err)
	}
	hOff, err := b.History(ctx, HistorySpec{Chat: g, Limit: 5, VisionEnabled: false})
	if err != nil || strings.Contains(hOff.Msgs[0].Text, "m"+itoa(seqOld)+"#1") || !strings.Contains(hOff.Msgs[0].Text, "当前模式暂不能看图") {
		t.Fatalf("History with VisionEnabled=false should render degraded image notice, got: %+v err=%v", hOff, err)
	}
}

func TestForwardFileRendering(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "forward.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	g, now := core.GroupChat(1), time.Now()
	var seq int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, g, core.ChatGroup, "群", now); err != nil {
			return err
		}
		var err error
		seq, _, err = tx.InsertMessage(ctx, store.Message{Chat: g, PlatformID: "f", Kind: core.KindChat, Sender: "qq:1",
			PlatformTime: now, ReceivedAt: now, Origin: "realtime", Segments: []core.Segment{{Type: "forward"}}})
		if err != nil {
			return err
		}
		node := store.ForwardNode{Time: now, ClaimedName: "甲"}
		for i, state := range []string{"saved", "saved", "pending", "failed", "", ""} {
			data := map[string]any{}
			if i == 1 || i == 3 {
				data["summary"] = "[猫]"
			}
			if state != "" {
				id := "m" + itoa(seq) + ":fn0#" + itoa(int64(i))
				data["file_ref"] = id
				if err := store.Insert(ctx, tx, &store.FileRef{OwnerType: "forward_node", OwnerID: id, Chat: g,
					MsgSeq: seq, State: state, MedID: "med_" + itoa(int64(i)), At: now}); err != nil {
					return err
				}
			}
			node.Segments = append(node.Segments, core.Segment{Type: "image", Data: data})
		}
		for _, state := range []string{"saved", "pending", "failed", ""} {
			data := map[string]any{"summary": "[狗]"}
			if state != "" {
				id := "m" + itoa(seq) + ":fn0#" + itoa(int64(len(node.Segments)))
				data["file_ref"] = id
				if err := store.Insert(ctx, tx, &store.FileRef{OwnerType: "forward_node", OwnerID: id, Chat: g,
					MsgSeq: seq, State: state, MedID: "med_dog", At: now}); err != nil {
					return err
				}
			}
			node.Segments = append(node.Segments, core.Segment{Type: "mface", Data: data})
		}
		node.Segments = append(node.Segments, core.Segment{Type: "mface"})
		return tx.SetForward(ctx, seq, "done", 1, []store.ForwardNode{node})
	})
	if err != nil {
		t.Fatal(err)
	}
	b := New(db, DefaultConfig(), core.Identity{SelfQQ: 999}, nil)
	src := newSource(ctx, db, b.mediaSource(), now)
	src.preloadMedia([]int64{seq})
	m, err := db.GetMessage(ctx, seq)
	if err != nil {
		t.Fatal(err)
	}
	r := renderer{b: b, src: src, attrMax: 20, visionEnabled: true}
	if out := r.forward(m); !strings.Contains(out, "[图片 med_0，未查看][表情包：猫，med_1，未查看][图片（正在保存）][图片：猫][图片][图片]"+
		"[表情包：狗，med_dog，未查看][表情：狗][表情：狗][表情：狗][表情]") {
		t.Fatal(out)
	}
	r.visionEnabled = false
	if out := r.forward(m); !strings.Contains(out, "[图片][图片：猫][图片][图片：猫][图片][图片]"+
		"[表情：狗][表情：狗][表情：狗][表情：狗][表情]") || strings.Contains(out, "med_") {
		t.Fatal(out)
	}
}

func TestMFaceRendering(t *testing.T) {
	now := time.Now()
	src := newSource(context.Background(), nil, nil, now)
	r := renderer{src: src, visionEnabled: true}
	m := store.Message{Seq: 7, Chat: core.GroupChat(1), AtMe: true, ReceivedAt: now, Segments: []core.Segment{
		{Type: "mface"},
		{Type: "mface", Data: map[string]any{"summary": "[<猫>]"}},
		{Type: "mface", Data: map[string]any{"summary": "[狗]", "has_media": true}},
	}}
	const prefix = "[表情包][表情包：&lt;猫&gt;]"
	key := MediaRefKey{Seq: 7, SegIdx: 2}
	for _, tc := range []struct {
		state  MediaState
		vision bool
		want   string
		ref    string
	}{
		{MediaSaved, true, "[表情包：狗，m7#2，发给你的，可用 view_image 查看]", "m7#2"},
		{MediaPending, true, "[表情包：狗，m7#2（正在保存）]", ""},
		{MediaFailed, true, "[表情包：狗]", ""},
		{MediaExpired, true, "[表情包：狗]", ""},
		{MediaSaved, false, "[表情包：狗]", ""},
	} {
		r.visionEnabled = tc.vision
		src.mediaStates[key] = tc.state
		if got, _ := r.body(m); got != prefix+tc.want {
			t.Errorf("state=%s vision=%t: %s", tc.state, tc.vision, got)
		}
		if tc.vision && r.firstVisibleImageRef(m) != tc.ref {
			t.Errorf("state=%s ref=%q", tc.state, r.firstVisibleImageRef(m))
		}
	}
	if got := plainBody(&r, m); got != "[表情][表情包：<猫>][表情包：狗]" {
		t.Fatal(got)
	}
}

func TestFaceRenderFallback(t *testing.T) {
	b := New(nil, DefaultConfig(), core.Identity{SelfQQ: 10001}, nil)
	r := renderer{b: b, src: newSource(t.Context(), nil, nil, time.Now()), attrMax: 20}
	m := store.Message{
		Seq: 12, Chat: core.GroupChat(1), Kind: core.KindChat,
		Segments: []core.Segment{
			{Type: "face", Data: map[string]any{"id": "178"}},
			{Type: "face", Data: map[string]any{"id": "277", "name": "/汪汪"}},
			{Type: "face", Data: map[string]any{"id": "999999"}},
		},
	}
	if got, _ := r.body(m); got != "[表情：斜眼笑][表情：汪汪][表情]" {
		t.Fatalf("body=%q", got)
	}
	if got := plainBody(&r, m); got != "[表情：斜眼笑][表情：汪汪][表情]" {
		t.Fatalf("plainBody=%q", got)
	}
}

func TestStickerCacheAndGuide(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := DefaultConfig()
	cfg.IdentityPath = filepath.Join(dir, "identity")
	if err := os.WriteFile(cfg.IdentityPath, []byte("你好"), 0600); err != nil {
		t.Fatal(err)
	}
	b := New(db, cfg, core.Identity{}, nil)
	off, h1, _, err := b.SystemFor(false)
	if err != nil || strings.Contains(string(off), "sticker_") {
		t.Fatal(err, string(off))
	}
	on, h2, _, err := b.SystemForChat(true, 1)
	if err != nil || !strings.Contains(string(on), "sticker_save") || h1 == h2 {
		t.Fatal(err, string(on))
	}
	err = db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.Media{ID: "med_1", Kind: "image", SHA256: "abc"}); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.MediaRef{MsgSeq: 1, MedID: "med_1", State: "saved"}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.Sticker{ID: "stk_1", SHA256: "abc", Meaning: "开心", SourceChat: "qq:g:999"})
	})
	if err != nil {
		t.Fatal(err)
	}
	src := newSource(ctx, db, b.mediaSource(), time.Now())
	src.stickers = map[MediaRefKey]store.StickerMatch{}
	src.preloadMedia([]int64{1})
	for _, typ := range []string{"image", "mface", "sticker"} {
		m := store.Message{Seq: 1, Segments: []core.Segment{{Type: typ, Data: map[string]any{"meaning": "开心"}}}}
		for _, vision := range []bool{true, false} {
			r := renderer{b: b, src: src, visionEnabled: vision}
			want := "[表情包：开心]"
			if vision && typ != "sticker" {
				want = "[已收藏表情包 stk_1：开心，m1#0]"
			}
			if got, _ := r.body(m); got != want {
				t.Fatal(typ, got)
			}
		}
	}
}
