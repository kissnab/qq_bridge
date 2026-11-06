package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Decision 是一条“做了什么决定”的记录（00 §7.1）。
type Decision struct {
	ID          string
	At          time.Time
	Module      string
	SubjectType string
	SubjectID   string
	Outcome     string
	Reason      core.ReasonCode
	Refs        []string
	Detail      map[string]any
}

// InsertDecision 写入一条决定。原因码必须已登记（00 §7.2）。
func (t *Tx) InsertDecision(ctx context.Context, d Decision) error {
	if !core.ValidReason(d.Reason) {
		return fmt.Errorf("未登记的原因码：%s", d.Reason)
	}
	if d.ID == "" {
		d.ID = core.NewID("dec")
	}
	if d.At.IsZero() {
		d.At = time.Now()
	}
	refs, _ := json.Marshal(nonNil(d.Refs))
	det := []byte("{}")
	if d.Detail != nil {
		det, _ = json.Marshal(d.Detail)
	}
	_, err := t.exec(ctx, `INSERT INTO decisions(dec_id,at,module,subject_type,subject_id,outcome,reason_code,refs_json,detail_json)
		VALUES(?,?,?,?,?,?,?,?,?)`, d.ID, core.Millis(d.At), d.Module, d.SubjectType, d.SubjectID, d.Outcome, string(d.Reason), string(refs), string(det))
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Decisions 按对象查询决定，供追溯和测试使用。
func (db *DB) Decisions(ctx context.Context, subjectType, subjectID string) ([]Decision, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT dec_id,at,module,subject_type,subject_id,outcome,reason_code,refs_json,detail_json
		FROM decisions WHERE subject_type=? AND subject_id=? ORDER BY at, dec_id`, subjectType, subjectID)
	if err != nil {
		return nil, err
	}
	return scanDecisions(rows)
}

// DecisionsByReason 按原因码查询，供测试和状态统计使用。
func (db *DB) DecisionsByReason(ctx context.Context, reason core.ReasonCode) ([]Decision, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT dec_id,at,module,subject_type,subject_id,outcome,reason_code,refs_json,detail_json
		FROM decisions WHERE reason_code=? ORDER BY at, dec_id`, string(reason))
	if err != nil {
		return nil, err
	}
	return scanDecisions(rows)
}

func scanDecisions(rows *sql.Rows) ([]Decision, error) {
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		var at int64
		var reason, refs, det string
		if err := rows.Scan(&d.ID, &at, &d.Module, &d.SubjectType, &d.SubjectID, &d.Outcome, &reason, &refs, &det); err != nil {
			return nil, err
		}
		d.At = core.FromMillis(at)
		d.Reason = core.ReasonCode(reason)
		_ = json.Unmarshal([]byte(refs), &d.Refs)
		_ = json.Unmarshal([]byte(det), &d.Detail)
		out = append(out, d)
	}
	return out, rows.Err()
}
