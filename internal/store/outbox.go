package store

import (
	"context"
	"database/sql"
	"errors"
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
	ID                string
	Source            string // reply、system
	Chat              core.ChatKey
	Ordinal           int
	Kind              string
	Text              string
	State             OutState
	Reason            core.ReasonCode
	PlatformMessageID string
	RetryCount        int
	NextAttemptAt     time.Time
	PublishedAt       time.Time
	SendStartedAt     time.Time
	SentAt            time.Time
	ConfirmClosedAt   time.Time
	ExpiresAt         time.Time
	ResultVer         int
}

const outCols = `out_id,source,chat,ordinal,kind,text,state,reason_code,COALESCE(platform_message_id,''),retry_count,next_attempt_at,
	published_at,send_started_at,sent_at,confirm_closed_at,expires_at,result_ver`

func scanOut(sc interface{ Scan(...any) error }) (Outbox, error) {
	var o Outbox
	var chat, st, rc string
	var na, pa, ss, sa, cc, ea int64
	err := sc.Scan(&o.ID, &o.Source, &chat, &o.Ordinal, &o.Kind, &o.Text, &st, &rc, &o.PlatformMessageID, &o.RetryCount, &na, &pa, &ss, &sa, &cc, &ea, &o.ResultVer)
	o.Chat, o.State, o.Reason = core.ChatKey(chat), OutState(st), core.ReasonCode(rc)
	o.NextAttemptAt, o.PublishedAt, o.SendStartedAt, o.SentAt = core.FromMillis(na), core.FromMillis(pa), core.FromMillis(ss), core.FromMillis(sa)
	o.ConfirmClosedAt, o.ExpiresAt = core.FromMillis(cc), core.FromMillis(ea)
	return o, err
}

// InsertOutbox 写入一行待发消息。
func (t *Tx) InsertOutbox(ctx context.Context, o Outbox) error {
	_, err := t.exec(ctx, `INSERT INTO outbox(out_id,source,chat,ordinal,kind,text,state,published_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		o.ID, o.Source, string(o.Chat), o.Ordinal, o.Kind, o.Text, string(o.State), core.Millis(o.PublishedAt), core.Millis(o.ExpiresAt))
	return err
}

// GetOutbox 读取一行待发消息。
func (t *Tx) GetOutbox(ctx context.Context, id string) (Outbox, error) {
	return scanOut(t.queryRow(ctx, `SELECT `+outCols+` FROM outbox WHERE out_id=?`, id))
}

func (db *DB) GetOutbox(ctx context.Context, id string) (Outbox, error) {
	return scanOut(db.r.QueryRowContext(ctx, `SELECT `+outCols+` FROM outbox WHERE out_id=?`, id))
}

// OutboxByState 列出某些状态的待发消息，按发布时间和顺序排列。
func (db *DB) OutboxByState(ctx context.Context, states ...OutState) ([]Outbox, error) {
	if len(states) == 0 {
		return nil, nil
	}
	q := `SELECT ` + outCols + ` FROM outbox WHERE state IN (?` + repeat(",?", len(states)-1) + `) ORDER BY published_at, ordinal, out_id`
	args := make([]any, len(states))
	for i, s := range states {
		args[i] = string(s)
	}
	rows, err := db.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		o, err := scanOut(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func repeat(s string, n int) string {
	out := ""
	for i := 0; i < n; i++ {
		out += s
	}
	return out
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
	q := `UPDATE outbox SET state=?`
	args := []any{string(u.To)}
	if u.Reason != "" {
		q += `, reason_code=?`
		args = append(args, string(u.Reason))
	}
	if u.PlatformMessageID != "" {
		q += `, platform_message_id=?`
		args = append(args, u.PlatformMessageID)
	}
	if !u.SendStartedAt.IsZero() {
		q += `, send_started_at=?`
		args = append(args, core.Millis(u.SendStartedAt))
	}
	if !u.SentAt.IsZero() {
		q += `, sent_at=?`
		args = append(args, core.Millis(u.SentAt))
	}
	if !u.ConfirmClosedAt.IsZero() {
		q += `, confirm_closed_at=?`
		args = append(args, core.Millis(u.ConfirmClosedAt))
	}
	if u.NextAttemptAt != nil {
		q += `, next_attempt_at=?`
		args = append(args, core.Millis(*u.NextAttemptAt))
	}
	if u.IncRetry {
		q += `, retry_count=retry_count+1`
	}
	if u.IncResultVer {
		q += `, result_ver=result_ver+1`
	}
	q += ` WHERE out_id=?`
	args = append(args, id)
	if u.From != "" {
		q += ` AND state=?`
		args = append(args, string(u.From))
	}
	res, err := t.exec(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// OutboxByPlatformID 按平台消息 ID 找待发消息。
func (t *Tx) OutboxByPlatformID(ctx context.Context, pid string) (Outbox, bool, error) {
	o, err := scanOut(t.queryRow(ctx, `SELECT `+outCols+` FROM outbox WHERE platform_message_id=?`, pid))
	if errors.Is(err, sql.ErrNoRows) {
		return Outbox{}, false, nil
	}
	return o, err == nil, err
}

// SuspectWindowStarts 返回会话中处于 sending 或 unknown 的系统消息的开始发送时间（06 §2.1 的隔离范围）。
func (t *Tx) SuspectWindowStarts(ctx context.Context, chat core.ChatKey) ([]time.Time, error) {
	rows, err := t.query(ctx, `SELECT send_started_at FROM outbox WHERE chat=? AND source='system' AND state IN ('sending','unknown') AND send_started_at>0`, string(chat))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var ms int64
		if err := rows.Scan(&ms); err != nil {
			return nil, err
		}
		out = append(out, core.FromMillis(ms))
	}
	return out, rows.Err()
}

// SentSince 返回某个时间之后发出的待发消息的发出时间（重启后恢复频率计数，06 §9.3）。
func (db *DB) SentSince(ctx context.Context, since time.Time) ([]Outbox, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+outCols+` FROM outbox WHERE sent_at>=? ORDER BY sent_at`, core.Millis(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Outbox
	for rows.Next() {
		o, err := scanOut(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CountOutbox 统计某些状态的待发消息数。
func (db *DB) CountOutbox(ctx context.Context, states ...OutState) (int, error) {
	outs, err := db.OutboxByState(ctx, states...)
	return len(outs), err
}
