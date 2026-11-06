package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Message 是 messages 表的一行（01 §9.5）。
type Message struct {
	Seq             int64
	Chat            core.ChatKey
	PlatformID      string
	Sender          core.PersonKey
	SenderName      string
	SenderCard      string
	FromSelf        bool
	SelfSource      core.SelfSource
	OutID           string
	Kind            core.MessageKind
	Origin          string
	Segments        []core.Segment
	Text            string
	AtMe            bool
	NameMention     bool
	ReplyToMe       bool
	ReplyPlatformID string
	ReplyToSeq      int64
	Flags           []string
	ForwardState    string
	ForwardCount    int
	PlatformTime    time.Time
	ReceivedAt      time.Time
	EchoAt          time.Time
	RecalledAt      time.Time
	RecalledBy      string
	RawID           string
	ContentVer      int
}

const msgCols = `msg_seq,chat,platform_msg_id,sender,sender_name,sender_card,from_self,self_source,COALESCE(out_id,''),kind,origin,
	segments_json,text,at_me,name_mention,reply_to_me,reply_platform_id,COALESCE(reply_to_seq,0),flags,forward_state,forward_count,
	platform_time,received_at,echo_at,recalled_at,recalled_by,raw_id,content_ver`

func scanMessage(sc interface{ Scan(...any) error }) (Message, error) {
	var m Message
	var chat, sender, ss, kind, segs, flags string
	var fromSelf, atMe, nm, rtm int
	var pt, ra, ea, rc int64
	err := sc.Scan(&m.Seq, &chat, &m.PlatformID, &sender, &m.SenderName, &m.SenderCard, &fromSelf, &ss, &m.OutID, &kind, &m.Origin,
		&segs, &m.Text, &atMe, &nm, &rtm, &m.ReplyPlatformID, &m.ReplyToSeq, &flags, &m.ForwardState, &m.ForwardCount,
		&pt, &ra, &ea, &rc, &m.RecalledBy, &m.RawID, &m.ContentVer)
	if err != nil {
		return m, err
	}
	m.Chat, m.Sender, m.SelfSource, m.Kind = core.ChatKey(chat), core.PersonKey(sender), core.SelfSource(ss), core.MessageKind(kind)
	m.FromSelf, m.AtMe, m.NameMention, m.ReplyToMe = fromSelf == 1, atMe == 1, nm == 1, rtm == 1
	_ = json.Unmarshal([]byte(segs), &m.Segments)
	if flags != "" {
		m.Flags = strings.Split(flags, ",")
	}
	m.PlatformTime, m.ReceivedAt, m.EchoAt, m.RecalledAt = core.FromMillis(pt), core.FromMillis(ra), core.FromMillis(ea), core.FromMillis(rc)
	return m, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullInt(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// InsertMessage 按（会话，平台消息 ID）唯一写入（01 §5.3）。已存在时不改动，返回已有的序号和 created=false。
func (t *Tx) InsertMessage(ctx context.Context, m Message) (seq int64, created bool, err error) {
	segs, _ := json.Marshal(m.Segments)
	if m.Kind == "" {
		m.Kind = core.KindChat
	}
	res, err := t.exec(ctx, `INSERT INTO messages(chat,platform_msg_id,sender,sender_name,sender_card,from_self,self_source,out_id,kind,origin,
		segments_json,text,at_me,name_mention,reply_to_me,reply_platform_id,reply_to_seq,flags,forward_state,forward_count,platform_time,received_at,
		echo_at,raw_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(chat,platform_msg_id) DO NOTHING`,
		string(m.Chat), m.PlatformID, string(m.Sender), m.SenderName, m.SenderCard, b2i(m.FromSelf), string(m.SelfSource), nullStr(m.OutID),
		string(m.Kind), m.Origin, string(segs), m.Text, b2i(m.AtMe), b2i(m.NameMention), b2i(m.ReplyToMe), m.ReplyPlatformID, nullInt(m.ReplyToSeq),
		strings.Join(m.Flags, ","), m.ForwardState, m.ForwardCount, core.Millis(m.PlatformTime), core.Millis(m.ReceivedAt), core.Millis(m.EchoAt), m.RawID)
	if err != nil {
		return 0, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		seq, err = res.LastInsertId()
		if err != nil {
			return 0, false, err
		}
		if m.Text != "" && (m.Kind == core.KindChat) {
			if _, err := t.exec(ctx, `INSERT INTO messages_fts(rowid,tokens) VALUES(?,?)`, seq, Bigrams(m.Text)); err != nil {
				return 0, false, err
			}
		}
		return seq, true, nil
	}
	err = t.queryRow(ctx, `SELECT msg_seq FROM messages WHERE chat=? AND platform_msg_id=?`, string(m.Chat), m.PlatformID).Scan(&seq)
	return seq, false, err
}

// FillMissing 补齐已存在消息中为空的字段，不改已有内容（01 §5.3、§5.8）。
func (t *Tx) FillMissing(ctx context.Context, seq int64, rawID string, echoAt time.Time) error {
	_, err := t.exec(ctx, `UPDATE messages SET raw_id=CASE WHEN raw_id='' THEN ? ELSE raw_id END,
		echo_at=CASE WHEN echo_at=0 THEN ? ELSE echo_at END WHERE msg_seq=?`, rawID, core.Millis(echoAt), seq)
	return err
}

// GetMessage 读取一条消息。
func (t *Tx) GetMessage(ctx context.Context, seq int64) (Message, error) {
	return scanMessage(t.queryRow(ctx, `SELECT `+msgCols+` FROM messages WHERE msg_seq=?`, seq))
}

// GetMessage 在读连接上读取一条消息。
func (db *DB) GetMessage(ctx context.Context, seq int64) (Message, error) {
	return scanMessage(db.r.QueryRowContext(ctx, `SELECT `+msgCols+` FROM messages WHERE msg_seq=?`, seq))
}

// FindByPlatform 在同一会话中按平台消息 ID 查找（不跨会话，01 §5.5）。
func (t *Tx) FindByPlatform(ctx context.Context, chat core.ChatKey, pid string) (Message, bool, error) {
	m, err := scanMessage(t.queryRow(ctx, `SELECT `+msgCols+` FROM messages WHERE chat=? AND platform_msg_id=?`, string(chat), pid))
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	return m, err == nil, err
}

// Messages 按序号列出一个会话的消息（测试和追溯用）。
func (db *DB) Messages(ctx context.Context, chat core.ChatKey) ([]Message, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT `+msgCols+` FROM messages WHERE chat=? ORDER BY msg_seq`, string(chat))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// LatestPlatformTime 返回会话中最新一条消息的平台时间（只用于显示，不作补齐的终点，01 §6）。
func (db *DB) LatestPlatformTime(ctx context.Context, chat core.ChatKey) (time.Time, error) {
	var ms sql.NullInt64
	err := db.r.QueryRowContext(ctx, `SELECT MAX(platform_time) FROM messages WHERE chat=?`, string(chat)).Scan(&ms)
	return core.FromMillis(ms.Int64), err
}

// ReplyFix 是引用回填的结果。
type ReplyFix struct {
	Seq        int64
	BecameToMe bool
}

// ResolveReplies 被引用的消息晚到时，回填引用它的消息：reply_to_seq、reply_to_me，内容版本加一（01 §5.5、§5.10）。
func (t *Tx) ResolveReplies(ctx context.Context, chat core.ChatKey, targetPID string, targetSeq int64, targetFromSelf bool) ([]ReplyFix, error) {
	rows, err := t.query(ctx, `SELECT msg_seq, reply_to_me FROM messages WHERE chat=? AND reply_platform_id=? AND reply_to_seq IS NULL`, string(chat), targetPID)
	if err != nil {
		return nil, err
	}
	var fixes []ReplyFix
	for rows.Next() {
		var s int64
		var was int
		if err := rows.Scan(&s, &was); err != nil {
			rows.Close()
			return nil, err
		}
		fixes = append(fixes, ReplyFix{Seq: s, BecameToMe: targetFromSelf && was == 0})
	}
	rows.Close()
	for _, f := range fixes {
		if _, err := t.exec(ctx, `UPDATE messages SET reply_to_seq=?, reply_to_me=MAX(reply_to_me,?), content_ver=content_ver+1 WHERE msg_seq=?`,
			targetSeq, b2i(targetFromSelf), f.Seq); err != nil {
			return nil, err
		}
	}
	return fixes, nil
}

// ForwardNode 是合并转发中的一个节点：只有声称的名字，没有发送者（01 §5.6）。
type ForwardNode struct {
	Idx         int
	ClaimedName string
	Time        time.Time
	Segments    []core.Segment
}

// SetForward 写入转发的展开结果，内容版本加一（01 §5.10）。
func (t *Tx) SetForward(ctx context.Context, seq int64, state string, total int, nodes []ForwardNode) error {
	if _, err := t.exec(ctx, `DELETE FROM forward_nodes WHERE msg_seq=?`, seq); err != nil {
		return err
	}
	for _, n := range nodes {
		segs, _ := json.Marshal(n.Segments)
		if _, err := t.exec(ctx, `INSERT INTO forward_nodes(msg_seq,idx,claimed_name,node_time,segments_json) VALUES(?,?,?,?,?)`,
			seq, n.Idx, n.ClaimedName, core.Millis(n.Time), string(segs)); err != nil {
			return err
		}
	}
	_, err := t.exec(ctx, `UPDATE messages SET forward_state=?, forward_count=?, content_ver=content_ver+1 WHERE msg_seq=?`, state, total, seq)
	return err
}

// ForwardNodes 读取转发节点。
func (db *DB) ForwardNodes(ctx context.Context, seq int64) ([]ForwardNode, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT idx,claimed_name,node_time,segments_json FROM forward_nodes WHERE msg_seq=? ORDER BY idx`, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ForwardNode
	for rows.Next() {
		var n ForwardNode
		var tm int64
		var segs string
		if err := rows.Scan(&n.Idx, &n.ClaimedName, &tm, &segs); err != nil {
			return nil, err
		}
		n.Time = core.FromMillis(tm)
		_ = json.Unmarshal([]byte(segs), &n.Segments)
		out = append(out, n)
	}
	return out, rows.Err()
}

// Recall 标记撤回；消息还没保存时返回 found=false（01 §5.9）。
func (t *Tx) Recall(ctx context.Context, chat core.ChatKey, pid string, at time.Time, by string) (bool, error) {
	res, err := t.exec(ctx, `UPDATE messages SET recalled_at=?, recalled_by=? WHERE chat=? AND platform_msg_id=? AND recalled_at=0`,
		core.Millis(at), by, string(chat), pid)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	_, found, err := t.FindByPlatform(ctx, chat, pid)
	return found, err
}

// AddPendingRecall 记下先于消息到达的撤回。
func (t *Tx) AddPendingRecall(ctx context.Context, chat core.ChatKey, pid string, at time.Time, by string) error {
	_, err := t.exec(ctx, `INSERT INTO pending_recalls(chat,platform_msg_id,recalled_at,recalled_by) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`,
		string(chat), pid, core.Millis(at), by)
	return err
}

// TakePendingRecall 取出并删除待处理的撤回。
func (t *Tx) TakePendingRecall(ctx context.Context, chat core.ChatKey, pid string) (at time.Time, by string, ok bool, err error) {
	var ms int64
	err = t.queryRow(ctx, `SELECT recalled_at,recalled_by FROM pending_recalls WHERE chat=? AND platform_msg_id=?`, string(chat), pid).Scan(&ms, &by)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", false, nil
	}
	if err != nil {
		return time.Time{}, "", false, err
	}
	_, err = t.exec(ctx, `DELETE FROM pending_recalls WHERE chat=? AND platform_msg_id=?`, string(chat), pid)
	return core.FromMillis(ms), by, true, err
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
	if _, err := t.exec(ctx, `UPDATE messages SET kind=? WHERE msg_seq=?`, string(kind), seq); err != nil {
		return err
	}
	if m.Kind == core.KindChat && m.Text != "" {
		if _, err := t.exec(ctx, `DELETE FROM messages_fts WHERE rowid=?`, seq); err != nil {
			return err
		}
	}
	if kind == core.KindChat && m.Text != "" {
		if _, err := t.exec(ctx, `INSERT INTO messages_fts(rowid,tokens) VALUES(?,?)`, seq, Bigrams(m.Text)); err != nil {
			return err
		}
	}
	return nil
}

// LinkOut 把消息关联到待发消息。out_id 唯一，所以只会发生一次（06 §5.6 第 2 条）。
func (t *Tx) LinkOut(ctx context.Context, seq int64, outID string) (bool, error) {
	res, err := t.exec(ctx, `UPDATE messages SET out_id=? WHERE msg_seq=? AND out_id IS NULL`, outID, seq)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// UnlinkedSelf 返回维护者私聊中某段平台时间内、她的账号发出、没有关联、类别为 kind 的消息。
func (t *Tx) UnlinkedSelf(ctx context.Context, chat core.ChatKey, kind core.MessageKind, from time.Time) ([]Message, error) {
	rows, err := t.query(ctx, `SELECT `+msgCols+` FROM messages WHERE chat=? AND from_self=1 AND out_id IS NULL AND kind=? AND platform_time>=?
		ORDER BY msg_seq`, string(chat), string(kind), core.Millis(from))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchText 全文搜索一个会话的聊天消息（只有 kind=chat 在索引中）。
func (db *DB) SearchText(ctx context.Context, chat core.ChatKey, query string, limit int) ([]int64, error) {
	q := Bigrams(query)
	if q == "" {
		return nil, nil
	}
	terms := strings.Fields(q)
	for i, s := range terms {
		terms[i] = `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	rows, err := db.r.QueryContext(ctx, `SELECT m.msg_seq FROM messages_fts f JOIN messages m ON m.msg_seq=f.rowid
		WHERE messages_fts MATCH ? AND m.chat=? AND m.kind='chat' ORDER BY m.msg_seq DESC LIMIT ?`, strings.Join(terms, " AND "), string(chat), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Bigrams 把文字切成全文索引用的词：连续的汉字按相邻两个字切分，其他按单词切分并转为小写（00 §1）。
func Bigrams(s string) string {
	var out []string
	var han []rune
	var word []rune
	flushHan := func() {
		if len(han) == 1 {
			out = append(out, string(han))
		}
		for i := 0; i+1 < len(han); i++ {
			out = append(out, string(han[i:i+2]))
		}
		han = han[:0]
	}
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, strings.ToLower(string(word)))
			word = word[:0]
		}
	}
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
	return strings.Join(out, " ")
}

// CountMessagesSince 统计某个时间之后收到的消息数（运行状态用，只有数字）。fromSelf 为 nil 时不区分。
func (db *DB) CountMessagesSince(ctx context.Context, since time.Time, fromSelf *bool) (int, error) {
	q := `SELECT COUNT(*) FROM messages WHERE received_at>=? AND kind='chat'`
	args := []any{core.Millis(since)}
	if fromSelf != nil {
		q += ` AND from_self=?`
		args = append(args, b2i(*fromSelf))
	}
	var n int
	err := db.r.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// RecentDecisions 返回某个对象最近的决定（追溯用）。
func (db *DB) RecentDecisions(ctx context.Context, subjectType, subjectID string, limit int) ([]Decision, error) {
	rows, err := db.r.QueryContext(ctx, `SELECT dec_id,at,module,subject_type,subject_id,outcome,reason_code,refs_json,detail_json
		FROM decisions WHERE subject_type=? AND subject_id=? ORDER BY at DESC, dec_id DESC LIMIT ?`, subjectType, subjectID, limit)
	if err != nil {
		return nil, err
	}
	return scanDecisions(rows)
}
