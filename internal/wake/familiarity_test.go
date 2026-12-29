package wake

import "testing"

func TestHotFamiliarityEvolution(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	const on = `[memory_disclosure]
auto_evolve_enabled=true
evolve_min_days_l2=4
evolve_min_days_l3=8
locked_people=["qq:123"]
`
	saveHot(t, pair, "on", hotConfig+extraAPI+on, "first")
	if res := rt.Apply(f.ctx, "on", false); !res.Applied || res.RestartNeeded || len(res.ColdFields) != 0 {
		t.Fatal(res)
	}
	first := rt.Config().MemoryDisclosure
	if !first.AutoEvolveEnabled || first.EvolveMinDaysL2 != 4 || first.EvolveMinDaysL3 != 8 ||
		len(first.LockedPeople) != 1 || first.LockedPeople[0] != "qq:123" {
		t.Fatal(first)
	}
	saveHot(t, pair, "off", hotConfig+extraAPI, "first")
	if res := rt.Apply(f.ctx, "off", false); !res.Applied || res.RestartNeeded {
		t.Fatal(res)
	}
	next := rt.Config().MemoryDisclosure
	if next.AutoEvolveEnabled || next.EvolveMinDaysL2 != 3 || next.EvolveMinDaysL3 != 7 ||
		len(next.LockedPeople) != 0 || first.LockedPeople[0] != "qq:123" {
		t.Fatal(first, next)
	}
}
