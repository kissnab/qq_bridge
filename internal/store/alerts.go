package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Alert 是 alerts 表的一行（12 §11）。
type Alert struct {
	ID             string
	Type           string
	DedupeKey      string
	Level          string
	State          string
	Count          int
	FirstAt        time.Time
	LastAt         time.Time
	ResolvedAt     time.Time
	AckedAt        time.Time
	LastNotifiedAt time.Time
	Detail         map[string]any
}

const alertCols = `alt_id,type,dedupe_key,level,state,count,first_at,last_at,resolved_at,acked_at,last_notified_at,detail_json`

func scanAlert(sc interface{ Scan(...any) error }) (Alert, error) {
	var a Alert
	var fa, la, ra, aa, ln int64
	var det string
	err := sc.Scan(&a.ID, &a.Type, &a.DedupeKey, &a.Level, &a.State, &a.Count, &fa, &la, &ra, &aa, &ln, &det)
	a.FirstAt, a.LastAt, a.ResolvedAt, a.AckedAt, a.LastNotifiedAt = core.FromMillis(fa), core.FromMillis(la), core.FromMillis(ra), core.FromMillis(aa), core.FromMillis(ln)
	_ = json.Unmarshal([]byte(det), &a.Detail)
	return a, err
}

// OpenAlert 打开或累加一条告警（12 §3.1）。已有同键的 open 告警时只累加次数，isNew=false。
func (t *Tx) OpenAlert(ctx context.Context, typ, key, level string, detail map[string]any, now time.Time) (Alert, bool, error) {
	a, err := scanAlert(t.queryRow(ctx, `SELECT `+alertCols+` FROM alerts WHERE dedupe_key=? AND state='open'`, key))
	if err == nil {
		_, err = t.exec(ctx, `UPDATE alerts SET count=count+1, last_at=? WHERE alt_id=?`, core.Millis(now), a.ID)
		a.Count++
		a.LastAt = now
		return a, false, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Alert{}, false, err
	}
	det, _ := json.Marshal(detail)
	if detail == nil {
		det = []byte("{}")
	}
	a = Alert{ID: core.NewID("alt"), Type: typ, DedupeKey: key, Level: level, State: "open", Count: 1, FirstAt: now, LastAt: now, Detail: detail}
	_, err = t.exec(ctx, `INSERT INTO alerts(alt_id,type,dedupe_key,level,state,count,first_at,last_at,detail_json) VALUES(?,?,?,?,?,?,?,?,?)`,
		a.ID, typ, key, level, "open", 1, core.Millis(now), core.Millis(now), string(det))
	return a, true, err
}

// ResolveAlert 解决同键的 open 告警。没有时返回 ok=false。
func (t *Tx) ResolveAlert(ctx context.Context, key string, now time.Time) (Alert, bool, error) {
	a, err := scanAlert(t.queryRow(ctx, `SELECT `+alertCols+` FROM alerts WHERE dedupe_key=? AND state='open'`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, false, nil
	}
	if err != nil {
		return Alert{}, false, err
	}
	_, err = t.exec(ctx, `UPDATE alerts SET state='resolved', resolved_at=? WHERE alt_id=?`, core.Millis(now), a.ID)
	a.State, a.ResolvedAt = "resolved", now
	return a, true, err
}

// MarkAlertNotified 记下通知时间。
func (t *Tx) MarkAlertNotified(ctx context.Context, id string, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE alerts SET last_notified_at=? WHERE alt_id=?`, core.Millis(now), id)
	return err
}

// AckAlert 让一条告警不再提醒。
func (t *Tx) AckAlert(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := t.exec(ctx, `UPDATE alerts SET acked_at=? WHERE alt_id=? AND state='open'`, core.Millis(now), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// OpenAlerts 列出未解决的告警。
func (db *DB) OpenAlerts(ctx context.Context) ([]Alert, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+alertCols+` FROM alerts WHERE state='open' ORDER BY first_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
