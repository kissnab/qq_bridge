package reflect

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestFamiliarityDisabled(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.MemoryDisclosure.PersonFamiliarity["qq:10"] = "L3"
	f.run = func(spec brain.RunSpec) bool {
		if slices.Contains(spec.Tools, "familiarity_set") || strings.Contains(string(spec.Prompt), "familiarity_set") {
			t.Fatal("开关关闭时工具可见")
		}
		if f.open.Kind == "reflection_main" {
			c := tool(t, s, f.open)
			defer finish(t, s, c)
			if s.SetFamiliarity(ctx, c, FamiliaritySetArgs{"qq:10", "L2", "调整"}) == nil {
				t.Fatal("开关关闭仍能写入")
			}
		}
		return true
	}
	check(t, s.Daily(ctx, store.Job{}))
	check(t, s.Run(ctx, "2026-12-09"))
}

func TestFamiliarityGuards(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.Identity.SelfQQ = 99
	d := &s.Config.MemoryDisclosure
	d.AutoEvolveEnabled = true
	d.LockedPeople = []string{"qq:1", "qq:2"}
	d.PersonFamiliarity["qq:1"] = "L3"
	for id := int64(10); id <= 15; id++ {
		d.PersonFamiliarity[string(core.QQPerson(id))] = "L3"
	}
	rows := []store.PersonFamiliarityState{
		{Person: "qq:1", Level: "L2"}, {Person: "qq:2", Level: "L3"}, {Person: "qq:3", Level: "L2"},
	}
	for _, row := range rows {
		put(t, s, row)
	}
	p := visibility.DisclosurePolicy(*d, rows)
	if p.PersonLevel("qq:1") != "L3" || p.PersonLevel("qq:2") != "L1" || p.PersonLevel("qq:3") != "L2" {
		t.Fatal(p)
	}
	check(t, s.Daily(ctx, store.Job{}))
	f.run = func(spec brain.RunSpec) bool {
		if f.open.Kind != "reflection_main" {
			return true
		}
		c := tool(t, s, f.open)
		defer finish(t, s, c)
		args := FamiliaritySetArgs{"qq:10", "L2", "调整"}
		for _, kind := range []string{"private", "free_time", "reflection_self"} {
			bad := c
			bad.Kind = kind
			if s.SetFamiliarity(ctx, bad, args) == nil {
				t.Fatal(kind)
			}
		}
		bad := c
		bad.Audience.Kind = "chat"
		if s.SetFamiliarity(ctx, bad, args) == nil {
			t.Fatal("错误受众")
		}
		bad = c
		bad.Wak = "other"
		if s.SetFamiliarity(ctx, bad, args) == nil {
			t.Fatal("错误批次")
		}
		for _, a := range []FamiliaritySetArgs{
			{"qq:0", "L2", "调整"}, {"qq:99", "L2", "调整"}, {"qq:10", "L4", "调整"},
			{"qq:10", "L2", "  "}, {"qq:10", "L2", strings.Repeat("字", 121)}, {"qq:10", "L3", "重复"},
			{"qq:1", "L2", "锁定降级"}, {"qq:2", "L2", "锁定升级"},
			{"qq:4", "L3", "跳升"}, {"qq:10", "L1", "跳降"},
		} {
			if s.SetFamiliarity(ctx, c, a) == nil {
				t.Fatal(a)
			}
		}
		check(t, s.SetFamiliarity(ctx, c, args))
		check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
			return f.open.RollbackToolCall(ctx, tx, c.BatID, c.ID)
		}))
		get[store.PersonFamiliarityEvent](t, s, "tc_id=? AND state='discarded'", c.ID)
		for i, id := range []int64{10, 10, 11, 12, 13, 14, 15} {
			call := tool(t, s, f.open)
			a := FamiliaritySetArgs{string(core.QQPerson(id)), "L2", "降级"}
			err := s.SetFamiliarity(ctx, call, a)
			if (err != nil) != (i == 1 || id == 15) {
				t.Fatal(a, err)
			}
			finish(t, s, call)
		}
		return true
	}
	check(t, s.Run(ctx, "2026-12-09"))
	for code, want := range map[string]int64{"FAMILIARITY_LOCKED": 2, "FAMILIARITY_STEP_LIMIT": 4, "FAMILIARITY_EVOLVED": 5} {
		n, err := store.Count[store.Decision](ctx, s.DB, "reason_code=?", code)
		if err != nil || n != want {
			t.Fatal(code, n, err)
		}
	}
}

func familiarityMessage(t *testing.T, s *Service, chat core.ChatKey, at time.Time, self bool) {
	t.Helper()
	person := core.QQPerson(12345)
	if self {
		person = core.QQPerson(99)
	}
	check(t, s.DB.Write(t.Context(), func(tx *store.Tx) error {
		_, _, err := tx.InsertMessage(t.Context(), store.Message{Chat: chat, PlatformID: core.NewID("p"),
			Sender: person, FromSelf: self, Text: "交流", ReceivedAt: at, PlatformTime: at})
		return err
	}))
}

func TestFamiliarityDailyPublishAndRetry(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	s.Config.Identity.SelfQQ = 99
	s.Config.MemoryDisclosure.AutoEvolveEnabled = true
	g := core.GroupChat(1)
	put(t, s, store.Chat{Key: g, Status: store.ChatActive})
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.Local)
	for i := range 20 {
		familiarityMessage(t, s, g, at.Add(time.Duration(i)*time.Minute), false)
	}
	familiarityMessage(t, s, g, at, true)
	put(t, s, store.Episode{EpID: "e", VerID: "v", SesID: "s", ToTime: at, Topics: []string{}, Speakers: []string{"qq:12345"}})
	put(t, s, store.EpisodeVersion{EpID: "e", VerID: "v", Chat: g, Summary: "摘要", Topics: []string{}, Speakers: []string{"qq:99", "qq:12345"}})
	check(t, s.Daily(ctx, store.Job{}))
	const day = "2026-12-09"
	published := 0
	s.OnFamiliarityPublished = func(ctx context.Context) {
		published++
		row := get[store.PersonFamiliarityState](t, s, "person='qq:12345'")
		if row.Level != "L2" || row.UpdatedDay != day || row.Reason != "相处自然" || !row.UpdatedAt.Equal(f.now) {
			t.Fatal(row)
		}
		get[store.PersonFamiliarityEvent](t, s, "bat_id=? AND state='published' AND active_days=3", row.UpdatedBat)
	}
	fail := true
	f.run = func(spec brain.RunSpec) bool {
		main := f.open.Kind == "reflection_main"
		if slices.Contains(spec.Tools, "familiarity_set") != main || strings.Contains(string(spec.Prompt), "人员熟悉度概况") != main {
			t.Fatal(f.open.Kind, spec.Tools)
		}
		if !main {
			return !fail
		}
		if !strings.Contains(string(spec.Prompt), "qq:12345 L1") || strings.Contains(string(spec.Prompt), "qq:99 L1") {
			t.Fatal(string(spec.Prompt))
		}
		args := FamiliaritySetArgs{"qq:12345", "L2", " 相处自然 "}
		if fail {
			c := tool(t, s, f.open)
			if err := s.SetFamiliarity(ctx, c, args); err == nil || !strings.Contains(err.Error(), "发言 1/3") {
				t.Fatal(err)
			}
			finish(t, s, c)
			get[store.Decision](t, s, "reason_code='FAMILIARITY_THRESHOLD_UNMET'")
			for i := 1; i <= 2; i++ {
				familiarityMessage(t, s, g, at.AddDate(0, 0, i), false)
			}
		}
		c := tool(t, s, f.open)
		check(t, s.SetFamiliarity(ctx, c, args))
		finish(t, s, c)
		get[store.PersonFamiliarityEvent](t, s, "tc_id=? AND state='staged' AND active_days=3", c.ID)
		return true
	}
	if err := s.Run(ctx, day); err == nil || published != 0 {
		t.Fatal(err, published)
	}
	get[store.PersonFamiliarityEvent](t, s, "state='discarded'")
	if n, err := store.Count[store.PersonFamiliarityState](ctx, s.DB, ""); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	fail = false
	check(t, s.Run(ctx, day))
	if published != 1 {
		t.Fatal(published)
	}
}

func TestFamiliarityL3InteractionAndSameDay(t *testing.T) {
	for _, sameDay := range []bool{false, true} {
		s, f := setup(t)
		ctx := t.Context()
		s.Config.MemoryDisclosure.AutoEvolveEnabled = true
		const day = "2026-12-09"
		last := "2026-12-08"
		if sameDay {
			last = day
		}
		put(t, s, store.PersonFamiliarityState{Person: "qq:12345", Level: "L2", UpdatedDay: last})
		g, other := core.GroupChat(1), core.GroupChat(2)
		for _, chat := range []core.ChatKey{g, other} {
			put(t, s, store.Chat{Key: chat, Status: store.ChatActive})
		}
		at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
		for i := range 7 {
			familiarityMessage(t, s, g, at.AddDate(0, 0, i), false)
		}
		familiarityMessage(t, s, g, at, true)
		familiarityMessage(t, s, other, at.AddDate(0, 0, 1), true)
		check(t, s.Daily(ctx, store.Job{}))
		f.run = func(spec brain.RunSpec) bool {
			if f.open.Kind != "reflection_main" {
				return true
			}
			c := tool(t, s, f.open)
			defer finish(t, s, c)
			args := FamiliaritySetArgs{"qq:12345", "L3", "相处已久"}
			if err := s.SetFamiliarity(ctx, c, args); err == nil || !strings.Contains(err.Error(), "互动 1/2") {
				t.Fatal(err)
			}
			familiarityMessage(t, s, g, at.AddDate(0, 0, 1), true)
			err := s.SetFamiliarity(ctx, c, args)
			if sameDay {
				if err == nil || !strings.Contains(err.Error(), "本业务日") {
					t.Fatal(err)
				}
			} else {
				check(t, err)
			}
			return true
		}
		check(t, s.Run(ctx, day))
		state := get[store.PersonFamiliarityState](t, s, "person='qq:12345'")
		if sameDay && state.Level != "L2" || !sameDay && (state.Level != "L3" || !state.UpdatedAt.Equal(f.now)) {
			t.Fatal(state)
		}
	}
}

func TestFamiliarityDayFilters(t *testing.T) {
	s, _ := setup(t)
	ctx := t.Context()
	g := core.GroupChat(1)
	put(t, s, store.Chat{Key: g, Status: store.ChatActive})
	put(t, s, store.Chat{Key: core.GroupChat(2), Status: store.ChatDisabled})
	put(t, s, store.Chat{Key: core.GroupChat(3), Status: store.ChatLeft})
	cut := time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local)
	person := core.QQPerson(12345)
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		for _, m := range []store.Message{
			{Chat: g, ReceivedAt: cut},
			{Chat: g, ReceivedAt: cut.Add(-time.Millisecond)},
			{Chat: g, ReceivedAt: cut.Add(-time.Minute), FromSelf: true, RecalledAt: cut},
			{Chat: g, ReceivedAt: cut.AddDate(0, 0, -2), RecalledAt: cut},
			{Chat: g, ReceivedAt: cut.AddDate(0, 0, -3), Kind: "command"},
			{Chat: g, ReceivedAt: cut.AddDate(0, 0, -4), Text: "   "},
			{Chat: core.GroupChat(2), ReceivedAt: cut.AddDate(0, 0, -5)},
			{Chat: core.GroupChat(3), ReceivedAt: cut.AddDate(0, 0, -6)},
			{Chat: g, ReceivedAt: cut.AddDate(0, 0, -7), FromSelf: true},
		} {
			m.PlatformID, m.Sender = core.NewID("p"), person
			if m.Text == "" {
				m.Text = "发言"
			}
			if _, _, err := tx.InsertMessage(ctx, m); err != nil {
				return err
			}
		}
		return nil
	}))
	days, err := store.CountFamiliarityDays(ctx, s.DB, []core.PersonKey{person}, cut)
	check(t, err)
	if days[person].Active != 1 || days[person].Interactive != 0 {
		t.Fatal(days)
	}
}
