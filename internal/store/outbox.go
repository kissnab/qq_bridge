package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// OutState 是待发消息的状态（06 §10）。
type OutState string

const (
	OutPending   OutState = "pending"
	OutSending   OutState = "sending"
	OutSent      OutState = "sent"
	OutFailed    OutState = "failed"
	OutUnknown   OutState = "unknown"
	OutExpired   OutState = "expired"
	OutBlocked   OutState = "blocked"
	OutCancelled OutState = "cancelled"
)

// Outbox 是 outbox 表的一行（06 §9.1）。
type Outbox struct {
	ID                string          `gorm:"column:out_id;primaryKey"`
	Source            string          `gorm:"column:source"` // reply、system
	WakID             string          `gorm:"column:wak_id"`
	AttID             string          `gorm:"column:att_id"`
	BatID             string          `gorm:"column:bat_id"`
	SesID             string          `gorm:"column:ses_id"`
	Chat              core.ChatKey    `gorm:"column:chat"`
	Ordinal           int             `gorm:"column:ordinal"`
	Kind              string          `gorm:"column:kind"`
	Text              string          `gorm:"column:text"`
	QuoteSeq          int64           `gorm:"column:quote_seq;serializer:nullint"`
	State             OutState        `gorm:"column:state"`
	Reason            core.ReasonCode `gorm:"column:reason_code"`
	PlatformMessageID string          `gorm:"column:platform_message_id;serializer:nullstr"`
	RetryCount        int             `gorm:"column:retry_count"`
	NextAttemptAt     time.Time       `gorm:"column:next_attempt_at;serializer:millis"`
	PublishedAt       time.Time       `gorm:"column:published_at;serializer:millis"`
	SendStartedAt     time.Time       `gorm:"column:send_started_at;serializer:millis"`
	SentAt            time.Time       `gorm:"column:sent_at;serializer:millis"`
	ConfirmClosedAt   time.Time       `gorm:"column:confirm_closed_at;serializer:millis"`
	ExpiresAt         time.Time       `gorm:"column:expires_at;serializer:millis"`
	ResultVer         int             `gorm:"column:result_ver"`
	LongTitle         string          `gorm:"column:long_title"`
	LongMode          string          `gorm:"column:long_mode"` // image、forward
	MediaIDs          string          `gorm:"column:media_ids"` // 文转图生成的图片的 sha256，逗号分隔
	CandidateMsgSeq   int64           `gorm:"column:candidate_msg_seq"`
}

func (Outbox) TableName() string { return "outbox" }

// InsertOutbox 写入一行待发消息。
func (t *Tx) InsertOutbox(ctx context.Context, o Outbox) error {
	if o.Kind == "" {
		o.Kind = "text"
	}
	return insert(t.q(ctx), &o)
}

// GetOutbox 读取一行待发消息。
func (t *Tx) GetOutbox(ctx context.Context, id string) (Outbox, error) {
	o, ok, err := get[Outbox](t.q(ctx), "out_id = ?", id)
	if err == nil && !ok {
		err = errNotFound
	}
	return o, err
}

func (db *DB) GetOutbox(ctx context.Context, id string) (Outbox, error) {
	o, ok, err := get[Outbox](db.read(ctx), "out_id = ?", id)
	if err == nil && !ok {
		err = errNotFound
	}
	return o, err
}

func stateArgs(states []OutState) []string {
	out := make([]string, len(states))
	for i, s := range states {
		out[i] = string(s)
	}
	return out
}

// OutboxByState 列出某些状态的待发消息，按发布时间和顺序排列。
func (db *DB) OutboxByState(ctx context.Context, states ...OutState) ([]Outbox, error) {
	if len(states) == 0 {
		return nil, nil
	}
	return list[Outbox](db.read(ctx), "published_at, ordinal, out_id", 0, "state IN ?", stateArgs(states))
}

// CountOutbox 统计某些状态的待发消息数。
func (db *DB) CountOutbox(ctx context.Context, states ...OutState) (int, error) {
	n, err := count[Outbox](db.read(ctx), "state IN ?", stateArgs(states))
	return int(n), err
}

// OutboxUpdate 描述一次状态变化。From 不为空时按比较后更新：状态不是 From 就不改，返回 ok=false。
type OutboxUpdate struct {
	From              OutState
	To                OutState
	Reason            core.ReasonCode
	PlatformMessageID string
	SendStartedAt     time.Time
	SentAt            time.Time
	ConfirmClosedAt   time.Time
	NextAttemptAt     *time.Time
	IncRetry          bool
	IncResultVer      bool
}

// UpdateOutbox 改变待发消息的状态。
func (t *Tx) UpdateOutbox(ctx context.Context, id string, u OutboxUpdate) (bool, error) {
	g := t.q(ctx)
	cur, ok, err := get[Outbox](g, "out_id = ?", id)
	if err != nil || !ok {
		return false, err
	}
	if u.From != "" && cur.State != u.From {
		return false, nil
	}
	set := map[string]any{"state": string(u.To)}
	if u.Reason != "" {
		set["reason_code"] = string(u.Reason)
	}
	if u.PlatformMessageID != "" {
		set["platform_message_id"] = u.PlatformMessageID
	}
	if !u.SendStartedAt.IsZero() {
		set["send_started_at"] = ms(u.SendStartedAt)
	}
	if !u.SentAt.IsZero() {
		set["sent_at"] = ms(u.SentAt)
	}
	if !u.ConfirmClosedAt.IsZero() {
		set["confirm_closed_at"] = ms(u.ConfirmClosedAt)
	}
	if u.NextAttemptAt != nil {
		set["next_attempt_at"] = ms(*u.NextAttemptAt)
	}
	if u.IncRetry {
		set["retry_count"] = cur.RetryCount + 1
	}
	if u.IncResultVer {
		set["result_ver"] = cur.ResultVer + 1
	}
	// 比较后更新：条件中带上读到的状态（单写连接下读和写在同一个事务中，条件是第二道保护）
	n, err := updateWhere[Outbox](g, set, "out_id = ? AND state = ?", id, string(cur.State))
	return n == 1, err
}

// OutboxByPlatformID 按平台消息 ID 找待发消息。
func (t *Tx) OutboxByPlatformID(ctx context.Context, pid string) (Outbox, bool, error) {
	return get[Outbox](t.q(ctx), "platform_message_id = ?", pid)
}

// SuspectWindowStarts 返回会话中处于 sending 或 unknown 的系统消息的开始发送时间（06 §2.1 的隔离范围）。
func (t *Tx) SuspectWindowStarts(ctx context.Context, chat core.ChatKey) ([]time.Time, error) {
	rows, err := list[Outbox](t.q(ctx), "", 0, "chat = ? AND source = ? AND state IN ? AND send_started_at > 0",
		string(chat), "system", []string{string(OutSending), string(OutUnknown)})
	out := make([]time.Time, 0, len(rows))
	for _, o := range rows {
		out = append(out, o.SendStartedAt)
	}
	return out, err
}

// SentSince 返回某个时间之后发出的待发消息（重启后恢复频率计数，06 §9.3）。
func (db *DB) SentSince(ctx context.Context, since time.Time) ([]Outbox, error) {
	return list[Outbox](db.read(ctx), "sent_at", 0, "sent_at >= ?", ms(since))
}
