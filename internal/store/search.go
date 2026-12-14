package store

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// 全文搜索：只适用于 SQLite（FTS5，应用层二元切分，00 §1）。换 PostgreSQL 时只需重写这个文件，
// 例如用 pg_trgm 或中文分词插件；调用方只依赖 SearchText 的签名。

var errNotFound = errors.New("记录不存在")

func (t *Tx) indexText(ctx context.Context, seq int64, text string) error {
	if text == "" {
		return nil
	}
	return t.q(ctx).Exec(`INSERT INTO messages_fts(rowid, tokens) VALUES (?, ?)`, seq, Bigrams(text)).Error
}

func (t *Tx) unindexText(ctx context.Context, seq int64, text string) error {
	if text == "" {
		return nil
	}
	return t.q(ctx).Exec(`DELETE FROM messages_fts WHERE rowid = ?`, seq).Error
}

// SearchText 全文搜索一个会话的聊天消息（只有 kind=chat 在索引中），返回消息序号，新的在前。
func (db *DB) SearchText(ctx context.Context, chat core.ChatKey, query string, limit int) ([]int64, error) {
	return db.SearchHistory(ctx, chat, query, limit, HistoryWindow{})
}

type HistoryWindow struct {
	Reflection bool
	Cutoff, CutoffAt, Ref int64
	Before time.Time
}

func (db *DB) SearchHistory(ctx context.Context, chat core.ChatKey, query string, limit int, w HistoryWindow) ([]int64, error) {
	terms := strings.Fields(Bigrams(query))
	if len(terms) == 0 {
		return nil, nil
	}
	for i, s := range terms {
		terms[i] = `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	var out []int64
	sql := `SELECT m.msg_seq FROM messages_fts f JOIN messages m ON m.msg_seq = f.rowid
		WHERE messages_fts MATCH ? AND m.chat = ? AND m.kind = 'chat' AND m.recalled_at=0`
	args := []any{strings.Join(terms, " AND "), string(chat)}
	if w.Reflection {
		sql += " AND m.msg_seq<=? AND m.received_at<?"
		args = append(args, w.Cutoff, w.CutoffAt)
		if w.Ref > 0 {
			sql += " AND m.msg_seq=?"
			args = append(args, w.Ref)
		}
	}
	if !w.Before.IsZero() {
		sql += " AND m.platform_time<?"
		args = append(args, Ms(w.Before))
	}
	err := db.read(ctx).Raw(sql+" ORDER BY m.msg_seq DESC LIMIT ?", append(args, limit)...).Scan(&out).Error
	return out, err
}

// Bigrams 把文字切成全文索引用的词：连续的汉字按相邻两个字切分，其他按单词切分并转为小写。
func Bigrams(s string) string {
	var out []string
	var han, word []rune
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
