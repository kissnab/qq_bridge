package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// ChatStatus 是会话的准入状态（01 §5.2）。
type ChatStatus string

const (
	ChatPending  ChatStatus = "pending"
	ChatActive   ChatStatus = "active"
	ChatDisabled ChatStatus = "disabled"
	ChatLeft     ChatStatus = "left"
)

// Chat 是 chats 表的一行。
type Chat struct {
	Key         core.ChatKey
	Type        core.ChatType
	DisplayName string
	Status      ChatStatus
	StatusBy    string
	StatusAt    time.Time
	Epoch       int64
	FirstSeenAt time.Time
}

const chatCols = `chat,type,display_name,status,status_by,status_at,status_epoch,first_seen_at`

func scanChat(sc interface{ Scan(...any) error }) (Chat, error) {
	var c Chat
	var key, typ, st string
	var sa, fs int64
	err := sc.Scan(&key, &typ, &c.DisplayName, &st, &c.StatusBy, &sa, &c.Epoch, &fs)
	c.Key, c.Type, c.Status = core.ChatKey(key), core.ChatType(typ), ChatStatus(st)
	c.StatusAt, c.FirstSeenAt = core.FromMillis(sa), core.FromMillis(fs)
	return c, err
}

// GetChat 读取会话；不存在时 ok=false。
func (t *Tx) GetChat(ctx context.Context, k core.ChatKey) (Chat, bool, error) {
	c, err := scanChat(t.queryRow(ctx, `SELECT `+chatCols+` FROM chats WHERE chat=?`, string(k)))
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, false, nil
	}
	return c, err == nil, err
}

// GetChat 在读连接上读取会话。
func (db *DB) GetChat(ctx context.Context, k core.ChatKey) (Chat, bool, error) {
	c, err := scanChat(db.r.QueryRowContext(ctx, `SELECT `+chatCols+` FROM chats WHERE chat=?`, string(k)))
	if errors.Is(err, sql.ErrNoRows) {
		return Chat{}, false, nil
	}
	return c, err == nil, err
}

// EnsureChat 第一次见到的会话建为 pending（01 §5.2）；已存在时只更新显示名。
func (t *Tx) EnsureChat(ctx context.Context, k core.ChatKey, typ core.ChatType, name string, now time.Time) (Chat, error) {
	_, err := t.exec(ctx, `INSERT INTO chats(chat,type,display_name,status,status_at,first_seen_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(chat) DO UPDATE SET display_name=CASE WHEN excluded.display_name<>'' THEN excluded.display_name ELSE chats.display_name END`,
		string(k), string(typ), name, string(ChatPending), core.Millis(now), core.Millis(now))
	if err != nil {
		return Chat{}, err
	}
	c, _, err := t.GetChat(ctx, k)
	return c, err
}

// SetChatStatus 改变会话状态：代次加一；变为 active 时开始一个准入区间，离开 active 时结束当前区间（01 §5.2）。
// 返回改变前的状态。
func (t *Tx) SetChatStatus(ctx context.Context, k core.ChatKey, st ChatStatus, by string, now time.Time) (ChatStatus, Chat, error) {
	c, ok, err := t.GetChat(ctx, k)
	if err != nil {
		return "", Chat{}, err
	}
	if !ok {
		return "", Chat{}, errors.New("会话不存在：" + string(k))
	}
	prev := c.Status
	if prev == st {
		return prev, c, nil
	}
	ms := core.Millis(now)
	if _, err := t.exec(ctx, `UPDATE chats SET status=?, status_by=?, status_at=?, status_epoch=status_epoch+1 WHERE chat=?`,
		string(st), by, ms, string(k)); err != nil {
		return "", Chat{}, err
	}
	if prev == ChatActive {
		if _, err := t.exec(ctx, `UPDATE chat_admissions SET to_time=? WHERE chat=? AND to_time IS NULL`, ms, string(k)); err != nil {
			return "", Chat{}, err
		}
	}
	if st == ChatActive {
		if _, err := t.exec(ctx, `INSERT INTO chat_admissions(chat,from_time,epoch) VALUES(?,?,?)`, string(k), ms, c.Epoch+1); err != nil {
			return "", Chat{}, err
		}
		// 已核对位置设为准入时间（01 §6.1）：准入之前和停用期间都不补齐
		if _, err := t.exec(ctx, `INSERT INTO chat_sync(chat,verified_time) VALUES(?,?)
			ON CONFLICT(chat) DO UPDATE SET verified_time=excluded.verified_time, verified_platform_id=''`, string(k), ms); err != nil {
			return "", Chat{}, err
		}
	}
	c2, _, err := t.GetChat(ctx, k)
	return prev, c2, err
}

// InAdmission 判断某个平台时间是否落在会话的某个准入区间内（01 §5.2）。
func (t *Tx) InAdmission(ctx context.Context, k core.ChatKey, platformTime time.Time) (bool, error) {
	var n int
	ms := core.Millis(platformTime)
	err := t.queryRow(ctx, `SELECT COUNT(*) FROM chat_admissions WHERE chat=? AND from_time<=? AND (to_time IS NULL OR to_time>?)`,
		string(k), ms, ms).Scan(&n)
	return n > 0, err
}

// ListChats 列出会话，status 为空时列出全部。
func (db *DB) ListChats(ctx context.Context, status ChatStatus) ([]Chat, error) {
	q := `SELECT ` + chatCols + ` FROM chats`
	var args []any
	if status != "" {
		q += ` WHERE status=?`
		args = append(args, string(status))
	}
	q += ` ORDER BY first_seen_at, chat`
	rows, err := db.r.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SyncState 是 chat_sync 的一行。
type SyncState struct {
	Chat               core.ChatKey
	VerifiedTime       time.Time
	VerifiedPlatformID string
	LastBackfillAt     time.Time
	LastResult         string
	ResyncDueAt        time.Time
}

// GetSync 读取补齐进度。
func (t *Tx) GetSync(ctx context.Context, k core.ChatKey) (SyncState, bool, error) {
	var s SyncState
	var vt, lb, rd int64
	err := t.queryRow(ctx, `SELECT verified_time,verified_platform_id,last_backfill_at,last_result,resync_due_at FROM chat_sync WHERE chat=?`,
		string(k)).Scan(&vt, &s.VerifiedPlatformID, &lb, &s.LastResult, &rd)
	if errors.Is(err, sql.ErrNoRows) {
		return s, false, nil
	}
	s.Chat, s.VerifiedTime, s.LastBackfillAt, s.ResyncDueAt = k, core.FromMillis(vt), core.FromMillis(lb), core.FromMillis(rd)
	return s, err == nil, err
}

// AdvanceSync 把已核对位置前移（只在补齐完成时调用，01 §6.2）。
func (t *Tx) AdvanceSync(ctx context.Context, k core.ChatKey, to time.Time, platformID, result string, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE chat_sync SET verified_time=MAX(verified_time,?), verified_platform_id=?, last_backfill_at=?, last_result=?,
		resync_due_at=CASE WHEN resync_due_at<=? THEN 0 ELSE resync_due_at END WHERE chat=?`,
		core.Millis(to), platformID, core.Millis(now), result, core.Millis(now), string(k))
	return err
}

// MarkSyncResult 只记下补齐结果，不前移位置（中途失败，01 §6.2 第 6 步）。
func (t *Tx) MarkSyncResult(ctx context.Context, k core.ChatKey, result string, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE chat_sync SET last_backfill_at=?, last_result=? WHERE chat=?`, core.Millis(now), result, string(k))
	return err
}

// RewindSync 把已核对位置退回到某个平台时间之前，并安排单独补齐（写库失败，01 §6.1）。
func (t *Tx) RewindSync(ctx context.Context, k core.ChatKey, before time.Time, due time.Time) error {
	_, err := t.exec(ctx, `UPDATE chat_sync SET verified_time=MIN(verified_time,?), verified_platform_id='', resync_due_at=? WHERE chat=?`,
		core.Millis(before)-1, core.Millis(due), string(k))
	return err
}

// DueResyncs 返回到期需要单独补齐的会话。
func (db *DB) DueResyncs(ctx context.Context, now time.Time) ([]core.ChatKey, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT chat FROM chat_sync WHERE resync_due_at>0 AND resync_due_at<=?`, core.Millis(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.ChatKey
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, core.ChatKey(s))
	}
	return out, rows.Err()
}

// InsertGap 记一条缺口（01 §6.2 第 5 步）。
func (t *Tx) InsertGap(ctx context.Context, k core.ChatKey, from, to time.Time, reason core.ReasonCode, now time.Time) error {
	_, err := t.exec(ctx, `INSERT INTO chat_gaps(chat,from_time,to_time,reason_code,detected_at) VALUES(?,?,?,?,?)`,
		string(k), core.Millis(from), core.Millis(to), string(reason), core.Millis(now))
	return err
}

// Gap 是一条缺口。
type Gap struct {
	Chat     core.ChatKey
	From, To time.Time
	Reason   core.ReasonCode
}

// Gaps 返回会话的缺口。
func (db *DB) Gaps(ctx context.Context, k core.ChatKey) ([]Gap, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT from_time,to_time,reason_code FROM chat_gaps WHERE chat=? ORDER BY id`, string(k))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Gap
	for rows.Next() {
		var f, to int64
		var r string
		if err := rows.Scan(&f, &to, &r); err != nil {
			return nil, err
		}
		out = append(out, Gap{k, core.FromMillis(f), core.FromMillis(to), core.ReasonCode(r)})
	}
	return out, rows.Err()
}

// SetChannelState 写入通道状态（01 §9.8）。
func (t *Tx) SetChannelState(ctx context.Context, state string, since time.Time, reason string, online bool) error {
	if _, err := t.exec(ctx, `INSERT INTO channel_state(id,state,since,reason) VALUES(1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET state=excluded.state, since=excluded.since, reason=excluded.reason`,
		state, core.Millis(since), reason); err != nil {
		return err
	}
	if online {
		_, err := t.exec(ctx, `UPDATE channel_state SET last_online_at=? WHERE id=1`, core.Millis(since))
		return err
	}
	return nil
}

// ChannelState 读取通道状态。
func (db *DB) ChannelState(ctx context.Context) (state string, since time.Time, reason string, err error) {
	var s int64
	err = db.r.QueryRowContext(ctx, `SELECT state,since,reason FROM channel_state WHERE id=1`).Scan(&state, &s, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "connecting", time.Time{}, "", nil
	}
	return state, core.FromMillis(s), reason, err
}

// TouchPerson 更新人员的昵称和最近一次看到的时间（01 §9.4）。
func (t *Tx) TouchPerson(ctx context.Context, p core.PersonKey, nickname string, friend *bool, now time.Time) error {
	f := 0
	if friend != nil && *friend {
		f = 1
	}
	_, err := t.exec(ctx, `INSERT INTO people(person,latest_nickname,is_friend,first_seen_at,last_seen_at) VALUES(?,?,?,?,?)
		ON CONFLICT(person) DO UPDATE SET latest_nickname=CASE WHEN excluded.latest_nickname<>'' THEN excluded.latest_nickname ELSE people.latest_nickname END,
		last_seen_at=excluded.last_seen_at`+map[bool]string{true: `, is_friend=excluded.is_friend`, false: ``}[friend != nil],
		string(p), nickname, f, core.Millis(now), core.Millis(now))
	return err
}

// RawEvent 是一条原始事件（01 §9.1）。
type RawEvent struct {
	ID         string
	PostType   string
	DetailType string
	Chat       core.ChatKey
	DedupeKey  string
	Payload    []byte
	ReceivedAt time.Time
}

// InsertRaw 写入原始事件。去重键重复时返回 inserted=false，不报错。
func (t *Tx) InsertRaw(ctx context.Context, e RawEvent) (inserted bool, err error) {
	res, err := t.exec(ctx, `INSERT INTO raw_events(raw_id,post_type,detail_type,chat,dedupe_key,payload_json,received_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(dedupe_key) DO NOTHING`, e.ID, e.PostType, e.DetailType, string(e.Chat), e.DedupeKey, string(e.Payload), core.Millis(e.ReceivedAt))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RawIDByDedupe 返回去重键对应的原始事件 ID。
func (t *Tx) RawIDByDedupe(ctx context.Context, key string) (string, error) {
	var id string
	err := t.queryRow(ctx, `SELECT raw_id FROM raw_events WHERE dedupe_key=?`, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Rejected 是一条没准入的事件：只有编号和原因，没有正文（01 §9.2）。
type Rejected struct {
	Chat       core.ChatKey
	PostType   string
	DetailType string
	Reason     core.ReasonCode
	Size       int
	At         time.Time
}

// InsertRejected 按（会话、类型、原因、分钟）合并计数。
func (db *DB) InsertRejected(ctx context.Context, r Rejected) error {
	return db.Write(ctx, func(t *Tx) error { return t.InsertRejected(ctx, r) })
}

func (t *Tx) InsertRejected(ctx context.Context, r Rejected) error {
	ms := core.Millis(r.At)
	_, err := t.exec(ctx, `INSERT INTO rejected_events(chat,post_type,detail_type,reason_code,minute,count,first_at,last_at,size) VALUES(?,?,?,?,?,1,?,?,?)
		ON CONFLICT(chat,post_type,detail_type,reason_code,minute) DO UPDATE SET count=count+1, last_at=excluded.last_at`,
		string(r.Chat), r.PostType, r.DetailType, string(r.Reason), ms/60000, ms, ms, r.Size)
	return err
}

// RejectedCount 返回某个会话、某个原因的计数，供测试和状态使用。
func (db *DB) RejectedCount(ctx context.Context, k core.ChatKey, reason core.ReasonCode) (int, error) {
	var n sql.NullInt64
	err := db.r.QueryRowContext(ctx, `SELECT SUM(count) FROM rejected_events WHERE chat=? AND reason_code=?`, string(k), string(reason)).Scan(&n)
	return int(n.Int64), err
}

// CountRaw 返回某个会话的原始事件数（测试用）。
func (db *DB) CountRaw(ctx context.Context, k core.ChatKey) (int, error) {
	var n int
	err := db.r.QueryRowContext(ctx, `SELECT COUNT(*) FROM raw_events WHERE chat=?`, string(k)).Scan(&n)
	return n, err
}
