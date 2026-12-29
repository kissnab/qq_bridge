package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/svg"
	"github.com/kissnab/claude_bridge/internal/store"
)

const UnsafeSVGNote = "该 SVG 包含不安全内容，无法预览"

func isSVG(seg core.Segment) bool {
	return seg.Type == "file" && strings.HasSuffix(strings.ToLower(onebot.Str(seg.Data["name"])), ".svg")
}

func (s *Service) viewSVG(ctx context.Context, m store.Message, idx int) (ViewResult, error) {
	id := fmt.Sprintf("m%d#%d", m.Seq, idx)
	res := ViewResult{MsgSeq: m.Seq, SegIdx: idx, Reason: "MEDIA_UNAVAILABLE"}
	for attempt := 0; ; attempt++ {
		ref, found, err := store.Get[store.FileRef](ctx, s.db,
			"owner_type = ? AND owner_id = ? AND chat = ? AND msg_seq = ? AND kind = ?", "message_seg", id, m.Chat, m.Seq, "svg")
		if err != nil || !found {
			return res, err
		}
		res.MedID = ref.MedID
		switch ref.State {
		case "remote":
			if _, ok := s.HintURL(id); attempt > 0 || !ok && s.attachmentResolver() == nil {
				return res, nil
			}
			d := m.Segments[idx].Data
			a := AttachmentIngestSpec{OwnerType: ref.OwnerType, OwnerID: id, Chat: m.Chat, MsgSeq: m.Seq,
				OrigName: ref.OrigName, ExpectedKind: "svg", File: onebot.Str(d["name"]),
				FileID: onebot.Str(d["file_id"]), BusID: onebot.Str(d["busid"])}
			claimed, err := s.transitionAttachment(ctx, a, "remote", "pending")
			if err != nil {
				return res, err
			}
			if claimed {
				short, cancel := context.WithTimeout(ctx, 4*time.Second)
				s.save(short, a.job())
				timedOut := short.Err() != nil
				cancel()
				if timedOut {
					// A commit may have won the race with the deadline.
					check := context.WithoutCancel(ctx)
					changed, err := s.transitionAttachment(check, a, "pending", "pending")
					if err != nil {
						return res, err
					}
					if changed {
						s.queueAttachment(check, a)
						res.Reason = "MEDIA_PENDING"
						return res, nil
					}
				}
			}
			continue
		case "saved":
			file, reason, err := s.ResolveFileForChat(ctx, m.Chat, ref.MedID)
			if err != nil || reason != "" {
				res.Reason = reason
				return res, err
			}
			if file.Kind != "svg" {
				return res, nil
			}
			// VisibleFile may select a newer occurrence of the same content.
			file.MsgSeq, file.SegIdx = m.Seq, idx
			return s.prepareSVG(ctx, file)
		case "pending":
			if s.clock.Now().Sub(ref.At) < pendingWindow {
				res.Reason = "MEDIA_PENDING"
			}
		case "expired":
			res.Reason = "MEDIA_EXPIRED"
		case "failed":
			switch ref.Reason {
			case "too_large":
				res.Reason = "MEDIA_DECODE_LIMIT"
			case "unsafe_svg":
				res.Note = UnsafeSVGNote
			}
		}
		return res, nil
	}
}

func (s *Service) prepareSVG(ctx context.Context, file ResolvedFile) (ViewResult, error) {
	res := ViewResult{MedID: file.MedID, MsgSeq: file.MsgSeq, SegIdx: file.SegIdx, Reason: "MEDIA_UNAVAILABLE"}
	meta, err := svg.ValidateFile(file.Path)
	if err != nil {
		switch err {
		case svg.ErrTooLarge:
			res.Reason = "MEDIA_DECODE_LIMIT"
		case svg.ErrUnsafeSVG:
			res.Note = UnsafeSVGNote
		}
		return res, nil
	}
	path, w, h, err := s.renderer.RenderToPNG(ctx, file.Path, file.SHA256, meta)
	if err != nil {
		return res, nil
	}
	// Never hold the publication lock while waiting for resvg. If eviction
	// finished during rendering, remove the newly published derivative too.
	s.publishMu.Lock()
	_, exists, err := store.Get[store.Media](ctx, s.db, "sha256 = ?", file.SHA256)
	if err == nil && !exists {
		_ = os.Remove(path)
	}
	s.publishMu.Unlock()
	if err != nil || !exists {
		return res, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return res, nil
	}
	var im *PreparedImage
	if info.Size() > maxEncodedSoft {
		im, res.Reason, err = PrepareImage(path, s.cfg.MaxEdge, s.cfg.JPEGQuality)
		if err != nil || im == nil {
			return res, err
		}
	} else {
		data, err := os.ReadFile(path)
		if err != nil {
			return res, nil
		}
		im = &PreparedImage{Data: data, MIME: "image/png", Width: w, Height: h,
			OrigW: w, OrigH: h, EstTokens: EstimateImageTokens(w, h)}
	}
	text, err := svg.ExtractTextFile(file.Path, 600)
	if err != nil {
		res.Reason = "MEDIA_UNAVAILABLE"
		return res, nil
	}
	res.IsSVG, res.Image, res.ExtraText, res.Reason = true, im, text, ""
	return res, nil
}

func (s *Service) svgCacheDir() string {
	return filepath.Join(s.cfg.CacheDir, "svg")
}

func (s *Service) removeSVGCache(sum string) {
	dir := s.svgCacheDir()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), sum+"_") && strings.HasSuffix(e.Name(), ".png") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (s *Service) cleanupSVGCache(ctx context.Context, now time.Time) {
	dir := s.svgCacheDir()
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		sum, _, ok := strings.Cut(entry.Name(), "_")
		if !ok || len(sum) != 64 || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".png") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		s.publishMu.Lock()
		if info, err := os.Stat(path); err == nil && info.ModTime().Before(now.Add(-time.Hour)) {
			if _, found, err := store.Get[store.Media](ctx, s.db, "sha256 = ?", sum); err == nil && !found {
				_ = os.Remove(path)
			}
		}
		s.publishMu.Unlock()
	}
}
