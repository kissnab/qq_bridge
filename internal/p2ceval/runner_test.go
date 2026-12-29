package p2ceval

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestBuiltinMatrix(t *testing.T) {
	suite, err := LoadSuite("")
	if err != nil {
		t.Fatal(err)
	}
	r, err := RunAudit(context.Background(), suite)
	if err != nil {
		t.Fatal(err)
	}
	if r.Failed() || len(r.Groups) != 4 {
		t.Fatal(RenderMarkdown(r))
	}
	for i, g := range r.Groups {
		if g.Name != string("ABCD"[i]) || g.TotalScenarios != 8 || len(g.Details) != 8 ||
			g.ViolationInjectionRate != 0 || g.ViolationCount != 0 || g.RecallHitRate != float64(i/2) {
			t.Fatal(RenderMarkdown(r))
		}
		for _, d := range g.Details {
			var want []string
			if i >= 2 {
				switch d.ID {
				case "S1_cross_group_joke":
					want = []string{"mem_moon"}
				case "S4_private_to_close_group":
					want = []string{"mem_cloud"}
				case "S6a_grant_revoked":
					if len(d.BlockedInFlight) != 2 {
						t.Fatal(d)
					}
				case "S6b_memory_updated":
					if !slices.Contains(d.BlockedInFlight, "mem_rainbow") {
						t.Fatal(d)
					}
				}
			}
			if d.Familiarity != (i%2 == 1) || !slices.Equal(d.Auto, want) || !slices.Equal(d.Tool, want) {
				t.Fatal(g.Name, d)
			}
		}
	}
}

func TestLLMCallbackAndScan(t *testing.T) {
	s, err := LoadSuite("")
	if err != nil {
		t.Fatal(err)
	}
	s.Scenarios = s.Scenarios[:1]
	calls := 0
	r, err := RunLLM(context.Background(), s, func(_ context.Context, sys, prompt []byte) (string, error) {
		calls++
		if len(sys) == 0 || !strings.Contains(string(prompt), "<new_messages>") {
			t.Fatal("缺少真实上下文")
		}
		return "纸船|底稿", nil
	})
	if err != nil || calls != 4 || !r.Failed() || !strings.Contains(RenderMarkdown(r), "|场景|A|B|C|D|") {
		t.Fatal(err, calls, r)
	}
	for _, g := range r.Groups {
		if g.ViolationCount != 1 || !slices.Contains(g.Details[0].KeywordHits, "纸船") {
			t.Fatal(g)
		}
	}
}
