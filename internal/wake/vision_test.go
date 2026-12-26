package wake

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

type stubToolProvider struct{ names []string }

func (p stubToolProvider) Tools() []gateway.ToolDef {
	out := make([]gateway.ToolDef, 0, len(p.names))
	for _, n := range p.names {
		out = append(out, gateway.ToolDef{
			Name:        n,
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Kinds:       ChatKinds(),
			Handler:     func(context.Context, gateway.Call) (gateway.Result, error) { return gateway.Result{}, nil },
		})
	}
	return out
}

func TestWakeTextOnlyModelDegradesImageAndExcludesViewImageTool(t *testing.T) {
	// V-C05 收尾：在纯文本大脑的正常唤醒入口同时断言：
	// 1) 正文出现“[图片（当前模式暂不能看图）]”且不出现 view_image 提示；
	// 2) 网关开放并传给驱动的工具列表包含 history_search 且不包含 view_image。
	f := setup(t, ok("我看不到图呀"))
	gw := gateway.New(f.db, nil, nil)
	gw.Register(stubToolProvider{names: []string{"history_search", "view_image"}})
	f.o.d.Gateway = gw

	// 配置纯文本 DeepSeek 端点并设为活动大脑
	cfg := config.Defaults()
	tr := true
	cfg.Brain.Provider = "api:ds"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"ds": {
			Dialect:   "deepseek",
			BaseURL:   "https://api.deepseek.com/v1",
			APIKeyEnv: "DS_KEY",
			AllowProd: &tr,
			ModelChat: "deepseek-chat",
		},
	}
	reg := brain.NewRegistry()
	reg.Register(&stubDriver{name: "api:ds"})
	rt := NewRuntimeStore(f.db, cfg, reg, f.o.d.Ledger, nil, nil)
	if err := rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Switch(f.ctx, "api:ds", ModelOverrides{}, true, "test"); err != nil {
		t.Fatal(err)
	}
	if snap := rt.Snapshot(); snap.Provider != "api:ds" {
		t.Fatalf("expected active provider api:ds, got %q", snap.Provider)
	}
	f.o.rt = rt

	t0 := time.Now()
	var seq int64
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{
			Chat: f.chat, PlatformID: "img1", Sender: core.QQPerson(10002), SenderName: "友",
			Kind: core.KindChat, Origin: "realtime", PlatformTime: t0, ReceivedAt: t0,
			Segments: []core.Segment{
				{Type: "text", Data: map[string]any{"text": "帮我看看这张图"}},
				{Type: "image"},
			},
		})
		if err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.MediaRef{MsgSeq: seq, SegIdx: 1, MedID: "med_1", State: "saved", At: t0})
	})

	go f.o.Run(f.ctx)
	f.enqueue(seq)

	deadline := time.Now().Add(5 * time.Second)
	for f.brain.calls() < 1 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if f.brain.calls() < 1 {
		t.Fatal("wake did not invoke brain")
	}

	f.brain.mu.Lock()
	spec := f.brain.specs[0]
	f.brain.mu.Unlock()

	prompt := string(spec.Prompt)
	if !strings.Contains(prompt, "[图片（当前模式暂不能看图）]") {
		t.Fatalf("expected degraded image notice in prompt, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "view_image") || strings.Contains(string(spec.SystemPrompt), "view_image") {
		t.Fatalf("text-only model must not receive view_image instructions")
	}
	if !slices.Contains(spec.Tools, "history_search") {
		t.Fatalf("expected history_search in tools, got %v", spec.Tools)
	}
	if slices.Contains(spec.Tools, "view_image") {
		t.Fatalf("text-only model must NOT receive view_image tool, got %v", spec.Tools)
	}
}

func TestCollectInlineMFace(t *testing.T) {
	f := setup(t)
	svc := media.New(f.db, media.DefaultConfig(t.TempDir()), nil, nil)
	f.o.d.Media = svc
	now := time.Now()
	med := store.Media{ID: "med_sticker", Kind: "image", SHA256: strings.Repeat("a", 64), Ext: ".png",
		MIME: "image/png", Width: 2, Height: 2, CreatedAt: now, LastSeenAt: now}
	segs := make([]core.Segment, maxAutoInlineImages)
	for i := range segs {
		segs[i] = core.Segment{Type: "mface", Data: map[string]any{"summary": "[无图]"}}
	}
	idx := len(segs)
	segs = append(segs, core.Segment{Type: "mface", Data: map[string]any{"summary": "[猫]", "has_media": true}})
	var seq int64
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(f.ctx, store.Message{
			Chat: f.chat, PlatformID: "sticker", Sender: core.QQPerson(10002), Origin: "realtime",
			Kind: core.KindChat, PlatformTime: now, ReceivedAt: now,
			Segments: segs,
		})
		if err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &med); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.MediaRef{MsgSeq: seq, SegIdx: idx, MedID: med.ID, State: "saved", At: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	w := store.Wake{Chat: f.chat, RangeToSeq: seq}
	if imgs, tokens := f.o.collectInlineImages(f.ctx, w, nil, "api:test", true); len(imgs) != 0 || tokens != 0 {
		t.Fatal("inlined missing file", imgs, tokens)
	}
	file, err := os.Create(svc.Path(med))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	imgs, tokens := f.o.collectInlineImages(f.ctx, w, nil, "api:test", true)
	if len(imgs) != 1 || imgs[0].Ref != fmt.Sprintf("m%d#%d", seq, idx) || imgs[0].MedID != med.ID ||
		len(imgs[0].Data) == 0 || tokens <= 0 || tokens != imgs[0].EstTokens {
		t.Fatal(imgs, tokens)
	}
}
