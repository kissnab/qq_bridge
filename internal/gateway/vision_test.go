package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

type stubReserver struct {
	budget int64
	used   int64
}

func (r *stubReserver) ToolResult(_ context.Context, toolTokens int64) error {
	if r.used+toolTokens > r.budget {
		return errors.New("budget exceeded")
	}
	r.used += toolTokens
	return nil
}

type staticProvider struct{ defs []ToolDef }

func (p staticProvider) Tools() []ToolDef { return p.defs }

func TestGatewayMultimodalLimitsSourcesAndSessionPersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "gw.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	g := New(db, nil, nil)
	chat := core.GroupChat(10)

	g.Register(staticProvider{defs: []ToolDef{
		{
			Name:            "img_ok",
			InputSchema:     json.RawMessage(`{"type":"object"}`),
			Kinds:           []string{"chat"},
			MaxResultTokens: 2400,
			Handler: func(_ context.Context, _ Call) (Result, error) {
				return Result{Items: []Item{{
					Text:    "图片 m1#0（800x600）",
					Image:   &ImagePart{Data: []byte("fakejpeg"), MIME: "image/jpeg", Width: 800, Height: 600, EstTokens: 1000},
					Sources: []string{"msg:1", "med:med_1"},
				}}}, nil
			},
		},
		{
			Name:            "img_over_tool_cap",
			InputSchema:     json.RawMessage(`{"type":"object"}`),
			Kinds:           []string{"chat"},
			MaxResultTokens: 500, // 单工具额度不足以容纳 1000 token 的图
			Handler: func(_ context.Context, _ Call) (Result, error) {
				return Result{Items: []Item{{
					Text:    "图片 m2#0",
					Image:   &ImagePart{Data: []byte("fakejpeg"), MIME: "image/jpeg", Width: 800, Height: 600, EstTokens: 1000},
					Sources: []string{"msg:2"},
				}}}, nil
			},
		},
		{
			Name:            "img_no_source",
			InputSchema:     json.RawMessage(`{"type":"object"}`),
			Kinds:           []string{"chat"},
			MaxResultTokens: 2400,
			Handler: func(_ context.Context, _ Call) (Result, error) {
				return Result{Items: []Item{{
					Text:  "带说明但缺来源的图",
					Image: &ImagePart{Data: []byte("fakejpeg"), MIME: "image/jpeg", Width: 800, Height: 600, EstTokens: 1000},
				}}}, nil
			},
		},
	}})

	// 1. 单工具限额不足（全局余额充足）：不返回图片字节也不保留图片说明，sent_images=0 且 sent_bytes=0（V-C04）
	resv1 := &stubReserver{budget: 10000}
	_, _ = g.Open(OpenSpec{Att: "att_1", Wak: "wak_1", Ses: "ses_1", Chat: chat, Kind: "chat", Allowed: []string{"img_over_tool_cap", "img_no_source", "img_ok"}, MaxCalls: 4, Usage: resv1})
	a1 := g.byHash[g.byAtt["att_1"]]

	hCap := g.handler(a1, g.tools["img_over_tool_cap"])
	outCap, err := hCap(ctx, &mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(outCap.Content) != 1 {
		t.Fatalf("over tool cap should drop image, got %d content blocks", len(outCap.Content))
	}
	if txt := outCap.Content[0].(*mcp.TextContent).Text; strings.Contains(txt, "图片 m2#0") || !strings.Contains(txt, controlText[CtlMediaTruncated]) {
		t.Fatalf("over tool cap should drop caption with image, got %q", txt)
	}
	tcsCap, _ := store.List[store.ToolCall](ctx, db, "started_at", 0, "tool = ?", "img_over_tool_cap")
	if len(tcsCap) != 1 || tcsCap[0].Meta["sent_images"] != float64(0) || tcsCap[0].Meta["sent_bytes"] != float64(0) {
		t.Fatalf("expected sent_images=0 and sent_bytes=0 in audit meta, got %+v", tcsCap)
	}

	// 2. 无来源的图文项：整项扣留，不送出文字也不送出图片
	hNoSrc := g.handler(a1, g.tools["img_no_source"])
	outNoSrc, err := hNoSrc(ctx, &mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(outNoSrc.Content) != 1 || outNoSrc.Content[0].(*mcp.TextContent).Text != controlText[CtlNotFound] {
		t.Fatalf("no-source image+text should be withheld completely, got %+v", outNoSrc.Content)
	}

	// 3. 正常交付：MCP 返回 TextContent + ImageContent，且写入 session_injections
	hOK := g.handler(a1, g.tools["img_ok"])
	outOK, err := hOK(ctx, &mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(outOK.Content) != 2 {
		t.Fatalf("expected text+image content, got %d", len(outOK.Content))
	}
	if ic, ok := outOK.Content[1].(*mcp.ImageContent); !ok || string(ic.Data) != "fakejpeg" || ic.MIMEType != "image/jpeg" {
		t.Fatalf("unexpected ImageContent: %+v", outOK.Content[1])
	}
	g.Close("att_1")

	// 4. 全局预算不足触发 budget_closing：清空图片，不写 session_injections
	resvTight := &stubReserver{budget: 200}
	_, _ = g.Open(OpenSpec{Att: "att_2", Wak: "wak_2", Ses: "ses_1", Chat: chat, Kind: "chat", Allowed: []string{"img_ok"}, MaxCalls: 4, Usage: resvTight})
	a2 := g.byHash[g.byAtt["att_2"]]
	outTight, _ := g.handler(a2, g.tools["img_ok"])(ctx, &mcp.CallToolRequest{})
	if len(outTight.Content) != 1 || !outTight.IsError {
		t.Fatalf("budget_closing must drop image and return error text, got %+v", outTight)
	}
	g.Close("att_2")

	// 5. 模拟重启重新打开 DB：验证 ses_1 跨尝试重启后仅保留第一次成功交付的来源，被扣留/预算收尾的从未登记（IMG-04）
	db.Close()
	db2, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db2.Close() })
	injs, err := store.List[store.Injection](ctx, db2, "id", 0, "ses_id = ? AND kind = ?", "ses_1", "tool_media")
	if err != nil {
		t.Fatal(err)
	}
	if len(injs) != 2 || injs[0].Key != "msg:1" || injs[1].Key != "med:med_1" || injs[0].AttID != "att_1" {
		t.Fatalf("unexpected persisted session_injections: %+v", injs)
	}
}

func TestGatewayVisibilityTxBlocksRecalledBeforeDelivery(t *testing.T) {
	// V-C03：Viewer 已生成图片，但在网关交付前消息被撤回 -> 事务内 VisibilityTx 拦截，无图片块且无 session_injections
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "vc03.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	chat := core.GroupChat(10)
	recalled := false
	g := New(db, nil, nil)
	g.Register(staticProvider{defs: []ToolDef{{
		Name:            "img_race",
		InputSchema:     json.RawMessage(`{"type":"object"}`),
		Kinds:           []string{"chat"},
		MaxResultTokens: 2400,
		Handler: func(_ context.Context, _ Call) (Result, error) {
			// 模拟解码压缩完成后、网关提交前消息恰好被撤回
			recalled = true
			return Result{Items: []Item{{
				Text:    "图片 m9#0",
				Image:   &ImagePart{Data: []byte("fakejpeg"), MIME: "image/jpeg", Width: 64, Height: 64, EstTokens: 300},
				Sources: []string{"msg:9", "med:med_9"},
			}}}, nil
		},
	}}})

	_, _ = g.Open(OpenSpec{
		Att: "att_r", Wak: "wak_r", Ses: "ses_r", Chat: chat, Kind: "chat",
		Allowed: []string{"img_race"}, MaxCalls: 4,
		VisibilityTx: func(_ context.Context, _ *store.Tx, _ core.ChatKey, _ []string) error {
			if recalled {
				return errors.New("recalled")
			}
			return nil
		},
	})
	a := g.byHash[g.byAtt["att_r"]]
	out, err := g.handler(a, g.tools["img_race"])(ctx, &mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Content) != 1 || out.Content[0].(*mcp.TextContent).Text != controlText[CtlNotFound] {
		t.Fatalf("recalled image must not be delivered, got %+v", out.Content)
	}
	injs, _ := store.List[store.Injection](ctx, db, "id", 0, "ses_id = ? AND kind = ?", "ses_r", "tool_media")
	if len(injs) != 0 {
		t.Fatalf("recalled image must not be recorded in session_injections, got %+v", injs)
	}
}
