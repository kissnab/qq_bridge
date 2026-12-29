package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/netutil"
)

type ActionDoer interface {
	Do(ctx context.Context, action string, params any) (Response, error)
}

var _ ActionDoer = (*Client)(nil)

type AttachmentQuery struct {
	Chat    core.ChatKey
	SegType string
	File    string
	FileID  string
	BusID   string
	HintURL string
}

type ResolvedAttachment struct {
	URL    string
	Source string
}

var (
	ErrAttachmentUnavailable = errors.New("attachment unavailable")
	ErrLocalPathForbidden    = errors.New("local attachment path forbidden")
	ErrInlineBase64Forbidden = errors.New("inline base64 attachment forbidden")
)

type AttachmentResolver struct{ Doer ActionDoer }

// 仅记录字段是否存在，避免复制或解码响应中的 Base64 大字符串。
type inlineData bool

func (b *inlineData) UnmarshalJSON(raw []byte) error {
	*b = inlineData(len(raw) > 4 || string(raw) != "null" && string(raw) != `""`)
	return nil
}

type attachmentData struct {
	URL, File string
	Base64    inlineData
}

func attachmentURL(raw, source string) (ResolvedAttachment, error) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(lower, "base64://"):
		return ResolvedAttachment{}, ErrInlineBase64Forbidden
	case !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://"):
		return ResolvedAttachment{}, ErrLocalPathForbidden
	}
	u, err := url.Parse(raw)
	if err != nil || !netutil.ValidPublicURL(u, 4096) {
		return ResolvedAttachment{}, ErrAttachmentUnavailable
	}
	return ResolvedAttachment{URL: raw, Source: source}, nil
}

func (r AttachmentResolver) Resolve(ctx context.Context, q AttachmentQuery) (ResolvedAttachment, error) {
	if q.HintURL != "" {
		return attachmentURL(q.HintURL, "hint")
	}
	if r.Doer == nil {
		return ResolvedAttachment{}, ErrAttachmentUnavailable
	}
	if typ, id, err := core.ParseChat(q.Chat); err == nil && typ == core.ChatGroup && q.SegType == "file" && q.FileID != "" {
		params := map[string]any{"group_id": id, "file_id": q.FileID}
		if q.BusID != "" {
			params["busid"] = q.BusID
		}
		resp, err := r.Doer.Do(ctx, "get_group_file_url", params)
		var data attachmentData
		if err == nil && resp.OK() && json.Unmarshal(resp.Data, &data) == nil {
			if data.URL != "" {
				return attachmentURL(data.URL, "get_group_file_url")
			}
			if data.File != "" {
				return attachmentURL(data.File, "get_group_file_url")
			} else if data.Base64 {
				return ResolvedAttachment{}, ErrInlineBase64Forbidden
			}
		}
		if ctx.Err() != nil {
			return ResolvedAttachment{}, ctx.Err()
		}
	}
	params := map[string]any{}
	switch {
	case q.FileID != "":
		params["file_id"] = q.FileID
	case q.File != "":
		params["file"] = q.File
	default:
		return ResolvedAttachment{}, ErrAttachmentUnavailable
	}
	resp, err := r.Doer.Do(ctx, "get_file", params)
	if err != nil {
		if ctx.Err() != nil {
			return ResolvedAttachment{}, ctx.Err()
		}
		return ResolvedAttachment{}, ErrAttachmentUnavailable
	}
	var data attachmentData
	if !resp.OK() || json.Unmarshal(resp.Data, &data) != nil {
		return ResolvedAttachment{}, ErrAttachmentUnavailable
	}
	for _, raw := range []string{data.URL, data.File} {
		if raw != "" {
			return attachmentURL(raw, "get_file")
		}
	}
	if data.Base64 {
		return ResolvedAttachment{}, ErrInlineBase64Forbidden
	}
	return ResolvedAttachment{}, ErrAttachmentUnavailable
}
