package app

import (
	"testing"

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
