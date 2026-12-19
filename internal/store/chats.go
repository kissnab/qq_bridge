package store

import (
	"context"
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

// Chat 是 chats 表的一行（01 §9.3）。
type Chat struct {
	ChatEpoch   int64         `gorm:"column:chat_epoch;default:1"`
	Key         core.ChatKey  `gorm:"column:chat;primaryKey"`
	Type        core.ChatType `gorm:"column:type"`
	DisplayName string        `gorm:"column:display_name"`
	Status      ChatStatus    `gorm:"column:status"`
	StatusBy    string        `gorm:"column:status_by"`
	StatusAt    time.Time     `gorm:"column:status_at;serializer:millis"`
	Epoch       int64         `gorm:"column:status_epoch"`
	FirstSeenAt time.Time     `gorm:"column:first_seen_at;serializer:millis"`
}

func (Chat) TableName() string { return "chats" }

// ChatAdmission 是一个准入区间（01 §5.2、§9.7）。To 为零值表示仍在准入。
type ChatAdmission struct {
	ID    int64        `gorm:"column:id;primaryKey;autoIncrement"`
	Chat  core.ChatKey `gorm:"column:chat"`
	From  time.Time    `gorm:"column:from_time;serializer:millis"`
	To    int64        `gorm:"column:to_time;serializer:nullint"` // 毫秒；0 存 NULL
	Epoch int64        `gorm:"column:epoch"`
}

func (ChatAdmission) TableName() string { return "chat_admissions" }

// SyncState 是补齐进度（01 §9.7）。
type SyncState struct {
	Chat               core.ChatKey `gorm:"column:chat;primaryKey"`
	VerifiedTime       time.Time    `gorm:"column:verified_time;serializer:millis"`
	VerifiedPlatformID string       `gorm:"column:verified_platform_id"`
	LastBackfillAt     time.Time    `gorm:"column:last_backfill_at;serializer:millis"`
	LastResult         string       `gorm:"column:last_result"`
	ResyncDueAt        time.Time    `gorm:"column:resync_due_at;serializer:millis"`
}

func (SyncState) TableName() string { return "chat_sync" }

// Gap 是一条缺口（01 §6.2 第 5 步）。
type Gap struct {
	ID         int64           `gorm:"column:id;primaryKey;autoIncrement"`
	Chat       core.ChatKey    `gorm:"column:chat"`
	From       time.Time       `gorm:"column:from_time;serializer:millis"`
	To         time.Time       `gorm:"column:to_time;serializer:millis"`
	Reason     core.ReasonCode `gorm:"column:reason_code"`
	DetectedAt time.Time       `gorm:"column:detected_at;serializer:millis"`
}

func (Gap) TableName() string { return "chat_gaps" }

// ChannelStateRow 是通道状态（01 §9.8），只有一行。
type ChannelStateRow struct {
	ID           int       `gorm:"column:id;primaryKey"`
	State        string    `gorm:"column:state"`
	Since        time.Time `gorm:"column:since;serializer:millis"`
	LastFrameAt  time.Time `gorm:"column:last_frame_at;serializer:millis"`
	LastOnlineAt time.Time `gorm:"column:last_online_at;serializer:millis"`
	Reason       string    `gorm:"column:reason"`
}

func (ChannelStateRow) TableName() string { return "channel_state" }

// Person 是 people 表的一行（01 §9.4）。没有“是否维护者”的字段。
type Person struct {
	Key            core.PersonKey `gorm:"column:person;primaryKey"`
	LatestNickname string         `gorm:"column:latest_nickname"`
	IsFriend       bool           `gorm:"column:is_friend"`
	FirstSeenAt    time.Time      `gorm:"column:first_seen_at;serializer:millis"`
	LastSeenAt     time.Time      `gorm:"column:last_seen_at;serializer:millis"`
}

func (Person) TableName() string { return "people" }

// RawEvent 是一条原始事件（01 §9.1）。
type RawEvent struct {
	ID         string       `gorm:"column:raw_id;primaryKey"`
	PostType   string       `gorm:"column:post_type"`
	DetailType string       `gorm:"column:detail_type"`
	Chat       core.ChatKey `gorm:"column:chat"`
	DedupeKey  string       `gorm:"column:dedupe_key"`
	Payload    string       `gorm:"column:payload_json"`
	ReceivedAt time.Time    `gorm:"column:received_at;serializer:millis"`
}

func (RawEvent) TableName() string { return "raw_events" }

// RejectedRow 是 rejected_events 的一行：没有正文、名字和媒体字段（01 §9.2）。
type RejectedRow struct {
	ID         int64           `gorm:"column:id;primaryKey;autoIncrement"`
	Chat       core.ChatKey    `gorm:"column:chat"`
	PostType   string          `gorm:"column:post_type"`
	DetailType string          `gorm:"column:detail_type"`
	Reason     core.ReasonCode `gorm:"column:reason_code"`
	Minute     int64           `gorm:"column:minute"`
	Count      int             `gorm:"column:count"`
	FirstAt    time.Time       `gorm:"column:first_at;serializer:millis"`
	LastAt     time.Time       `gorm:"column:last_at;serializer:millis"`
	Size       int             `gorm:"column:size"`
}

func (RejectedRow) TableName() string { return "rejected_events" }

// GetChat 读取会话；不存在时 ok=false。
func (t *Tx) GetChat(ctx context.Context, k core.ChatKey) (Chat, bool, error) {
	return get[Chat](t.q(ctx), "chat = ?", string(k))
}

// GetChat 在读连接上读取会话。
func (db *DB) GetChat(ctx context.Context, k core.ChatKey) (Chat, bool, error) {
	return get[Chat](db.read(ctx), "chat = ?", string(k))
}

// EnsureChat 第一次见到的会话建为 pending（01 §5.2）；已存在时只在有新名字时更新显示名。
func (t *Tx) EnsureChat(ctx context.Context, k core.ChatKey, typ core.ChatType, name string, now time.Time) (Chat, error) {
	c, ok, err := t.GetChat(ctx, k)
	if err != nil {
		return c, err
	}
	if !ok {
		c = Chat{ChatEpoch: 1, Key: k, Type: typ, DisplayName: name, Status: ChatPending, StatusAt: now, FirstSeenAt: now}
		return c, insert(t.q(ctx), &c)
	}
	if name != "" && name != c.DisplayName {
		if _, err := updateWhere[Chat](t.q(ctx), map[string]any{"display_name": name}, "chat = ?", string(k)); err != nil {
			return c, err
		}
		c.DisplayName = name
	}
	return c, nil
}

// SetChatStatus 改变会话状态：代次加一；变为 active 时开始一个准入区间，离开 active 时结束当前区间（01 §5.2）。
// 返回改变前的状态和改变后的会话。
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
	g := t.q(ctx)
	if _, err := updateWhere[Chat](g, map[string]any{"status": string(st), "status_by": by, "status_at": ms(now), "status_epoch": c.Epoch + 1, "chat_epoch": c.ChatEpoch + 1},
		"chat = ?", string(k)); err != nil {
		return "", Chat{}, err
	}
	if prev == ChatActive {
		if _, err := updateWhere[ChatAdmission](g, map[string]any{"to_time": ms(now)}, "chat = ? AND to_time IS NULL", string(k)); err != nil {
			return "", Chat{}, err
		}
	}
	if st == ChatActive {
		if err := insert(g, &ChatAdmission{Chat: k, From: now, Epoch: c.Epoch + 1}); err != nil {
			return "", Chat{}, err
		}
		// 已核对位置设为准入时间（01 §6.1）：准入之前和停用期间都不补齐
		s, ok, err := get[SyncState](g, "chat = ?", string(k))
		if err != nil {
			return "", Chat{}, err
		}
		if ok {
			_, err = updateWhere[SyncState](g, map[string]any{"verified_time": ms(now), "verified_platform_id": ""}, "chat = ?", string(k))
		} else {
			s = SyncState{Chat: k, VerifiedTime: now}
			err = insert(g, &s)
		}
		if err != nil {
			return "", Chat{}, err
		}
	}
	c.ChatEpoch++
	c.Status, c.StatusBy, c.StatusAt, c.Epoch = st, by, now, c.Epoch+1
	return prev, c, nil
}

// InAdmission 判断某个平台时间是否落在会话的某个准入区间内（01 §5.2）。
func (t *Tx) InAdmission(ctx context.Context, k core.ChatKey, platformTime time.Time) (bool, error) {
	m := ms(platformTime)
	n, err := count[ChatAdmission](t.q(ctx), "chat = ? AND from_time <= ? AND (to_time IS NULL OR to_time > ?)", string(k), m, m)
	return n > 0, err
}

// ListChats 列出会话，status 为空时列出全部。
func (db *DB) ListChats(ctx context.Context, status ChatStatus) ([]Chat, error) {
	if status == "" {
		return list[Chat](db.read(ctx), "first_seen_at, chat", 0, "")
	}
	return list[Chat](db.read(ctx), "first_seen_at, chat", 0, "status = ?", string(status))
}

// GetSync 读取补齐进度。
func (t *Tx) GetSync(ctx context.Context, k core.ChatKey) (SyncState, bool, error) {
	return get[SyncState](t.q(ctx), "chat = ?", string(k))
}

// AdvanceSync 把已核对位置前移（只在补齐完成时调用，01 §6.2）。只会前移，不会后退。
func (t *Tx) AdvanceSync(ctx context.Context, k core.ChatKey, to time.Time, platformID, result string, now time.Time) error {
	s, ok, err := t.GetSync(ctx, k)
	if err != nil || !ok {
		return err
	}
	set := map[string]any{"last_backfill_at": ms(now), "last_result": result}
	if to.After(s.VerifiedTime) {
		set["verified_time"], set["verified_platform_id"] = ms(to), platformID
	}
	if !s.ResyncDueAt.IsZero() && !s.ResyncDueAt.After(now) {
		set["resync_due_at"] = int64(0)
	}
	_, err = updateWhere[SyncState](t.q(ctx), set, "chat = ?", string(k))
	return err
}

// MarkSyncResult 只记下补齐结果，不前移位置（中途失败，01 §6.2 第 6 步）。
func (t *Tx) MarkSyncResult(ctx context.Context, k core.ChatKey, result string, now time.Time) error {
	_, err := updateWhere[SyncState](t.q(ctx), map[string]any{"last_backfill_at": ms(now), "last_result": result}, "chat = ?", string(k))
	return err
}

// RewindSync 把已核对位置退回到某个平台时间之前，并安排单独补齐（写库失败，01 §6.1）。
func (t *Tx) RewindSync(ctx context.Context, k core.ChatKey, before time.Time, due time.Time) error {
	s, ok, err := t.GetSync(ctx, k)
	if err != nil || !ok {
		return err
	}
	set := map[string]any{"resync_due_at": ms(due)}
	if b := before.Add(-time.Millisecond); b.Before(s.VerifiedTime) {
		set["verified_time"], set["verified_platform_id"] = ms(b), ""
	}
	_, err = updateWhere[SyncState](t.q(ctx), set, "chat = ?", string(k))
	return err
}

// DueResyncs 返回到期需要单独补齐的会话。
func (db *DB) DueResyncs(ctx context.Context, now time.Time) ([]core.ChatKey, error) {
	ss, err := list[SyncState](db.read(ctx), "", 0, "resync_due_at > 0 AND resync_due_at <= ?", ms(now))
	out := make([]core.ChatKey, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.Chat)
	}
	return out, err
}

// InsertGap 记一条缺口。
func (t *Tx) InsertGap(ctx context.Context, k core.ChatKey, from, to time.Time, reason core.ReasonCode, now time.Time) error {
	return insert(t.q(ctx), &Gap{Chat: k, From: from, To: to, Reason: reason, DetectedAt: now})
}

// Gaps 返回会话的缺口。
func (db *DB) Gaps(ctx context.Context, k core.ChatKey) ([]Gap, error) {
	return list[Gap](db.read(ctx), "id", 0, "chat = ?", string(k))
}

// SetChannelState 写入通道状态（01 §9.8）。
func (t *Tx) SetChannelState(ctx context.Context, state string, since time.Time, reason string, online bool) error {
	g := t.q(ctx)
	_, ok, err := get[ChannelStateRow](g, "id = 1")
	if err != nil {
		return err
	}
	if !ok {
		r := ChannelStateRow{ID: 1, State: state, Since: since, Reason: reason}
		if online {
			r.LastOnlineAt = since
		}
		return insert(g, &r)
	}
	set := map[string]any{"state": state, "since": ms(since), "reason": reason}
	if online {
		set["last_online_at"] = ms(since)
	}
	_, err = updateWhere[ChannelStateRow](g, set, "id = 1")
	return err
}

// ChannelState 读取通道状态。
func (db *DB) ChannelState(ctx context.Context) (state string, since time.Time, reason string, err error) {
	r, ok, err := get[ChannelStateRow](db.read(ctx), "id = 1")
	if err != nil || !ok {
		return "connecting", time.Time{}, "", err
	}
	return r.State, r.Since, r.Reason, nil
}

// TouchPerson 更新人员的昵称和最近一次看到的时间。friend 为 nil 时不改好友关系。
func (t *Tx) TouchPerson(ctx context.Context, k core.PersonKey, nickname string, friend *bool, now time.Time) error {
	g := t.q(ctx)
	p, ok, err := get[Person](g, "person = ?", string(k))
	if err != nil {
		return err
	}
	if !ok {
		p = Person{Key: k, LatestNickname: nickname, FirstSeenAt: now, LastSeenAt: now}
		if friend != nil {
			p.IsFriend = *friend
		}
		return insert(g, &p)
	}
	set := map[string]any{"last_seen_at": ms(now)}
	if nickname != "" {
		set["latest_nickname"] = nickname
	}
	if friend != nil {
		set["is_friend"] = *friend
	}
	_, err = updateWhere[Person](g, set, "person = ?", string(k))
	return err
}

// InsertRaw 写入原始事件。去重键重复时返回 inserted=false，不报错。
func (t *Tx) InsertRaw(ctx context.Context, e RawEvent) (inserted bool, err error) {
	return insertIgnore(t.q(ctx), &e)
}

// RawIDByDedupe 返回去重键对应的原始事件 ID。
func (t *Tx) RawIDByDedupe(ctx context.Context, key string) (string, error) {
	r, _, err := get[RawEvent](t.q(ctx), "dedupe_key = ?", key)
	return r.ID, err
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
	g := t.q(ctx)
	minute := ms(r.At) / 60000
	cond := "chat = ? AND post_type = ? AND detail_type = ? AND reason_code = ? AND minute = ?"
	args := []any{string(r.Chat), r.PostType, r.DetailType, string(r.Reason), minute}
	row, ok, err := get[RejectedRow](g, cond, args...)
	if err != nil {
		return err
	}
	if ok {
		_, err = updateWhere[RejectedRow](g, map[string]any{"count": row.Count + 1, "last_at": ms(r.At)}, "id = ?", row.ID)
		return err
	}
	return insert(g, &RejectedRow{Chat: r.Chat, PostType: r.PostType, DetailType: r.DetailType, Reason: r.Reason, Minute: minute,
		Count: 1, FirstAt: r.At, LastAt: r.At, Size: r.Size})
}

// RejectedCount 返回某个会话、某个原因的计数，供测试和状态使用。
func (db *DB) RejectedCount(ctx context.Context, k core.ChatKey, reason core.ReasonCode) (int, error) {
	rows, err := list[RejectedRow](db.read(ctx), "", 0, "chat = ? AND reason_code = ?", string(k), string(reason))
	n := 0
	for _, r := range rows {
		n += r.Count
	}
	return n, err
}

// CountRaw 返回某个会话的原始事件数（测试用）。
func (db *DB) CountRaw(ctx context.Context, k core.ChatKey) (int, error) {
	n, err := count[RawEvent](db.read(ctx), "chat = ?", string(k))
	return int(n), err
}
