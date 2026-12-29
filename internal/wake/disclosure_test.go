package wake

import "testing"

func TestHotMemoryDisclosure(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	const on = `[memory_disclosure]
familiarity_hints_enabled=true
cross_chat_shared_enabled=true
person_familiarity={"qq:123"="L3"}
chat_max_level={"qq:g:456"="L2"}
`
	var published RuntimeSnapshot
	rt.SetHooks(func(_, next RuntimeSnapshot) { published = next }, nil)
	saveHot(t, pair, "on", hotConfig+extraAPI+on, "first")
	if res := rt.Apply(f.ctx, "on", false); !res.Applied || res.RestartNeeded || len(res.ColdFields) != 0 {
		t.Fatal(res)
	}
	first := published.Config().MemoryDisclosure
	if !first.FamiliarityHintsEnabled || !first.CrossChatSharedEnabled ||
		first.PersonFamiliarity["qq:123"] != "L3" || first.ChatMaxLevel["qq:g:456"] != "L2" {
		t.Fatal(first)
	}
	saveHot(t, pair, "off", hotConfig+extraAPI, "first")
	if res := rt.Apply(f.ctx, "off", false); !res.Applied || res.RestartNeeded {
		t.Fatal(res)
	}
	next := published.Config().MemoryDisclosure
	if next.FamiliarityHintsEnabled || next.CrossChatSharedEnabled || len(next.PersonFamiliarity)+len(next.ChatMaxLevel) != 0 ||
		first.PersonFamiliarity["qq:123"] != "L3" {
		t.Fatal(first, next)
	}
}
