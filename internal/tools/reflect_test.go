package tools

import (
	"slices"
	"testing"

	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestReflectionToolScopes(t *testing.T) {
	g := gateway.New(nil, nil, nil)
	g.Register(All(Deps{ChatKinds: wake.ChatKinds(), Memory: new(memory.Service)})...)
	g.Register(Reflection{})
	all := []string{"memory_search", "memory_save", "note_archive", "mind_write", "history_search", "note_save", "memory_grant_confirm"}
	for _, k := range []wake.Kind{wake.KindReflectionMain, wake.KindReflectionSelf, wake.KindPrivate, wake.KindMention, wake.KindFollowUp} {
		_, names := g.Open(gateway.OpenSpec{Kind: k.Name, Att: k.Name, Allowed: all})
		g.Close(k.Name)
		if k.Name == "reflection_self" || k.Name == "reflection_main" {
			if !slices.Equal(names, k.Tools) {
				t.Fatal(k.Name, names)
			}
		} else if slices.Contains(names, "mind_write") || slices.Contains(names, "note_archive") { t.Fatal(k.Name, names) }
	}
}
