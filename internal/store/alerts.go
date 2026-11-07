package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Alert 是 alerts 表的一行（12 §11）。
type Alert struct {
	ID             string         `gorm:"column:alt_id;primaryKey"`
	Type           string         `gorm:"column:type"`
	DedupeKey      string         `gorm:"column:dedupe_key"`
	Level          string         `gorm:"column:level"`
	State          string         `gorm:"column:state"`
	Count          int            `gorm:"column:count"`
	FirstAt        time.Time      `gorm:"column:first_at;serializer:millis"`
	LastAt         time.Time      `gorm:"column:last_at;serializer:millis"`
	ResolvedAt     time.Time      `gorm:"column:resolved_at;serializer:millis"`
	AckedAt        time.Time      `gorm:"column:acked_at;serializer:millis"`
	LastNotifiedAt time.Time      `gorm:"column:last_notified_at;serializer:millis"`
	Detail         map[string]any `gorm:"column:detail_json;serializer:json"`
}

func (Alert) TableName() string { return "alerts" }

// OpenAlert 打开或累加一条告警（12 §3.1）。已有同键的 open 告警时只累加次数，isNew=false。
func (t *Tx) OpenAlert(ctx context.Context, typ, key, level string, detail map[string]any, now time.Time) (Alert, bool, error) {
	g := t.q(ctx)
	a, ok, err := get[Alert](g, "dedupe_key = ? AND state = ?", key, "open")
	if err != nil {
		return a, false, err
	}
	if ok {
		_, err = updateWhere[Alert](g, map[string]any{"count": a.Count + 1, "last_at": ms(now)}, "alt_id = ?", a.ID)
		a.Count++
		a.LastAt = now
		return a, false, err
	}
	if detail == nil {
		detail = map[string]any{}
	}
	a = Alert{ID: core.NewID("alt"), Type: typ, DedupeKey: key, Level: level, State: "open", Count: 1, FirstAt: now, LastAt: now, Detail: detail}
	return a, true, insert(g, &a)
}

// ResolveAlert 解决同键的 open 告警。没有时返回 ok=false。
func (t *Tx) ResolveAlert(ctx context.Context, key string, now time.Time) (Alert, bool, error) {
	g := t.q(ctx)
	a, ok, err := get[Alert](g, "dedupe_key = ? AND state = ?", key, "open")
	if err != nil || !ok {
		return a, false, err
	}
	_, err = updateWhere[Alert](g, map[string]any{"state": "resolved", "resolved_at": ms(now)}, "alt_id = ? AND state = ?", a.ID, "open")
	a.State, a.ResolvedAt = "resolved", now
	return a, true, err
}

// MarkAlertNotified 记下通知时间。
func (t *Tx) MarkAlertNotified(ctx context.Context, id string, now time.Time) error {
	_, err := updateWhere[Alert](t.q(ctx), map[string]any{"last_notified_at": ms(now)}, "alt_id = ?", id)
	return err
}

// AckAlert 让一条告警不再提醒。
func (t *Tx) AckAlert(ctx context.Context, id string, now time.Time) (bool, error) {
	n, err := updateWhere[Alert](t.q(ctx), map[string]any{"acked_at": ms(now)}, "alt_id = ? AND state = ?", id, "open")
	return n == 1, err
}

// OpenAlerts 列出未解决的告警。
func (db *DB) OpenAlerts(ctx context.Context) ([]Alert, error) {
	return list[Alert](db.read(ctx), "first_at", 0, "state = ?", "open")
}
