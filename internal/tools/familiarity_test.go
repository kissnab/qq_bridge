package tools

import (
	"slices"
	"testing"

	"github.com/kissnab/claude_bridge/internal/gateway"
	review "github.com/kissnab/claude_bridge/internal/reflect"
)

func TestFamiliarityToolScope(t *testing.T) {
	s := &review.Service{}
	g := gateway.New(nil, nil, nil)
	g.Register(Reflection{Service: s})
	for _, enabled := range []bool{false, true} {
		s.Config.MemoryDisclosure.AutoEvolveEnabled = enabled
		for _, kind := range []string{"reflection_main", "reflection_self", "free_time", "private", "mention"} {
			_, tools := g.Open(gateway.OpenSpec{Kind: kind, Att: kind, Allowed: []string{"familiarity_set"}})
			g.Close(kind)
			if slices.Contains(tools, "familiarity_set") != (enabled && kind == "reflection_main") {
				t.Fatal(enabled, kind, tools)
			}
		}
	}
}
