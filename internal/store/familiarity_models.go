package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

type PersonFamiliarityState struct {
	Person     core.PersonKey `gorm:"column:person;primaryKey"`
	Level      string         `gorm:"column:level"`
	Reason     string         `gorm:"column:reason"`
	UpdatedDay string         `gorm:"column:updated_day"`
	UpdatedBat string         `gorm:"column:updated_bat"`
	UpdatedAt  time.Time      `gorm:"column:updated_at;serializer:millis"`
}

func (PersonFamiliarityState) TableName() string { return "person_familiarity_state" }

type PersonFamiliarityEvent struct {
	EvID       string         `gorm:"column:ev_id;primaryKey"`
	BatID      string         `gorm:"column:bat_id"`
	TcID       string         `gorm:"column:tc_id"`
	Day        string         `gorm:"column:day"`
	Person     core.PersonKey `gorm:"column:person"`
	FromLevel  string         `gorm:"column:from_level"`
	ToLevel    string         `gorm:"column:to_level"`
	ActiveDays int            `gorm:"column:active_days"`
	Reason     string         `gorm:"column:reason"`
	State      string         `gorm:"column:state"`
	CreatedAt  time.Time      `gorm:"column:created_at;serializer:millis"`
}

func (PersonFamiliarityEvent) TableName() string { return "person_familiarity_events" }

type FamiliarityDays struct {
	Active, Interactive int
}

// 只读取时间和身份元数据。按 Go 本地自然日归并，避免 SQLite 时区与进程不一致。
func CountFamiliarityDays(ctx context.Context, q Querier, people []core.PersonKey, cutoff time.Time) (map[core.PersonKey]FamiliarityDays, error) {
	result := make(map[core.PersonKey]FamiliarityDays)
	if len(people) == 0 {
		return result, nil
	}
	rows, err := q.gormDB(ctx).Raw(`SELECT m.sender, m.chat, m.received_at, m.from_self
		FROM messages m JOIN chats c ON c.chat=m.chat
		WHERE c.status NOT IN ('disabled','left') AND m.received_at < ? AND m.recalled_at=0
		AND (m.from_self=1 OR (m.from_self=0 AND m.sender IN ? AND m.kind='chat' AND trim(m.text)<>''))`,
		Ms(cutoff), people).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type chatDay struct {
		chat string
		day  string
	}
	self := make(map[chatDay]bool)
	spoken := make(map[core.PersonKey]map[chatDay]bool)
	for rows.Next() {
		var person core.PersonKey
		var key chatDay
		var at int64
		var mine bool
		if err := rows.Scan(&person, &key.chat, &at, &mine); err != nil {
			return nil, err
		}
		key.day = time.UnixMilli(at).In(time.Local).Format(time.DateOnly)
		if mine {
			self[key] = true
			continue
		}
		if spoken[person] == nil {
			spoken[person] = make(map[chatDay]bool)
		}
		spoken[person][key] = true
	}
	for person, keys := range spoken {
		active, interactive := map[string]bool{}, map[string]bool{}
		for key := range keys {
			active[key.day] = true
			if self[key] {
				interactive[key.day] = true
			}
		}
		result[person] = FamiliarityDays{Active: len(active), Interactive: len(interactive)}
	}
	return result, rows.Err()
}
