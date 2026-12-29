// Package sticker 管理独立于媒体淘汰周期的表情包收藏夹。
package sticker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

var (
	ErrNotViewed   = errors.New("请先用 view_image 看清画面确认是通用表情包，再决定是否收藏")
	ErrLibraryFull = errors.New("表情包库已满")
	ErrNotFound    = errors.New("表情包或原图不可用")
	ErrInvalid     = errors.New("图片格式、大小、尺寸或含义不符合要求")
	filename       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tempFile       = regexp.MustCompile(`^\.upload-[a-zA-Z0-9_-]+$`)
)

type Service struct {
	db    *store.DB
	dir   string
	media *media.Service
	cfg   atomic.Pointer[config.StickersConfig]
	clock core.Clock
	log   *slog.Logger
	mu    sync.Mutex // 先锁文件操作，再进写事务。发送入队只读事务内的行。
}

func New(db *store.DB, dir string, m *media.Service, cfg config.StickersConfig, clock core.Clock, log *slog.Logger) *Service {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Service{db: db, dir: dir, media: m, clock: clock, log: log}
	s.SetConfig(cfg)
	return s
}

func (s *Service) SetConfig(c config.StickersConfig) { s.cfg.Store(&c) }
func (s *Service) Config() config.StickersConfig {
	if s != nil {
		if c := s.cfg.Load(); c != nil {
			return *c
		}
	}
	return config.StickersConfig{}
}

func (s *Service) Enabled() bool { return s.Config().Enabled }

func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '<':
			return '＜'
		case '>':
			return '＞'
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	r := []rune(strings.TrimSpace(s))
	return string(r[:min(max, len(r))])
}

func metadata(row *store.Sticker, meaning, tags, ocr string) error {
	row.Meaning, row.OCRText = clean(meaning, 80), clean(ocr, 120)
	if row.Meaning == "" {
		return ErrInvalid
	}
	var parts []string
	seen := map[string]bool{}
	for _, tag := range strings.FieldsFunc(tags, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '，'
	}) {
		tag = clean(tag, 80)
		if tag == "" || seen[tag] {
			continue
		}
		if len(parts) == 8 || utf8.RuneCountInString(strings.Join(append(parts, tag), ",")) > 80 {
			break
		}
		parts = append(parts, tag)
		seen[tag] = true
	}
	row.Tags = strings.Join(parts, ",")
	return nil
}

func readFile(path string, maxBytes int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	if st.Size() <= 0 || st.Size() > maxBytes {
		return nil, ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(st, info) {
		return nil, ErrNotFound
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err == nil && int64(len(b)) > maxBytes {
		return nil, ErrInvalid
	}
	return b, err
}

func (s *Service) Get(ctx context.Context, id string) (store.Sticker, bool, error) {
	return store.Get[store.Sticker](ctx, s.db, "stk_id = ?", id)
}

func update(ctx context.Context, tx *store.Tx, row store.Sticker) error {
	_, err := store.Update[store.Sticker](ctx, tx, map[string]any{
		"meaning": row.Meaning, "tags": row.Tags, "ocr_text": row.OCRText,
		"updated_at": store.Ms(row.UpdatedAt),
	}, "stk_id = ?", row.ID)
	return err
}

type MetaPatch struct {
	Meaning *string `json:"meaning,omitempty"`
	Tags    *string `json:"tags,omitempty"`
	OCRText *string `json:"ocr_text,omitempty"`
}

func (s *Service) UpdateMeta(ctx context.Context, id, meaning, tags, ocr string) (store.Sticker, error) {
	return s.PatchMeta(ctx, id, MetaPatch{Meaning: &meaning, Tags: &tags, OCRText: &ocr})
}

// PatchMeta 在同一把锁下读取旧值并合并局部编辑。显式的空串可清空标签或图中文字。
func (s *Service) PatchMeta(ctx context.Context, id string, patch MetaPatch) (store.Sticker, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok, err := s.Get(ctx, id)
	if err != nil {
		return row, err
	}
	if !ok {
		return row, ErrNotFound
	}
	if patch.Meaning != nil {
		row.Meaning = *patch.Meaning
	}
	if patch.Tags != nil {
		row.Tags = *patch.Tags
	}
	if patch.OCRText != nil {
		row.OCRText = *patch.OCRText
	}
	if err := metadata(&row, row.Meaning, row.Tags, row.OCRText); err != nil {
		return row, err
	}
	row.UpdatedAt = s.clock.Now()
	return row, s.db.Write(ctx, func(tx *store.Tx) error { return update(ctx, tx, row) })
}

func (s *Service) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !ok || !ValidFile(row) {
		return ErrNotFound
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Delete[store.Sticker](ctx, tx, "stk_id = ?", id); err != nil {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{Module: "06", SubjectType: "sticker", SubjectID: id, Outcome: "deleted", Reason: "STICKER_DELETED"})
	})
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(s.dir, row.SHA256+row.Ext))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s *Service) LoadForSend(ctx context.Context, id string) (store.Sticker, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok, err := s.Get(ctx, id)
	if err != nil {
		return row, nil, err
	}
	if !s.Enabled() || !ok || !ValidFile(row) {
		return row, nil, ErrNotFound
	}
	b, err := readFile(filepath.Join(s.dir, row.SHA256+row.Ext), 4<<20)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != row.SHA256 {
		return row, nil, ErrNotFound
	}
	return row, b, nil
}

func (s *Service) MarkUsed(ctx context.Context, id string) {
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		row, ok, err := store.Get[store.Sticker](ctx, tx, "stk_id = ?", id)
		if err != nil || !ok {
			return err
		}
		_, err = store.Update[store.Sticker](ctx, tx, map[string]any{
			"use_count": row.UseCount + 1, "last_used_at": store.Ms(s.clock.Now()),
		}, "stk_id = ?", id)
		return err
	})
	if err != nil {
		s.log.Warn("更新表情包使用次数失败", "err", err)
	}
}

// List 的库容量上限为 2000。按使用频率排序后稳定分组，避免把用户输入拼进 SQL。
func (s *Service) List(ctx context.Context, query string) ([]store.Sticker, error) {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return store.List[store.Sticker](ctx, s.db, "last_used_at DESC, updated_at DESC, rowid DESC", 0, "")
	}
	rows, err := store.List[store.Sticker](ctx, s.db, "use_count DESC, updated_at DESC, rowid DESC", 0, "")
	var all, some []store.Sticker
	for _, row := range rows {
		text := strings.ToLower(row.Meaning + " " + row.Tags + " " + row.OCRText)
		n := 0
		for _, word := range words {
			if strings.Contains(text, word) {
				n++
			}
		}
		if n == len(words) {
			all = append(all, row)
		} else if n > 0 {
			some = append(some, row)
		}
	}
	return append(all, some...), err
}

func (s *Service) Search(ctx context.Context, query string, limit int) ([]store.Sticker, error) {
	if limit <= 0 {
		limit = 12
	}
	rows, err := s.List(ctx, query)
	rows = rows[:min(len(rows), limit, 20)]
	for i := range rows {
		rows[i].SourceChat, rows[i].SourceMsgSeq = "", 0
	}
	return rows, err
}

func (s *Service) LookupBySHA256(ctx context.Context, hashes []string) (map[string]store.Sticker, error) {
	out := make(map[string]store.Sticker)
	if len(hashes) == 0 {
		return out, nil
	}
	rows, err := store.List[store.Sticker](ctx, s.db, "", 0, "sha256 IN ?", hashes)
	for _, row := range rows {
		row.SourceChat, row.SourceMsgSeq = "", 0
		out[row.SHA256] = row
	}
	return out, err
}
