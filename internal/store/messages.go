package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Message 是 messages 表的一行（01 §9.5）。
type Message struct {
	Seq             int64            `gorm:"column:msg_seq;primaryKey;autoIncrement"`
	Chat            core.ChatKey     `gorm:"column:chat"`
	PlatformID      string           `gorm:"column:platform_msg_id"`
	Sender          core.PersonKey   `gorm:"column:sender"`
	SenderName      string           `gorm:"column:sender_name"`
	SenderCard      string           `gorm:"column:sender_card"`
	FromSelf        bool             `gorm:"column:from_self"`
	SelfSource      core.SelfSource  `gorm:"column:self_source"`
	OutID           string           `gorm:"column:out_id;serializer:nullstr"`
	Kind            core.MessageKind `gorm:"column:kind"`
	Origin          string           `gorm:"column:origin"`
	Segments        []core.Segment   `gorm:"column:segments_json;serializer:json"`
	Text            string           `gorm:"column:text"`
	AtMe            bool             `gorm:"column:at_me"`
	NameMention     bool             `gorm:"column:name_mention"`
	ReplyToMe       bool             `gorm:"column:reply_to_me"`
	ReplyPlatformID string           `gorm:"column:reply_platform_id"`
	ReplyToSeq      int64            `gorm:"column:reply_to_seq;serializer:nullint"`
	Flags           []string         `gorm:"column:flags;serializer:json"`
	ForwardState    string           `gorm:"column:forward_state"`
	ForwardCount    int              `gorm:"column:forward_count"`
	PlatformTime    time.Time        `gorm:"column:platform_time;serializer:millis"`
	ReceivedAt      time.Time        `gorm:"column:received_at;serializer:millis"`
	EchoAt          time.Time        `gorm:"column:echo_at;serializer:millis"`
	RecalledAt      time.Time        `gorm:"column:recalled_at;serializer:millis"`
	RecalledBy      string           `gorm:"column:recalled_by"`
	RawID           string           `gorm:"column:raw_id"`
	ContentVer      int              `gorm:"column:content_ver"`
}

func (Message) TableName() string { return "messages" }

// ForwardNode 是合并转发中的一个节点：只有声称的名字，没有发送者（01 §5.6）。
type ForwardNode struct {
	Seq         int64          `gorm:"column:msg_seq;primaryKey"`
	Idx         int            `gorm:"column:idx;primaryKey"`
	ClaimedName string         `gorm:"column:claimed_name"`
	Time        time.Time      `gorm:"column:node_time;serializer:millis"`
	Segments    []core.Segment `gorm:"column:segments_json;serializer:json"`
}

func (ForwardNode) TableName() string { return "forward_nodes" }

// PendingRecall 是先于消息到达的撤回（01 §5.9）。
type PendingRecall struct {
	Chat       core.ChatKey `gorm:"column:chat;primaryKey"`
	PlatformID string       `gorm:"column:platform_msg_id;primaryKey"`
	RecalledAt time.Time    `gorm:"column:recalled_at;serializer:millis"`
	RecalledBy string       `gorm:"column:recalled_by"`
}

func (PendingRecall) TableName() string { return "pending_recalls" }

// InsertMessage 按（会话，平台消息 ID）唯一写入（01 §5.3）。已存在时不改动，返回已有的序号和 created=false。
func (t *Tx) InsertMessage(ctx context.Context, m Message) (seq int64, created bool, err error) {
	if m.Kind == "" {
		m.Kind = core.KindChat
	}
	if m.Flags == nil {
		m.Flags = []string{}
	}
	if m.Segments == nil {
		m.Segments = []core.Segment{} // json 序列化会把 nil 写成 NULL
	}
	if m.ContentVer == 0 {
		m.ContentVer = 1
	}
	m.Seq = 0
	g := t.q(ctx)
	ok, err := insertIgnore(g, &m)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		old, _, err := get[Message](g, "chat = ? AND platform_msg_id = ?", string(m.Chat), m.PlatformID)
		return old.Seq, false, err
	}
	if m.Kind == core.KindChat {
		if err := t.indexText(ctx, m.Seq, m.Text); err != nil {
			return 0, false, err
		}
	}
	return m.Seq, true, nil
}

// FillMissing 补齐已存在消息中为空的字段，不改已有内容（01 §5.3、§5.8）。
func (t *Tx) FillMissing(ctx context.Context, seq int64, rawID string, echoAt time.Time) error {
	g := t.q(ctx)
	m, ok, err := get[Message](g, "msg_seq = ?", seq)
	if err != nil || !ok {
		return err
	}
	set := map[string]any{}
	if m.RawID == "" && rawID != "" {
		set["raw_id"] = rawID
	}
	if m.EchoAt.IsZero() && !echoAt.IsZero() {
		set["echo_at"] = ms(echoAt)
	}
	if len(set) == 0 {
		return nil
	}
	_, err = updateWhere[Message](g, set, "msg_seq = ?", seq)
	return err
}

// GetMessage 读取一条消息。
func (t *Tx) GetMessage(ctx context.Context, seq int64) (Message, error) {
	m, ok, err := get[Message](t.q(ctx), "msg_seq = ?", seq)
	if err == nil && !ok {
		err = errNotFound
	}
	return m, err
}

// GetMessage 在读连接上读取一条消息。
func (db *DB) GetMessage(ctx context.Context, seq int64) (Message, error) {
	m, ok, err := get[Message](db.read(ctx), "msg_seq = ?", seq)
	if err == nil && !ok {
		err = errNotFound
	}
	return m, err
}

// FindByPlatform 在同一会话中按平台消息 ID 查找（不跨会话，01 §5.5）。
func (t *Tx) FindByPlatform(ctx context.Context, chat core.ChatKey, pid string) (Message, bool, error) {
	return get[Message](t.q(ctx), "chat = ? AND platform_msg_id = ?", string(chat), pid)
}

// Messages 按序号列出一个会话的消息（测试和追溯用）。
func (db *DB) Messages(ctx context.Context, chat core.ChatKey) ([]Message, error) {
	return list[Message](db.read(ctx), "msg_seq", 0, "chat = ?", string(chat))
}

// LatestPlatformTime 返回会话中最新一条消息的平台时间（只用于显示，不作补齐的终点，01 §6）。
func (db *DB) LatestPlatformTime(ctx context.Context, chat core.ChatKey) (time.Time, error) {
	rows, err := list[Message](db.read(ctx), "platform_time DESC", 1, "chat = ?", string(chat))
	if err != nil || len(rows) == 0 {
		return time.Time{}, err
	}
	return rows[0].PlatformTime, nil
}

// ReplyFix 是引用回填的结果。
type ReplyFix struct {
	Seq        int64
	BecameToMe bool
}

// ResolveReplies 被引用的消息晚到时，回填引用它的消息：reply_to_seq、reply_to_me，内容版本加一（01 §5.5、§5.10）。
func (t *Tx) ResolveReplies(ctx context.Context, chat core.ChatKey, targetPID string, targetSeq int64, targetFromSelf bool) ([]ReplyFix, error) {
	g := t.q(ctx)
	refs, err := list[Message](g, "msg_seq", 0, "chat = ? AND reply_platform_id = ? AND reply_to_seq IS NULL", string(chat), targetPID)
	if err != nil {
		return nil, err
	}
	var fixes []ReplyFix
	for _, m := range refs {
		toMe := m.ReplyToMe || (targetFromSelf && !m.FromSelf)
		if _, err := updateWhere[Message](g, map[string]any{"reply_to_seq": targetSeq, "reply_to_me": toMe, "content_ver": m.ContentVer + 1},
			"msg_seq = ?", m.Seq); err != nil {
			return nil, err
		}
		fixes = append(fixes, ReplyFix{Seq: m.Seq, BecameToMe: toMe && !m.ReplyToMe})
	}
	return fixes, nil
}

// SetForward 写入转发的展开结果，内容版本加一（01 §5.10）。
func (t *Tx) SetForward(ctx context.Context, seq int64, state string, total int, nodes []ForwardNode) error {
	g := t.q(ctx)
	if _, err := deleteWhere[ForwardNode](g, "msg_seq = ?", seq); err != nil {
		return err
	}
	for i := range nodes {
		nodes[i].Seq = seq
		if nodes[i].Segments == nil {
			nodes[i].Segments = []core.Segment{}
		}
		if err := insert(g, &nodes[i]); err != nil {
			return err
		}
	}
	m, err := t.GetMessage(ctx, seq)
	if err != nil {
		return err
	}
	_, err = updateWhere[Message](g, map[string]any{"forward_state": state, "forward_count": total, "content_ver": m.ContentVer + 1}, "msg_seq = ?", seq)
	return err
}

// ForwardNodes 读取转发节点。
func (db *DB) ForwardNodes(ctx context.Context, seq int64) ([]ForwardNode, error) {
	return list[ForwardNode](db.read(ctx), "idx", 0, "msg_seq = ?", seq)
}

// Recall 标记撤回；消息还没保存时返回 found=false（01 §5.9）。
func (t *Tx) Recall(ctx context.Context, chat core.ChatKey, pid string, at time.Time, by string) (bool, error) {
	n, err := updateWhere[Message](t.q(ctx), map[string]any{"recalled_at": ms(at), "recalled_by": by},
		"chat = ? AND platform_msg_id = ? AND recalled_at = 0", string(chat), pid)
	if err != nil || n > 0 {
		return n > 0, err
	}
	_, found, err := t.FindByPlatform(ctx, chat, pid)
	return found, err
}

// AddPendingRecall 记下先于消息到达的撤回。
func (t *Tx) AddPendingRecall(ctx context.Context, chat core.ChatKey, pid string, at time.Time, by string) error {
	_, err := insertIgnore(t.q(ctx), &PendingRecall{Chat: chat, PlatformID: pid, RecalledAt: at, RecalledBy: by})
	return err
}

// TakePendingRecall 取出并删除待处理的撤回。
func (t *Tx) TakePendingRecall(ctx context.Context, chat core.ChatKey, pid string) (at time.Time, by string, ok bool, err error) {
	g := t.q(ctx)
	r, ok, err := get[PendingRecall](g, "chat = ? AND platform_msg_id = ?", string(chat), pid)
	if err != nil || !ok {
		return time.Time{}, "", false, err
	}
	_, err = deleteWhere[PendingRecall](g, "chat = ? AND platform_msg_id = ?", string(chat), pid)
	return r.RecalledAt, r.RecalledBy, true, err
}

// SetKind 改变消息的类别（06 关联系统消息、隔离和解除，06 §2.1）。离开 chat 时从全文索引中删除，回到 chat 时加入。
func (t *Tx) SetKind(ctx context.Context, seq int64, kind core.MessageKind) error {
	m, err := t.GetMessage(ctx, seq)
	if err != nil {
		return err
	}
	if m.Kind == kind {
		return nil
	}
	if _, err := updateWhere[Message](t.q(ctx), map[string]any{"kind": string(kind)}, "msg_seq = ?", seq); err != nil {
		return err
	}
	if m.Kind == core.KindChat {
		if err := t.unindexText(ctx, seq, m.Text); err != nil {
			return err
		}
	}
	if kind == core.KindChat {
		return t.indexText(ctx, seq, m.Text)
	}
	return nil
}

// LinkOut 把消息关联到待发消息。out_id 唯一，所以只会发生一次（06 §5.6 第 2 条）。
func (t *Tx) LinkOut(ctx context.Context, seq int64, outID string) (bool, error) {
	n, err := updateWhere[Message](t.q(ctx), map[string]any{"out_id": outID}, "msg_seq = ? AND out_id IS NULL", seq)
	return n == 1, err
}

// UnlinkedSelf 返回某个会话中某个平台时间之后、她的账号发出、没有关联、类别为 kind 的消息。
func (t *Tx) UnlinkedSelf(ctx context.Context, chat core.ChatKey, kind core.MessageKind, from time.Time) ([]Message, error) {
	return list[Message](t.q(ctx), "msg_seq", 0, "chat = ? AND from_self = ? AND out_id IS NULL AND kind = ? AND platform_time >= ?",
		string(chat), true, string(kind), ms(from))
}

// CountMessagesSince 统计某个时间之后收到的聊天消息数（运行状态用，只有数字）。fromSelf 为 nil 时不区分。
func (db *DB) CountMessagesSince(ctx context.Context, since time.Time, fromSelf *bool) (int, error) {
	q, args := "received_at >= ? AND kind = ?", []any{ms(since), string(core.KindChat)}
	if fromSelf != nil {
		q += " AND from_self = ?"
		args = append(args, *fromSelf)
	}
	n, err := count[Message](db.read(ctx), q, args...)
	return int(n), err
}
