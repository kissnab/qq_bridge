package tools

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	review "github.com/kissnab/claude_bridge/internal/reflect"
)

// Reflection 提供仅在复盘时注册的写工具。
type Reflection struct { Service *review.Service }

func (p Reflection) Tools() []gateway.ToolDef {
	return []gateway.ToolDef{
		{Name: "mind_write", Description: "写入当日文档。更新 self 必须注明 change_note，source_refs 可引用公开记忆编号。",
			ForKind: func(t *gateway.ToolDef, k string) {
				var schema map[string]any
				_ = json.Unmarshal(t.InputSchema, &schema)
				props := schema["properties"].(map[string]any)
				if k == "free_time" {
					t.Description = "仅可追加当日日记（diary + append）。"
					props["doc"].(map[string]any)["enum"] = []string{"diary"}
					props["op"].(map[string]any)["enum"] = []string{"append"}
				} else if k == "reflection_self" {
					props["doc"].(map[string]any)["enum"] = []string{"self"}
					props["op"].(map[string]any)["enum"] = []string{"replace"}
					schema["required"] = []string{"doc", "op", "content", "change_note"}
				} else {
					t.Description = "写入当日日记或概览，可替换或追加。"
					props["doc"].(map[string]any)["enum"] = []string{"diary", "overview"}
				}
				t.InputSchema, _ = json.Marshal(schema)
			},
			Kinds: []string{"reflection_main", "reflection_self", "free_time"}, Timeout: 10*time.Second, MaxResultTokens: 200,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"doc":{"type":"string","enum":["diary","overview","self"]},"op":{"type":"string","enum":["replace","append"]},"content":{"type":"string"},"change_note":{"type":"string"},"source_refs":{"type":"array","items":{"type":"string"}}},"required":["doc","op","content"],"additionalProperties":false}`),
			Handler: func(ctx context.Context, c gateway.Call) (gateway.Result, error) {
				var a review.MindWriteArgs
				if err := json.Unmarshal(c.Args, &a); err != nil {
					return gateway.Result{}, gateway.ArgError{Msg: "文档参数无效"}
				}
				return writeResult(c, p.Service.WriteMind(ctx, c, a))
			}},
		{Name: "familiarity_set", Description: "按实际相处感受暂存人员熟悉度调整，限未锁定人员，每次一档，理由不超过120字。",
			Enabled: p.Service.FamiliarityEnabled,
			Kinds: []string{"reflection_main"}, Timeout: 10 * time.Second, MaxPerAttempt: 8, MaxResultTokens: 300,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"person":{"type":"string"},"level":{"type":"string","enum":["L1","L2","L3"]},"reason":{"type":"string"}},"required":["person","level","reason"],"additionalProperties":false}`),
			Handler: func(ctx context.Context, c gateway.Call) (gateway.Result, error) {
				var a review.FamiliaritySetArgs
				if err := json.Unmarshal(c.Args, &a); err != nil {
					return gateway.Result{}, gateway.ArgError{Msg: "熟悉度参数无效"}
				}
				return writeResult(c, p.Service.SetFamiliarity(ctx, c, a))
			}},
		{Name: "note_archive", Description: "归档已处理的便签", Kinds: []string{"reflection_main"}, Timeout: 10*time.Second, MaxResultTokens: 200,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"note_id":{"type":"string"}},"required":["note_id"],"additionalProperties":false}`),
			Handler: func(ctx context.Context, c gateway.Call) (gateway.Result, error) {
				var a struct { ID string `json:"note_id"` }
				if err := json.Unmarshal(c.Args, &a); err != nil || a.ID == "" {
					return gateway.Result{}, gateway.ArgError{Msg: "需要 note_id"}
				}
				return writeResult(c, p.Service.Archive(ctx, c, a.ID))
			}},
	}
}

func writeResult(c gateway.Call, err error) (gateway.Result, error) {
	if errors.Is(err, review.ErrPrivate) {
		return gateway.Result{IsError: true, Reason: "SELF_DOC_PRIVATE_SOURCE_FORBIDDEN", Items: []gateway.Item{{Control: gateway.CtlPrivateSource}}}, nil
	}
	if errors.Is(err, memory.ErrWriteFenced) {
		return gateway.Result{IsError: true, Reason: "TOOL_WRITE_FENCED", Items: []gateway.Item{{Control: gateway.CtlWriteNotAllowed}}}, nil
	}
	if err != nil {
		return gateway.Result{}, err
	}
	return gateway.Result{Items: []gateway.Item{{Text: "已暂存", Sources: []string{c.ID}}}}, nil
}
