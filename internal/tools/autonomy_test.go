package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
)

func TestAttentionToolAccess(t *testing.T) {
	s := &autonomy.Service{Config: config.Defaults()}
	p := Autonomy{Service: s}
	defs := p.Tools()
	if len(defs) != 2 {
		t.Fatal("关闭时也应注册工具")
	}
	for _, d := range defs {
		res, err := d.Handler(context.Background(), gateway.Call{Kind: "chat_mention"})
		if d.Enabled() || err != nil || res.Reason != "ATTENTION_NOT_ALLOWED" {
			t.Fatal(d.Name, res, err)
		}
	}
	s.Config.Autonomy.Enabled, s.Config.Autonomy.AttentionEnabled = true, true
	if !defs[0].Enabled() {
		t.Fatal("开启后原工具定义仍被禁用")
	}
	for _, kind := range []string{"chat_mention","chat_follow_up","chat_plan","chat_check","reflection_main","free_time"} {
		d := defs[0]
		d.ForKind(&d, kind)
		for _, hint := range []string{"活跃度", "15–360", "15–30", "60–180", "无需重复调用"} {
			if !strings.Contains(d.Description, hint) {
				t.Fatal(kind, hint, d.Description)
			}
		}
		internal := kind == "reflection_main" || kind == "free_time"
		if !slices.Contains(d.Kinds, kind) || !json.Valid(d.InputSchema) || strings.Contains(string(d.InputSchema),"target_chat") != internal ||
			(!internal && d.MaxPerAttempt != 1) || slices.Contains(defs[1].Kinds, kind) != internal {
				t.Fatal(kind, d)
			}
	}
	for _, d := range defs {
		for _, kind := range []string{"reflection_self","chat_private"} {
			if slices.Contains(d.Kinds, kind) {
				t.Fatal(kind)
			}
			res, err := d.Handler(context.Background(), gateway.Call{Kind: kind, Chat: core.PrivateChat(1)})
			if err != nil || res.Reason != "ATTENTION_NOT_ALLOWED" {
				t.Fatal(res, err)
			}
		}
	}
}
