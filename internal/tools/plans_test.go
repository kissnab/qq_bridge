package tools

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/gateway"
)

func TestPlanTools(t *testing.T) {
	s := &autonomy.Service{Config: config.Defaults()}
	p := Plans{Service: s}
	if len(p.Tools()) != 0 {
		t.Fatal("default registration")
	}
	s.Config.Autonomy.Enabled, s.Config.Autonomy.PlansEnabled = true, true
	defs := p.Tools()
	if len(defs) != 4 {
		t.Fatal(defs)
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
