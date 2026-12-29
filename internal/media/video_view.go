package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/video"
	"github.com/kissnab/claude_bridge/internal/store"
)

const (
	videoPromptVersion     = "video_v1"
	VideoDisabledNote      = "未启用视频解析角色"
	VideoDownloadLimitNote = "今日视频解析下载次数已达上限"
	VideoBudgetNote        = "今日视频解析额度不足"
)

type VideoAnalysisInput struct {
	MP4Path    string
	DurationMs int64
	HasAudio   bool
}
type VideoAnalysisOutput struct{ Summary, RoleKey string }
type VideoAnalyzer interface {
	Enabled() bool
	ActiveRoleKey() string
	AnalyzeVideo(context.Context, VideoAnalysisInput) (VideoAnalysisOutput, core.ReasonCode, string, error)
}
type VideoViewResult struct {
	MsgSeq         int64
	SegIdx         int
	MedID, Summary string
	DurationMs     int64
	HasAudio       bool
	Reason         core.ReasonCode
	Note, ArgErr   string
}

func (s *Service) SetVideoAnalyzer(a VideoAnalyzer) {
	s.clientMu.Lock()
	s.analyzer = a
	s.clientMu.Unlock()
}
func (s *Service) videoAnalyzer() VideoAnalyzer {
	if s == nil {
		return nil
	}
	s.clientMu.RLock()
	defer s.clientMu.RUnlock()
	return s.analyzer
}
func (s *Service) VideoEnabled() bool {
	a := s.videoAnalyzer()
	return a != nil && a.Enabled()
}

const visibleVideoMessage = "msg_seq=? AND chat=? AND kind=? AND recalled_at=0 AND chat IN (SELECT chat FROM chats WHERE status='active')"

func (s *Service) videoVisible(ctx context.Context, q store.Querier, a AttachmentIngestSpec) (bool, error) {
	n, err := store.Count[store.Message](ctx, q, visibleVideoMessage, a.MsgSeq, a.Chat, core.KindChat)
	return n == 1, err
}

// Count only successful remote -> pending claims, never cache hits or duplicate requests.
func (s *Service) claimVideo(ctx context.Context, a AttachmentIngestSpec) (claimed, limited bool, err error) {
	s.videoQuotaMu.Lock()
	defer s.videoQuotaMu.Unlock()
	day := s.clock.Now().In(time.Local).Format("2006-01-02")
	if day != s.videoDay {
		s.videoDay, s.videoTotal, s.videoChats = day, 0, make(map[core.ChatKey]int)
	}
	if s.videoTotal >= s.cfg.VideoDailyGlobal || s.videoChats[a.Chat] >= s.cfg.VideoDailyPerChat {
		return false, true, nil
	}
	claimed, err = s.transitionAttachment(ctx, a, "remote", "pending")
	if claimed {
		s.videoTotal++
		s.videoChats[a.Chat]++
	}
	return claimed, false, err
}

func (s *Service) downloadVideo(ctx context.Context, a AttachmentIngestSpec, d map[string]any) (core.ReasonCode, string, error) {
	if size, _ := strconv.ParseInt(onebot.Str(d["file_size"]), 10, 64); size > s.cfg.VideoMaxBytes {
		err := s.db.Write(ctx, func(tx *store.Tx) error {
			_, err := store.Update[store.FileRef](ctx, tx, map[string]any{"state": "failed", "reason": "too_large", "at": store.Ms(s.clock.Now())},
				"owner_type=? AND owner_id=? AND chat=? AND kind='video' AND state='remote'", a.OwnerType, a.OwnerID, a.Chat)
			return err
		})
		return "MEDIA_DECODE_LIMIT", "", err
	}
	if _, ok := s.HintURL(a.OwnerID); !ok && s.attachmentResolver() == nil {
		return "MEDIA_UNAVAILABLE", "", nil
	}
	claimed, limited, err := s.claimVideo(ctx, a)
	if err != nil {
		return "", "", err
	}
	if limited {
		return "MEDIA_UNAVAILABLE", VideoDownloadLimitNote, nil
	}
	if !claimed {
		return "", "", nil
	}
	short, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	s.save(short, a.job())
	if short.Err() != nil {
		check := context.WithoutCancel(ctx)
		pending, err := s.transitionAttachment(check, a, "pending", "pending")
		if err != nil {
			return "", "", err
		}
		if pending {
			s.queueAttachment(check, a)
			return "MEDIA_PENDING", "", nil
		}
	}
	return "", "", nil
}

func (s *Service) ViewVideo(ctx context.Context, spec ViewSpec) (VideoViewResult, error) {
	r := VideoViewResult{Reason: "MEDIA_NOT_VISIBLE", SegIdx: -1}
	analyzer := s.videoAnalyzer()
	if analyzer == nil || !analyzer.Enabled() {
		r.Reason, r.Note = "MEDIA_UNAVAILABLE", VideoDisabledNote
		return r, nil
	}
	id := strings.TrimSpace(spec.Ref)
	byID := strings.HasPrefix(id, "med_")
	owner := id
	if byID {
		ref, ok, err := store.Get[store.FileRef](ctx, s.db,
			"owner_type='message_seg' AND chat=? AND med_id=? AND kind='video' AND msg_seq IN (SELECT msg_seq FROM messages WHERE chat=? AND kind=? AND recalled_at=0)", spec.Chat, id, spec.Chat, core.KindChat)
		if err != nil || !ok {
			return r, err
		}
		owner = ref.OwnerID
	}
	seq, idx, hasIdx, err := ParseRef(owner)
	if err != nil {
		r.ArgErr = "视频编号应为 med_xxx、m1234 或 m1234#0"
		return r, nil
	}
	m, ok, err := store.Get[store.Message](ctx, s.db, visibleVideoMessage, seq, spec.Chat, core.KindChat)
	if err != nil || !ok {
		return r, err
	}
	if !hasIdx {
		idx = -1
		for i, seg := range m.Segments {
			if seg.Type != "video" {
				continue
			}
			if idx >= 0 {
				r.ArgErr = "消息含多个视频，请指定段号"
				return r, nil
			}
			idx = i
		}
	}
	if idx < 0 || idx >= len(m.Segments) || m.Segments[idx].Type != "video" {
		r.ArgErr = "没有对应的视频段"
		return r, nil
	}
	r.MsgSeq, r.SegIdx = seq, idx
	owner = fmt.Sprintf("m%d#%d", seq, idx)
	for attempt := 0; ; attempt++ {
		ref, ok, err := store.Get[store.FileRef](ctx, s.db, "owner_type='message_seg' AND owner_id=? AND chat=? AND msg_seq=? AND kind='video'", owner, m.Chat, seq)
		if err != nil || !ok || byID && ref.MedID != id {
			return r, err
		}
		r.MedID, r.Reason = ref.MedID, "MEDIA_UNAVAILABLE"
		d := m.Segments[idx].Data
		a := AttachmentIngestSpec{OwnerType: ref.OwnerType, OwnerID: owner, Chat: m.Chat, MsgSeq: seq, ExpectedKind: "video", OrigName: ref.OrigName,
			File: onebot.Str(d["file"]), FileID: onebot.Str(d["file_id"]), BusID: onebot.Str(d["busid"])}
		switch ref.State {
		case "remote":
			if attempt > 0 {
				return r, nil
			}
			reason, note, err := s.downloadVideo(ctx, a, d)
			if err != nil || reason != "" {
				r.Reason, r.Note = reason, note
				return r, err
			}
			continue
		case "pending":
			if s.clock.Now().Sub(ref.At) < pendingWindow {
				r.Reason = "MEDIA_PENDING"
			}
		case "expired":
			r.Reason = "MEDIA_EXPIRED"
		case "failed":
			if ref.Reason == "too_large" {
				r.Reason = "MEDIA_DECODE_LIMIT"
			}
		case "saved":
			med, found, err := store.Get[store.Media](ctx, s.db, "med_id=? AND kind='video'", ref.MedID)
			if err != nil || !found {
				return r, err
			}
			if med.Size > s.cfg.VideoMaxBytes {
				r.Reason = "MEDIA_DECODE_LIMIT"
				return r, nil
			}
			return s.summarizeVideo(ctx, a, med, analyzer, r)
		}
		return r, nil
	}
}

// Serialize work for identical content. Never hold publishMu across processes or model calls.
func (s *Service) summarizeVideo(ctx context.Context, a AttachmentIngestSpec, med store.Media, analyzer VideoAnalyzer, r VideoViewResult) (VideoViewResult, error) {
	done := make(chan struct{})
	for {
		current, loaded := s.videoWork.LoadOrStore(med.SHA256, done)
		if !loaded {
			break
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-current.(chan struct{}):
		}
	}
	defer func() { s.videoWork.Delete(med.SHA256); close(done) }()
	key := analyzer.ActiveRoleKey()
	if key == "" {
		r.Note = VideoDisabledNote
		return r, nil
	}
	const match = "sha256=? AND role_key=? AND prompt_ver=?"
	cached, hit, err := store.Get[store.MediaSummary](ctx, s.db, match, med.SHA256, key, videoPromptVersion)
	if err != nil {
		return r, err
	}
	if hit {
		err = s.db.Write(ctx, func(tx *store.Tx) error {
			visible, err := s.videoReady(ctx, tx, a, med)
			if err != nil || !visible {
				return err
			}
			n, err := store.Update[store.MediaSummary](ctx, tx, map[string]any{"last_used_at": store.Ms(s.clock.Now())}, match, med.SHA256, key, videoPromptVersion)
			if err == nil && n == 1 {
				r.Summary, r.DurationMs, r.HasAudio, r.Reason = cached.Summary, cached.DurationMs, cached.HasAudio, ""
			}
			return err
		})
		return r, err
	}
	info, err := os.Lstat(s.Path(med))
	if err != nil || !info.Mode().IsRegular() {
		r.Reason = "MEDIA_FILE_MISSING"
		return r, nil
	}
	if info.Size() > s.cfg.VideoMaxBytes {
		r.Reason = "MEDIA_DECODE_LIMIT"
		return r, nil
	}
	p, err := s.probeVideo(ctx, med)
	if err != nil {
		return r, err
	}
	if p.State != "ok" {
		if p.Reason == video.ErrTooLarge.Error() || p.Reason == video.ErrTooLong.Error() {
			r.Reason = "MEDIA_DECODE_LIMIT"
		}
		return r, nil
	}
	path, _, err := s.transcoder.Transcode480p(ctx, s.Path(med), med.SHA256)
	if err != nil {
		if err == video.ErrEncodedTooLarge {
			r.Reason = "MEDIA_ENCODE_TOO_LARGE"
		}
		return r, ctx.Err()
	}
	defer os.Remove(path)
	if ok, err := s.videoReady(ctx, s.db, a, med); err != nil || !ok {
		return r, err
	}
	out, reason, note, err := analyzer.AnalyzeVideo(ctx, VideoAnalysisInput{MP4Path: path, DurationMs: p.DurationMs, HasAudio: p.HasAudio})
	if err != nil || reason != "" {
		r.Reason, r.Note = reason, note
		return r, err
	}
	if out.RoleKey == "" || strings.TrimSpace(out.Summary) == "" {
		return r, nil
	}
	now := s.clock.Now()
	summary := store.MediaSummary{SHA256: med.SHA256, RoleKey: out.RoleKey,
		PromptVer: videoPromptVersion, Summary: out.Summary, DurationMs: p.DurationMs, HasAudio: p.HasAudio,
		CreatedAt: now, LastUsedAt: now}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if ok, err := s.videoReady(ctx, tx, a, med); err != nil || !ok {
			return err
		}
		if err := store.Put(ctx, tx, &summary); err != nil {
			return err
		}
		r.Summary, r.DurationMs, r.HasAudio, r.Reason = summary.Summary, p.DurationMs, p.HasAudio, ""
		return nil
	})
	return r, err
}

func (s *Service) videoReady(ctx context.Context, q store.Querier, a AttachmentIngestSpec, med store.Media) (bool, error) {
	if ok, err := s.videoVisible(ctx, q, a); err != nil || !ok {
		return false, err
	}
	n, err := store.Count[store.FileRef](ctx, q,
		"owner_type=? AND owner_id=? AND chat=? AND msg_seq=? AND state='saved' AND kind='video' AND med_id=? AND med_id IN (SELECT med_id FROM media WHERE sha256=? AND kind='video')",
		a.OwnerType, a.OwnerID, a.Chat, a.MsgSeq, med.ID, med.SHA256)
	return n == 1, err
}

func (s *Service) probeVideo(ctx context.Context, med store.Media) (store.MediaProbe, error) {
	p, ok, err := store.Get[store.MediaProbe](ctx, s.db, "med_id=?", med.ID)
	if err != nil || ok {
		return p, err
	}
	v, probeErr := (video.Prober{FFprobeBin: s.cfg.FFprobeBin}).Probe(ctx, s.Path(med))
	p = store.MediaProbe{MedID: med.ID, Format: v.Format, VideoCodec: v.VideoCodec, AudioCodec: v.AudioCodec,
		DurationMs: v.DurationMs, DisplayWidth: v.DisplayWidth, DisplayHeight: v.DisplayHeight, Rotation: v.Rotation,
		HasAudio: v.HasAudio, ProbedAt: s.clock.Now(), State: "ok"}
	if probeErr != nil {
		p.State, p.Reason = "rejected", probeErr.Error()
		// Retry transient failures after the tool becomes available again.
		if probeErr != video.ErrInvalidVideo && probeErr != video.ErrTooLarge && probeErr != video.ErrTooLong {
			return p, ctx.Err()
		}
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if _, found, err := store.Get[store.Media](ctx, tx, "med_id=?", med.ID); err != nil || !found {
			p.State = "expired"
			return err
		}
		return store.Put(ctx, tx, &p)
	})
	return p, err
}

func (s *Service) removeVideoCache(sum string) {
	dir := s.transcoder.CacheDir
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), sum+"_") && strings.HasSuffix(e.Name(), ".mp4") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (s *Service) cleanupVideoCache(ctx context.Context, now time.Time) {
	dir := s.transcoder.CacheDir
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(now.Add(-time.Hour)) {
			continue
		}
		if e.IsDir() && strings.HasPrefix(e.Name(), ".tmp-") {
			_ = os.RemoveAll(path)
			continue
		}
		sum, _, ok := strings.Cut(e.Name(), "_")
		if !ok || len(sum) != 64 || e.IsDir() || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		// 排除同一内容正在使用或刚刚发布的副本。
		done := make(chan struct{})
		if _, busy := s.videoWork.LoadOrStore(sum, done); !busy {
			if cur, err := os.Lstat(path); err == nil && os.SameFile(cur, info) {
				_ = os.Remove(path)
			}
			s.videoWork.Delete(sum)
			close(done)
		}
	}
}
