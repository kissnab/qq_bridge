package app

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestFreeTimeDisabledByDefault(t *testing.T) {
	e := startP1(t)
	token, names := e.a.Gateway.Open(gateway.OpenSpec{Kind: core.JobFreeTime, Att: "disabled",
		Allowed: []string{"memory_search", "note_save", "mind_write", "attention_set", "attention_list", "plan_create", "plan_update", "plan_list", "plan_cancel"}})
	if token != "" || len(names) != 0 {
		t.Fatal(names)
	}
	if n, err := store.Count[store.Job](e.ctx, e.a.DB, "kind IN ('free_time','daily_brief')"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestFreeTimeWithoutReflection(t *testing.T) {
	e := startP1With(t, func(c *config.Config) {
		c.Reflect.Enabled = false
		c.Autonomy.Enabled, c.Autonomy.FreeTimeEnabled = true, true
		c.Schedule.FreeTimeSlots = []string{"00:00"}
	}, reply("这段输出禁止外发"))
	e.waitLong(func() bool {
		n, err := store.Count[store.Batch](e.ctx, e.a.DB,
			"state='published' AND att_id IN (SELECT att_id FROM reservations WHERE scope='free_time')")
		return err == nil && n == 1
	})
	if n, err := store.Count[store.ChatState](e.ctx, e.a.DB, "processed_seq>0"); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Outbox](e.ctx, e.a.DB, "1=1"); n != 0 || err != nil ||
		len(e.fake.Calls("send_private_msg")) != 0 || len(e.fake.Calls("send_group_msg")) != 0 {
		t.Fatal(n, err)
	}
}

func TestBriefSystemDelivery(t *testing.T) {
	e := startP1With(t, func(c *config.Config) {
		c.Autonomy.Enabled = true
		c.Reflect.DailyBriefToMaintainer = true
		c.Reflect.Enabled = false
	}, reply("早安，昨天一切顺利"))
	err := e.a.DB.Write(e.ctx, func(tx *store.Tx) error {
		return store.Insert(e.ctx, tx, &store.DailyStat{Day: "2026-12-11", MsgsReceived: 99, MsgsSent: 8})
	})
	if err != nil {
		t.Fatal(err)
	}
	j := store.Job{Kind: core.JobDailyBrief, Payload: []byte(`"2026-12-11"`)}
	for range 2 {
		if err := e.a.Autonomy.DailyBrief(e.ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	e.waitLong(func() bool {
		n, err := store.Count[store.AutonomyEvent](e.ctx, e.a.DB, "event_key='brief:2026-12-11' AND state='consumed'")
		return err == nil && n == 1
	})
	e.waitLong(func() bool {
		n, err := store.Count[store.Outbox](e.ctx, e.a.DB,
			"source='reply' AND chat=? AND state='sent' AND text='早安，昨天一切顺利'",
			core.PrivateChat(maintQQ))
		return err == nil && n == 1
	})
	if n, err := store.Count[store.Outbox](e.ctx, e.a.DB,
		"source='system' AND chat=? AND state='sent' AND text LIKE '%昨日状态 · 2026-12-11%' AND text LIKE '%收 99%' AND text LIKE '%发 8%'",
		core.PrivateChat(maintQQ)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if len(e.fake.Calls("send_private_msg")) != 2 {
		t.Fatal(len(e.fake.Calls("send_private_msg")))
	}
}

func TestAutonomyHotPublication(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	pair := config.NewPair(filepath.Join(dir, "config.toml"), filepath.Join(dir, ".env"))
	base := fmt.Sprintf(`[identity]
self_qq=10001
maintainer_qq=10002
[paths]
data=%q
[onebot]
url="ws://localhost"
[brain]
claude_bin=%q
[reflect]
enabled=false
`, dir, fakeClaude)
	save := func(id, extra string) {
		t.Helper()
		lock, err := pair.Lock()
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := pair.SaveLocked(id, []byte(base+extra), []byte("ONEBOT_TOKEN=t\nCLAUDE_CODE_OAUTH_TOKEN=x\n")); err != nil {
			t.Fatal(err)
		}
	}
	save("boot", "")
	cfg, sec, id, err := pair.Load("")
	if err != nil {
		t.Fatal(err)
	}
	a, err := Build(ctx, cfg, sec, nil, WithPair(pair, id), WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer a.gwLn.Close()
	chat := core.GroupChat(groupA)
	if err := a.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, chat, core.ChatGroup, "群", time.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(ctx, chat, store.ChatActive, "test", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(id, extra string, cold ...string) {
		t.Helper()
		save(id, extra)
		res := a.Runtime.Apply(ctx, id, false)
		if !res.Applied || res.RestartNeeded != (len(cold) > 0) || !slices.Equal(res.ColdFields, cold) {
			t.Fatal(res)
		}
	}
	checkTools := func(kind string, enabled bool, names ...string) {
		t.Helper()
		token, tools := a.Gateway.Open(gateway.OpenSpec{Kind: kind, Chat: chat, Att: "probe", Allowed: names})
		defer a.Gateway.Close("probe")
		if (token != "") != enabled || enabled && !slices.Equal(tools, names) || !enabled && len(tools) != 0 {
			t.Fatal(kind, tools)
		}
	}
	checkJobs := func(enabled bool, slot, resume string) {
		t.Helper()
		for _, kind := range []string{"plan_reconcile", "floor_scan", "sleep_resume", "chat_check", "free_time"} {
			jobs, err := store.List[store.Job](ctx, a.DB, "", 0, "kind=? AND state='pending'", kind)
			if err != nil || enabled && len(jobs) != 1 || !enabled && len(jobs) != 0 {
				t.Fatal(kind, jobs, err)
			}
			if !enabled {
				continue
			}
			due := jobs[0].DueAt
			if kind == "free_time" && due.In(time.FixedZone("CST", 8*3600)).Format("15:04") != slot ||
				kind == "sleep_resume" && due.In(time.Local).Format("15:04") != resume {
				t.Fatal(kind, due)
			}
		}
	}
	check := func(enabled bool, slot, resume string) {
		t.Helper()
		if a.Autonomy.Allows(chat) != enabled || a.Autonomy.PlansEnabled() != enabled || a.Builder.AttentionEnabled(chat) != enabled {
			t.Fatal("autonomy admission")
		}
		checkTools("chat_check", enabled, "history_search")
		checkTools("chat_plan", enabled, "memory_search")
		checkTools("chat_mention", enabled, "attention_set", "plan_create")
		checkTools(core.JobFreeTime, enabled, "mind_write", "memory_search", "attention_list", "plan_list")
		checkJobs(enabled, slot, resume)
	}
	check(false, "", "")
	const on = `[autonomy]
enabled=true
attention_enabled=true
plans_enabled=true
free_time_enabled=true
check_default_interval="25m"
`
	const hours = `[schedule]
enabled=true
quiet_hours="22:00-06:00"
free_time_slots=["13:40"]
`
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				_ = a.Autonomy.Allows(chat)
				_ = a.Autonomy.PlansEnabled()
				_ = a.Runtime.Config().Schedule.Enabled
				_, _ = a.Gateway.Open(gateway.OpenSpec{Kind: core.JobFreeTime, Att: "concurrent", Allowed: []string{"plan_list"}})
				a.Gateway.Close("concurrent")
				_, _ = a.Ledger.Available(ctx, "reflection")
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	apply("enable", on+hours)
	check(true, "13:40", "06:00")
	st, ok, err := store.Get[store.AttentionState](ctx, a.DB, "chat=?", chat)
	if err != nil || !ok || st.IntervalMin != 25 {
		t.Fatal(st, err)
	}
	at := time.Date(2026, 12, 27, 23, 0, 0, 0, time.FixedZone("CST", 8*3600))
	follow := func(want bool) {
		t.Helper()
		a.Router.OnSent(ctx, chat, "out", "chat_mention", at)
		if _, ok, err := store.Get[store.FollowupState](ctx, a.DB, "chat=?", chat); err != nil || ok != want {
			t.Fatal("quiet hours", ok, err)
		}
	}
	follow(false)
	apply("edit", on+`approval_enabled=true
approval_expire_days=9
[schedule]
enabled=true
quiet_hours="00:00-08:10"
free_time_slots=["18:15"]
`, "autonomy.approval_enabled", "autonomy.approval_expire_days")
	check(true, "18:15", "08:10")
	if c := a.Runtime.Config(); c.Autonomy.ApprovalEnabled || c.Autonomy.ApprovalExpireDays != cfg.Autonomy.ApprovalExpireDays {
		t.Fatal(c.Autonomy)
	}
	follow(true)
	apply("off", "")
	check(false, "", "")
	apply("again", on+hours)
	check(true, "13:40", "06:00")
}
