package store

import (
	"context"
	"fmt"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Decision 是一条“做了什么决定”的记录（00 §7.1）。
type Decision struct {
	ID          string          `gorm:"column:dec_id;primaryKey"`
	At          time.Time       `gorm:"column:at;serializer:millis"`
	Module      string          `gorm:"column:module"`
	SubjectType string          `gorm:"column:subject_type"`
	SubjectID   string          `gorm:"column:subject_id"`
	Outcome     string          `gorm:"column:outcome"`
	Reason      core.ReasonCode `gorm:"column:reason_code"`
	Refs        []string        `gorm:"column:refs_json;serializer:json"`
	Detail      map[string]any  `gorm:"column:detail_json;serializer:json"`
}

func (Decision) TableName() string { return "decisions" }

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
	if d.Refs == nil {
		d.Refs = []string{}
	}
	if d.Detail == nil {
		d.Detail = map[string]any{}
	}
	return insert(t.q(ctx), &d)
}

// Decisions 按对象查询决定，供追溯和测试使用。
func (db *DB) Decisions(ctx context.Context, subjectType, subjectID string) ([]Decision, error) {
	return list[Decision](db.read(ctx), "at, dec_id", 0, "subject_type = ? AND subject_id = ?", subjectType, subjectID)
}

// DecisionsByReason 按原因码查询，供测试和状态统计使用。
func (db *DB) DecisionsByReason(ctx context.Context, reason core.ReasonCode) ([]Decision, error) {
	return list[Decision](db.read(ctx), "at, dec_id", 0, "reason_code = ?", string(reason))
}

// RecentDecisions 返回某个对象最近的决定（追溯用）。
func (db *DB) RecentDecisions(ctx context.Context, subjectType, subjectID string, limit int) ([]Decision, error) {
	return list[Decision](db.read(ctx), "at DESC, dec_id DESC", limit, "subject_type = ? AND subject_id = ?", subjectType, subjectID)
}
