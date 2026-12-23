package autonomy

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestBriefQuietAndConcurrent(t *testing.T) {
	f := setup(t, true)
	f.Config.Identity.MaintainerQQ = 777
	f.Config.Schedule.Enabled = true
	f.clock.at = time.Date(2026, 12, 20, 1, 0, 0, 0, time.FixedZone("CST", 8*3600))
	j := store.Job{Kind: core.JobDailyBrief, Payload: []byte(`"2026-12-19"`)}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.DailyStat{Day: "2026-12-19", MsgsReceived: 42, MsgsSent: 7, ImagesViewed: 5, EpisodesCreated: 3, AlertsOpened: 1})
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
	if len(rows) != 1 || rows[0].Source != "system" ||
		!strings.Contains(rows[0].Text, "昨日状态 · 2026-12-19") ||
		!strings.Contains(rows[0].Text, "收 42 条 / 发 7 条") ||
		!strings.Contains(rows[0].Text, "看图 5 张") ||
		!strings.Contains(rows[0].Text, "摘要 3 段") ||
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

func TestBriefCustomTimeAndWakeEnqueue(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "brief.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	cfg := config.Defaults()
	cfg.Identity.SelfQQ = 100
	cfg.Identity.MaintainerQQ = 777
	cfg.Autonomy.Enabled = true
	cfg.Schedule.Enabled = true
	cfg.Schedule.QuietHours = "23:30-07:30"
	cfg.Reflect.DailyBriefToMaintainer = true
	cfg.Reflect.DailyBriefTime = "09:00"

	loc := time.FixedZone("CST", 8*3600)
	c := &clock{time.Date(2026, 12, 20, 4, 5, 0, 0, loc)}
	ledger := usage.New(db, usage.DefaultConfig(), c, nil)
	s := &Service{DB: db, Config: cfg, Clock: c, Ledger: ledger, Sched: scheduler.New(db, c, nil)}
	rt := wake.NewRuntimeStore(db, cfg, nil, ledger, c, nil)
	if err := rt.Init(ctx); err != nil {
		t.Fatal(err)
	}
	s.Wake = wake.New(wake.Deps{DB: db, Clock: c, Identity: cfg.IdentityInfo(), Runtime: rt, Ledger: ledger, Active: s, OnReturnToSchedule: s.Return})

	if err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.DailyStat{Day: "2026-12-19", MsgsReceived: 100, MsgsSent: 12, WakesSucceeded: 20, EpisodesCreated: 4})
	}); err != nil {
		t.Fatal(err)
	}
	j := store.Job{Kind: core.JobDailyBrief, Payload: []byte(`"2026-12-19"`)}

	// 04:05 早于 09:00，应延期至 09:00
	var d *scheduler.DeferError
	wantAt := time.Date(2026, 12, 20, 9, 0, 0, 0, loc)
	if !errors.As(s.DailyBrief(ctx, j), &d) || !d.Until.Equal(wantAt) {
		t.Fatalf("expected defer until %v, got %v", wantAt, d)
	}

	// 到 09:00 后应发送 1 条状态卡片并入队 1 条 chat_brief 唤醒
	c.at = wantAt
	if err := s.DailyBrief(ctx, j); err != nil {
		t.Fatal(err)
	}
	outRows, err := store.List[store.Outbox](ctx, db, "", 0, "1=1")
	if err != nil || len(outRows) != 1 || !strings.Contains(outRows[0].Text, "收 100 条 / 发 12 条") {
		t.Fatalf("unexpected outbox: %+v err=%v", outRows, err)
	}
	wakes, err := store.List[store.Wake](ctx, db, "", 0, "kind = ?", wake.KindBrief.Name)
	if err != nil || len(wakes) != 1 || wakes[0].Chat != core.PrivateChat(777) || wakes[0].OriginReason != "2026-12-19" {
		t.Fatalf("unexpected brief wakes: %+v err=%v", wakes, err)
	}
}
