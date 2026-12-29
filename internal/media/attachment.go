package media

import (
	"context"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

type AttachmentURLResolver interface {
	Resolve(context.Context, onebot.AttachmentQuery) (onebot.ResolvedAttachment, error)
}

type AttachmentIngestSpec struct {
	OwnerType    string
	OwnerID      string
	Chat         core.ChatKey
	MsgSeq       int64
	OrigName     string
	ExpectedKind string
	File         string
	FileID       string
	BusID        string
}

func (a AttachmentIngestSpec) job() job {
	return job{seq: a.MsgSeq, idx: -1, attachment: &a, file: &FileIngestSpec{
		OwnerType: a.OwnerType, OwnerID: a.OwnerID, Chat: a.Chat, MsgSeq: a.MsgSeq,
		OrigName: a.OrigName, ExpectedKind: a.ExpectedKind,
	}}
}

func (s *Service) SetAttachmentResolver(r AttachmentURLResolver) {
	s.clientMu.Lock()
	s.resolver = r
	s.clientMu.Unlock()
}

func (s *Service) attachmentResolver() AttachmentURLResolver {
	s.clientMu.RLock()
	defer s.clientMu.RUnlock()
	return s.resolver
}

func (s *Service) downloadAttachment(ctx context.Context, a AttachmentIngestSpec, limit int64) (downloadedFile, string) {
	resolver := s.attachmentResolver()
	if hint, ok := s.HintURL(a.OwnerID); ok {
		d, reason := s.downloadToTemp(ctx, hint, limit)
		if reason == "" || reason == "too_large" || reason == "write_failed" || resolver == nil || ctx.Err() != nil {
			return d, reason
		}
	}
	if resolver == nil {
		return downloadedFile{}, "no_url"
	}
	segType := "file"
	if a.ExpectedKind == "video" {
		segType = "video"
	}
	resolved, err := resolver.Resolve(ctx, onebot.AttachmentQuery{
		Chat: a.Chat, SegType: segType, File: a.File, FileID: a.FileID, BusID: a.BusID,
	})
	if err != nil {
		return downloadedFile{}, "resolve_failed"
	}
	return s.downloadToTemp(ctx, resolved.URL, limit)
}

// The conditional transition arbitrates between post-commit and on-demand downloads.
func (s *Service) transitionAttachment(ctx context.Context, a AttachmentIngestSpec, from, to string) (bool, error) {
	var changed int64
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		changed, err = store.Update[store.FileRef](ctx, tx, map[string]any{"state": to, "at": store.Ms(s.clock.Now())},
			"owner_type = ? AND owner_id = ? AND chat = ? AND msg_seq = ? AND kind = ? AND state = ?",
			a.OwnerType, a.OwnerID, a.Chat, a.MsgSeq, a.ExpectedKind, from)
		return err
	})
	return changed == 1 && err == nil, err
}

func (s *Service) IngestAttachment(ctx context.Context, a AttachmentIngestSpec) {
	// 视频只在 ViewVideo 核对下载配额后才可排队。
	if a.ExpectedKind == "video" {
		return
	}
	if cap(s.jobs) > 0 && len(s.jobs) == cap(s.jobs) {
		return
	}
	if _, ok := s.HintURL(a.OwnerID); !ok && s.attachmentResolver() == nil {
		return
	}
	if ok, err := s.transitionAttachment(ctx, a, "remote", "pending"); err != nil {
		s.log.Error("附件排队失败", "owner", a.OwnerID, "err", err)
	} else if ok {
		s.queueAttachment(ctx, a)
	}
}

func (s *Service) queueAttachment(ctx context.Context, a AttachmentIngestSpec) {
	select {
	case s.jobs <- a.job():
	default:
		if _, err := s.transitionAttachment(context.WithoutCancel(ctx), a, "pending", "remote"); err != nil {
			s.log.Error("恢复附件远程状态失败", "owner", a.OwnerID, "err", err)
		}
	}
}
