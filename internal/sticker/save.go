package sticker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
	_ "golang.org/x/image/webp"
)

var extensions = map[string]string{
	"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp",
}

func ValidFile(row store.Sticker) bool {
	return filename.MatchString(row.SHA256) && row.Ext != "" && extensions[row.MIME] == row.Ext
}

type SaveChatSpec struct {
	Chat    core.ChatKey
	SesID   string
	Ref     string
	Meaning string
	Tags    string
	OCRText string
}

func (s *Service) resolve(ctx context.Context, a SaveChatSpec) (media.ResolvedFile, error) {
	ref := strings.TrimSpace(a.Ref)
	if strings.HasPrefix(ref, "med_") {
		f, reason, err := s.media.ResolveFileForChat(ctx, a.Chat, ref)
		if err != nil {
			return f, err
		}
		if reason != "" || f.MsgSeq <= 0 || f.Kind != "image" || !filename.MatchString(f.SHA256) ||
			extensions[f.MIME] == "" || f.Path != s.media.Path(store.Media{SHA256: f.SHA256, Ext: extensions[f.MIME]}) {
			return f, ErrNotFound
		}
		return f, nil
	}
	seq, idx, explicit, err := media.ParseRef(ref)
	var f media.ResolvedFile
	if err != nil || seq <= 0 {
		return f, ErrNotFound
	}
	m, err := s.db.GetMessage(ctx, seq)
	if err != nil || m.Chat != a.Chat || !m.RecalledAt.IsZero() || m.Kind != core.KindChat {
		return f, ErrNotFound
	}
	if !explicit {
		idx = -1
		for i, seg := range m.Segments {
			if media.IsImageCandidate(seg) {
				if idx >= 0 {
					return f, ErrInvalid
				}
				idx = i
			}
		}
	}
	if idx < 0 || idx >= len(m.Segments) || (m.Segments[idx].Type != "image" && m.Segments[idx].Type != "mface") {
		return f, ErrNotFound
	}
	r, ok, err := store.Get[store.MediaRef](ctx, s.db, "msg_seq=? AND seg_idx=? AND state='saved'", seq, idx)
	if err != nil || !ok {
		return f, ErrNotFound
	}
	mm, ok, err := store.Get[store.Media](ctx, s.db, "med_id=? AND kind='image'", r.MedID)
	if err != nil || !ok || !filename.MatchString(mm.SHA256) || mm.Ext == "" || extensions[mm.MIME] != mm.Ext {
		return f, ErrNotFound
	}
	return media.ResolvedFile{MsgSeq: seq, SegIdx: idx, MedID: mm.ID, Kind: mm.Kind, Path: s.media.Path(mm), SHA256: mm.SHA256}, nil
}

func checkViewed(ctx context.Context, q store.Querier, a SaveChatSpec, f media.ResolvedFile) error {
	host, ok, err := store.Get[store.Message](ctx, q, "msg_seq=? AND chat=? AND kind=? AND recalled_at=0", f.MsgSeq, a.Chat, core.KindChat)
	if err != nil || !ok {
		return ErrNotFound
	}
	direct := f.SegIdx >= 0
	if direct {
		_, ok, err = store.Get[store.MediaRef](ctx, q, "msg_seq=? AND seg_idx=? AND med_id=? AND state='saved'", f.MsgSeq, f.SegIdx, f.MedID)
	} else {
		var ref store.FileRef
		ref, ok, err = store.Get[store.FileRef](ctx, q, "msg_seq=? AND chat=? AND med_id=? AND state='saved'", f.MsgSeq, a.Chat, f.MedID)
		direct = ref.OwnerType == "message_seg"
	}
	if err != nil || !ok {
		return ErrNotFound
	}
	// 单图消息可用旧版 msg 接触记录。多图、视频混排或合并转发必须精确命中 med，防止看一张收另一张。
	keys := []string{"med:" + f.MedID}
	candidates := 0
	for _, seg := range host.Segments {
		if media.IsImageCandidate(seg) || seg.Type == "video" || seg.Type == "file" || seg.Type == "forward" {
			candidates++
		}
	}
	if candidates <= 1 && direct {
		keys = append(keys, fmt.Sprintf("msg:%d", f.MsgSeq))
	}
	_, seen, err := store.Get[store.Injection](ctx, q, "ses_id=? AND kind='tool_media' AND item_key IN ?", a.SesID, keys)
	if err != nil {
		return err
	}
	if a.SesID == "" || !seen {
		return ErrNotViewed
	}
	return nil
}

func (s *Service) SaveFromChat(ctx context.Context, a SaveChatSpec) (store.Sticker, error) {
	var row store.Sticker
	if !s.Enabled() || s.media == nil || a.Chat == "" {
		return row, ErrNotFound
	}
	f, err := s.resolve(ctx, a)
	if err != nil {
		return row, err
	}
	if err := checkViewed(ctx, s.db, a, f); err != nil {
		return row, err
	}
	b, err := readFile(f.Path, s.Config().MaxBytes)
	if err != nil {
		return row, err
	}
	row.Source, row.SourceChat, row.SourceMsgSeq = "agent", a.Chat, f.MsgSeq
	if err := metadata(&row, a.Meaning, a.Tags, a.OCRText); err != nil {
		return row, err
	}
	return s.validateAndSaveBytes(ctx, b, row, func(tx *store.Tx, hash string) error {
		if hash != f.SHA256 || !s.Enabled() {
			return ErrNotFound
		}
		return checkViewed(ctx, tx, a, f)
	})
}

func (s *Service) SaveFromTempFile(ctx context.Context, name, meaning, tags, ocr string) (store.Sticker, error) {
	row := store.Sticker{Source: "maintainer"}
	if !tempFile.MatchString(name) {
		return row, ErrInvalid
	}
	path := filepath.Join(s.dir, name)
	defer os.Remove(path)
	if err := metadata(&row, meaning, tags, ocr); err != nil {
		return row, err
	}
	b, err := readFile(path, s.Config().MaxBytes)
	if err != nil {
		return row, err
	}
	return s.validateAndSaveBytes(ctx, b, row, nil)
}

func (s *Service) validateAndSaveBytes(ctx context.Context, b []byte, row store.Sticker, check func(*store.Tx, string) error) (store.Sticker, error) {
	row.Size = int64(len(b))
	row.MIME = http.DetectContentType(b)
	row.Ext = extensions[row.MIME]
	if row.Size == 0 || row.Size > s.Config().MaxBytes || row.Ext == "" {
		return row, ErrInvalid
	}
	c, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || "image/"+format != row.MIME || c.Width <= 0 || c.Height <= 0 ||
		c.Width > 4096 || c.Height > 4096 || int64(c.Width)*int64(c.Height) > 16_000_000 {
		return row, ErrInvalid
	}
	row.Width, row.Height = c.Width, c.Height
	row.SHA256 = fmt.Sprintf("%x", sha256.Sum256(b))
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return row, err
	}
	tmp, err := os.CreateTemp(s.dir, ".save-*")
	if err != nil {
		return row, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(b)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return row, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	dest := filepath.Join(s.dir, row.SHA256+row.Ext)
	created := false
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if check != nil {
			if err := check(tx, row.SHA256); err != nil {
				return err
			}
		}
		old, ok, err := store.Get[store.Sticker](ctx, tx, "sha256=?", row.SHA256)
		if err != nil {
			return err
		}
		now := s.clock.Now()
		if ok {
			old.Meaning, old.Tags, old.OCRText = row.Meaning, row.Tags, row.OCRText
			row = old
		} else {
			n, err := store.Count[store.Sticker](ctx, tx, "")
			if err != nil {
				return err
			}
			if n >= int64(s.Config().MaxCount) {
				return ErrLibraryFull
			}
			row.ID, row.CreatedAt = core.NewID("stk"), now
		}
		row.UpdatedAt = now
		if err := os.Rename(tmp.Name(), dest); err != nil {
			return err
		}
		created = !ok
		if ok {
			return update(ctx, tx, row)
		}
		if err := store.Insert(ctx, tx, &row); err != nil {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{Module: "06", SubjectType: "sticker", SubjectID: row.ID, Outcome: "saved", Reason: "STICKER_SAVED"})
	})
	if err != nil && created {
		os.Remove(dest)
	}
	return row, err
}
