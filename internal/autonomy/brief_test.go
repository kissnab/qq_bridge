package autonomy

import (
	"errors"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestBriefQuietAndConcurrent(t *testing.T) {
	f := setup(t, true)
	f.Config.Identity.MaintainerQQ = 777
	f.Config.Schedule.Enabled = true
	f.clock.at = time.Date(2026, 12, 20, 1, 0, 0, 0, time.FixedZone("CST", 8*3600))
	j := store.Job{Kind: core.JobDailyBrief, Payload: []byte(`"2026-12-19"`)}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.DailyStat{Day: "2026-12-19", MsgsReceived: 42, MsgsSent: 7, EpisodesCreated: 3})
	}))
	f.must(f.DailyBrief(f.ctx, j))
	f.Config.Reflect.DailyBriefToMaintainer = true
	var d *scheduler.DeferError
	if !errors.As(f.DailyBrief(f.ctx, j), &d) || !d.Until.Equal(f.clock.at.Add(390*time.Minute)) {
		t.Fatal(d)
	}
	if n, err := store.Count[store.Outbox](f.ctx, f.DB, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	f.clock.at = d.Until
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- f.DailyBrief(f.ctx, j) }()
	}
	for range cap(results) {
		f.must(<-results)
	}
	rows, err := store.List[store.Outbox](f.ctx, f.DB, "", 0, "1=1")
	f.must(err)
	if len(rows) != 1 || rows[0].Source != "system" || rows[0].Text != "42 7 0 0 0 3" ||
		rows[0].Chat != core.PrivateChat(777) || rows[0].WakID != "" || rows[0].SesID != "" {
		t.Fatal(rows)
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		ok, err := f.BeforeSend(f.ctx, tx, rows[0])
		if err != nil || !ok {
			return errors.New("简报发送前复核失败")
		}
		return f.SettleSend(f.ctx, tx, rows[0], store.OutSent)
	}))
	f.must(f.DailyBrief(f.ctx, j))
	if n, err := store.Count[store.AutonomyEvent](f.ctx, f.DB, "event_key='brief:2026-12-19' AND state='consumed'"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Outbox](f.ctx, f.DB, "1=1"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}
