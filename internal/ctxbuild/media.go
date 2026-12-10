package ctxbuild

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
)

// MediaState 表示一条消息中某个图片段当前的可见状态（10 §4.2）。
type MediaState string

const (
	MediaSaved   MediaState = "saved"
	MediaPending MediaState = "pending"
	MediaFailed  MediaState = "failed"
	MediaExpired MediaState = "expired"
)

// MediaRefKey 标识消息顶层 segments 数组的零基下标。
type MediaRefKey struct {
	Seq    int64
	SegIdx int
}

// MediaStatusSource 为主上下文、history_search 与 replyRef 提供统一的媒体状态查询（IMG-02、IMG-06）。
type MediaStatusSource interface {
	BatchStatus(ctx context.Context, seqs []int64, now time.Time) (map[MediaRefKey]MediaState, error)
}

const mediaPendingWindow = 60 * time.Second

type dbMediaStatus struct {
	db *store.DB
}

func (d dbMediaStatus) BatchStatus(ctx context.Context, seqs []int64, now time.Time) (map[MediaRefKey]MediaState, error) {
	out := make(map[MediaRefKey]MediaState)
	if len(seqs) == 0 || d.db == nil {
		return out, nil
	}
	refs, err := store.List[store.MediaRef](ctx, d.db, "", 0, "msg_seq IN ?", seqs)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		switch r.State {
		case "saved":
			out[MediaRefKey{Seq: r.MsgSeq, SegIdx: r.SegIdx}] = MediaSaved
		case "expired":
			out[MediaRefKey{Seq: r.MsgSeq, SegIdx: r.SegIdx}] = MediaExpired
		default:
			out[MediaRefKey{Seq: r.MsgSeq, SegIdx: r.SegIdx}] = MediaFailed
		}
	}
	return out, nil
}
