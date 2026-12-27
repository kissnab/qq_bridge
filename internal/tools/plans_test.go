package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/gateway"
)

func TestPlanTools(t *testing.T) {
	s := &autonomy.Service{Config: config.Defaults()}
	p := Plans{Service: s}
	defs := p.Tools()
	if len(defs) != 4 {
		t.Fatal("关闭时也应注册工具")
	}
	for _, d := range defs {
		res, err := d.Handler(context.Background(), gateway.Call{Kind: "chat_mention"})
		if d.Enabled() || err != nil || res.Reason != "PLAN_TARGET_FORBIDDEN" {
			t.Fatal(d.Name, res, err)
		}
	}
	s.Config.Autonomy.Enabled, s.Config.Autonomy.PlansEnabled = true, true
	if !defs[0].Enabled() {
		t.Fatal("开启后原工具定义仍被禁用")
	}
	for _, hint := range []string{"target_chat", "当前会话", "明确约定", "due_at", "RFC3339", "2026-12-27T20:00:00+08:00"} {
		if !strings.Contains(defs[0].Description, hint) {
			t.Fatal(hint, defs[0].Description)
		}
	}
	for _, d := range defs {
		maxCalls := 3
		if d.Name == "plan_list" {
			maxCalls = 4
		}
		if d.MaxPerAttempt != maxCalls || !json.Valid(d.InputSchema) {
			t.Fatal(d)
		}
		for _, kind := range []string{"reflection_self", "replay", "unknown"} {
			res, err := d.Handler(context.Background(), gateway.Call{Kind: kind})
			if slices.Contains(d.Kinds, kind) || err != nil || res.Reason != "PLAN_TARGET_FORBIDDEN" {
				t.Fatal(kind, res, err)
			}
		}
	}
}
