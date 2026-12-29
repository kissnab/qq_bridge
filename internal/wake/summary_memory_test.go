package wake

import "testing"

func TestSummaryMemoryHotPublication(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	saveHot(t, pair, "on", hotConfig+extraAPI+"[reflect]\nsummary_extract_memories=true\n", "first")
	if res := rt.Apply(f.ctx, "on", false); !res.Applied || res.RestartNeeded || !rt.Config().Reflect.SummaryExtractMemories {
		t.Fatal(res)
	}
	base := rt.Config().Reflect.MinEpisodeMsgs
	saveHot(t, pair, "cold", hotConfig+extraAPI+"[reflect]\nsummary_extract_memories=false\nmin_episode_msgs=7\n", "first")
	res := rt.Apply(f.ctx, "cold", false)
	got := rt.Config().Reflect
	if !res.Applied || !res.RestartNeeded || len(res.ColdFields) != 1 || res.ColdFields[0] != "reflect" ||
		got.SummaryExtractMemories || got.MinEpisodeMsgs != base {
		t.Fatal(res, got)
	}
}
