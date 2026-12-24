package ctxbuild

import (
	"context"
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
	if out := r.forward(m); !strings.Contains(out, "[图片 med_0，未查看][表情包：猫，med_1，未查看][图片（正在保存）][图片：猫][图片][图片]") {
		t.Fatal(out)
	}
	r.visionEnabled = false
	if out := r.forward(m); !strings.Contains(out, "[图片][图片：猫][图片][图片：猫][图片][图片]") || strings.Contains(out, "med_") {
		t.Fatal(out)
	}
}
