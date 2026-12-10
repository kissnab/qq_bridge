package replay

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

// replayMediaSource 同时实现 ctxbuild.MediaStatusSource 与 media.Viewer，
// 严格仅从当前回放空间的 sample_media 映射读文件，绝不触碰生产 data/media/（IMG-02）。
type replayMediaSource struct {
	db          *store.DB
	files       map[media.RefKey]string // (space_msg_seq, seg_idx) -> 样例文件绝对路径（空串表示样例缺文件）
	maxEdge     int
	jpegQuality int
}

func (r *replayMediaSource) BatchStatus(_ context.Context, seqs []int64, _ time.Time) (map[ctxbuild.MediaRefKey]ctxbuild.MediaState, error) {
	out := make(map[ctxbuild.MediaRefKey]ctxbuild.MediaState)
	if r == nil || len(seqs) == 0 {
		return out, nil
	}
	want := make(map[int64]bool, len(seqs))
	for _, seq := range seqs {
		want[seq] = true
	}
	for k, path := range r.files {
		if !want[k.Seq] {
			continue
		}
		if path != "" {
			out[ctxbuild.MediaRefKey{Seq: k.Seq, SegIdx: k.SegIdx}] = ctxbuild.MediaSaved
		} else {
			out[ctxbuild.MediaRefKey{Seq: k.Seq, SegIdx: k.SegIdx}] = ctxbuild.MediaFailed
		}
	}
	return out, nil
}

func (r *replayMediaSource) View(ctx context.Context, spec media.ViewSpec) (media.ViewResult, error) {
	seq, segIdx, hasIdx, err := media.ParseRef(spec.Ref)
	if err != nil {
		return media.ViewResult{ArgErr: err.Error()}, nil
	}
	if r == nil || r.db == nil {
		return media.ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_VISIBLE"}, nil
	}
	m, err := r.db.GetMessage(ctx, seq)
	if err != nil || m.Chat != spec.Chat || m.Kind != core.KindChat || !m.RecalledAt.IsZero() {
		return media.ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_VISIBLE"}, nil
	}
	if hasIdx {
		if segIdx < 0 || segIdx >= len(m.Segments) || m.Segments[segIdx].Type != "image" {
			return media.ViewResult{MsgSeq: seq, SegIdx: segIdx, ArgErr: fmt.Sprintf("m%d#%d 不是图片段", seq, segIdx)}, nil
		}
	} else {
		var idxs []int
		for i, seg := range m.Segments {
			if seg.Type == "image" {
				idxs = append(idxs, i)
			}
		}
		switch len(idxs) {
		case 0:
			return media.ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_FOUND"}, nil
		case 1:
			segIdx = idxs[0]
		default:
			return media.ViewResult{MsgSeq: seq, ArgErr: fmt.Sprintf("m%d 里有多张图，请用 m%d#序号 指定要看哪张", seq, seq)}, nil
		}
	}

	path, ok := r.files[media.RefKey{Seq: seq, SegIdx: segIdx}]
	if !ok || path == "" {
		return media.ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: "MEDIA_UNAVAILABLE", Note: "这张图当时没保存下来，看不到了。"}, nil
	}
	if _, err := os.Stat(path); err != nil {
		return media.ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: "MEDIA_UNAVAILABLE", Note: "这张图当时没保存下来，看不到了。"}, nil
	}
	prep, reason, err := media.PrepareImage(path, r.maxEdge, r.jpegQuality)
	if err != nil {
		return media.ViewResult{}, err
	}
	if reason != "" {
		return media.ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: reason, Note: "这张图暂时无法查看。"}, nil
	}
	return media.ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: fmt.Sprintf("smp_%d_%d", seq, segIdx), Image: prep}, nil
}
