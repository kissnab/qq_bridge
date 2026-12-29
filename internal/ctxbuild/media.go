package ctxbuild

import (
	"context"
	"fmt"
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

// preloadFiles 只读当前生产库的引用。回放使用独立的 MediaStatusSource。
func (s *source) preloadFiles(seqs []int64) {
	d, ok := s.media.(dbMediaStatus)
	if !ok || d.db == nil {
		return
	}
	refs, err := store.List[store.FileRef](s.ctx, d.db, "", 0, "msg_seq IN ? AND owner_type IN ?", seqs, []string{"forward_node", "message_seg"})
	if err != nil {
		return
	}
	for _, ref := range refs {
		if ref.OwnerType == "message_seg" {
			s.segFiles[ref.OwnerID] = ref
		} else {
			s.forwardFiles[ref.OwnerID] = ref
		}
	}
}

func (s *source) segFile(m store.Message, segIdx int) (store.FileRef, bool) {
	if !s.mediaLoaded[m.Seq] {
		s.preloadMedia([]int64{m.Seq})
	}
	ref, ok := s.segFiles[fmt.Sprintf("m%d#%d", m.Seq, segIdx)]
	if !ok || ref.MsgSeq != m.Seq || ref.Chat != m.Chat || !m.RecalledAt.IsZero() {
		return store.FileRef{}, false
	}
	if ref.State == "pending" && s.now.Sub(ref.At) >= mediaPendingWindow {
		ref.State, ref.Reason = "failed", "timeout"
	}
	return ref, true
}

func (s *source) forwardFile(m store.Message, ownerID string) (MediaState, string) {
	if !s.mediaLoaded[m.Seq] {
		s.preloadMedia([]int64{m.Seq})
	}
	ref, ok := s.forwardFiles[ownerID]
	if !ok || ref.MsgSeq != m.Seq || ref.Chat != m.Chat || !m.RecalledAt.IsZero() {
		return MediaFailed, ""
	}
	if ref.State == "pending" && s.now.Sub(ref.At) >= mediaPendingWindow {
		return MediaFailed, ""
	}
	return MediaState(ref.State), ref.MedID
}

func (s *source) sticker(m store.Message, idx int) (store.StickerMatch, bool) {
	if s == nil || s.stickers == nil || !m.RecalledAt.IsZero() {
		return store.StickerMatch{}, false
	}
	if !s.mediaLoaded[m.Seq] {
		s.preloadMedia([]int64{m.Seq})
	}
	match, ok := s.stickers[MediaRefKey{Seq: m.Seq, SegIdx: idx}]
	return match, ok
}
