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
	if len(p.Tools()) != 0 {
		t.Fatal("default registration")
	}
	s.Config.Autonomy.Enabled, s.Config.Autonomy.AttentionEnabled = true, true
	defs := p.Tools()
	if len(defs) != 2 {
		t.Fatal(defs)
	}
	for _, kind := range []string{"chat_mention","chat_follow_up","chat_plan","chat_check","reflection_main","free_time"} {
		d := defs[0]
		d.ForKind(&d, kind)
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
