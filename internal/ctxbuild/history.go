package ctxbuild

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// HistorySpec 是一次历史查询（04 §7.2）。聊天唤醒中只查当前会话。
type HistorySpec struct {
	Att, Manifest, TcID string
	Chat                core.ChatKey
	Query               string    // 关键词，全文搜索
	Around              int64     // 某条消息前后
	Before              time.Time // 某个时间之前
	Limit               int       // 最多 20 条
	VisionEnabled       bool      // 当前唤醒/候选是否支持看图（IMG-06）
}

// HistoryMsg 是返回的一条消息。
type HistoryMsg struct {
	Seq     int64
	Text    string
	Partial bool
}

// HistoryResult 是查询结果：按时间顺序；More 表示还有没返回的。
type HistoryResult struct {
	Msgs []HistoryMsg
	More bool
}

// 历史查询的上限 [初始值，04 §11、05 §7.4]：整次 2,000 token（留一点给外层文字），单条 500 token。
const (
	historyTotal = 1900
	historyEach  = 500
	historyMax   = 20
)

// History 查询当前会话的聊天消息并渲染（04 §7.2）。只返回 kind=chat：命令、系统消息、system_suspect 都不返回。
// 返回的消息写入 attempt_refs（本次尝试中可以引用）和清单（backfill：补读，不算她当时就知道）。
func (b *Builder) History(ctx context.Context, spec HistorySpec) (HistoryResult, error) {
	limit := spec.Limit
	if limit <= 0 || limit > historyMax {
		limit = historyMax
	}
	var ms []store.Message
	var err error
	chatOnly := "chat = ? AND kind = ?"
	switch {
	case spec.Around > 0:
		var before, after []store.Message
		// 这条和它之前的占一半（向上取整），之后的占另一半
		if before, err = store.List[store.Message](ctx, b.db, "msg_seq DESC", (limit+1)/2, chatOnly+" AND msg_seq <= ?", string(spec.Chat), string(core.KindChat), spec.Around); err != nil {
			return HistoryResult{}, err
		}
		if after, err = store.List[store.Message](ctx, b.db, "msg_seq", limit/2, chatOnly+" AND msg_seq > ?", string(spec.Chat), string(core.KindChat), spec.Around); err != nil {
			return HistoryResult{}, err
		}
		ms = append(before, after...)
	case spec.Query != "":
		seqs, err := b.db.SearchText(ctx, spec.Chat, spec.Query, 200)
		if err != nil {
			return HistoryResult{}, err
		}
		if len(seqs) > 0 {
			cond := chatOnly + " AND msg_seq IN ?"
			args := []any{string(spec.Chat), string(core.KindChat), seqs}
			if !spec.Before.IsZero() {
				cond += " AND platform_time < ?"
				args = append(args, store.Ms(spec.Before))
			}
			if ms, err = store.List[store.Message](ctx, b.db, "msg_seq DESC", limit+1, cond, args...); err != nil {
				return HistoryResult{}, err
			}
		}
	default:
		cond, args := chatOnly, []any{string(spec.Chat), string(core.KindChat)}
		if !spec.Before.IsZero() {
			cond += " AND platform_time < ?"
			args = append(args, store.Ms(spec.Before))
		}
		if ms, err = store.List[store.Message](ctx, b.db, "msg_seq DESC", limit+1, cond, args...); err != nil {
			return HistoryResult{}, err
		}
	}
	var res HistoryResult
	if spec.Around == 0 && len(ms) > limit {
		ms, res.More = ms[:limit], true
	}
	// 超出总上限时保留离查询点最近的：around 按离那条消息的距离，其他按新的在前；最后按时间顺序渲染
	if spec.Around > 0 {
		dist := func(m store.Message) int64 {
			if d := m.Seq - spec.Around; d >= 0 {
				return d
			}
			return spec.Around - m.Seq
		}
		sort.SliceStable(ms, func(i, j int) bool { return dist(ms[i]) < dist(ms[j]) })
	} else {
		sort.Slice(ms, func(i, j int) bool { return ms[i].Seq > ms[j].Seq })
	}
	src := newSource(ctx, b.db, b.mediaSource(), b.clock.Now())
	seqs := make([]int64, 0, len(ms))
	for _, m := range ms {
		seqs = append(seqs, m.Seq)
	}
	src.preloadMedia(seqs)
	r := &renderer{b: b, src: src, attrMax: b.cfg.AttrMax, visionEnabled: spec.VisionEnabled}
	total := 0
	for _, m := range ms {
		src.msgs[m.Seq] = m
		t, partial := r.msg(m, &clock{}, historyEach, "")
		if total+Tokens(t) > historyTotal {
			res.More = true
			break
		}
		total += Tokens(t)
		res.Msgs = append(res.Msgs, HistoryMsg{Seq: m.Seq, Text: t, Partial: partial})
	}
	sort.Slice(res.Msgs, func(i, j int) bool { return res.Msgs[i].Seq < res.Msgs[j].Seq })
	if len(res.Msgs) == 0 || spec.Att == "" {
		return res, nil
	}
	err = b.db.Write(ctx, func(tx *store.Tx) error {
		idx := 0
		if spec.Manifest != "" {
			n, err := store.Count[store.ManifestItem](ctx, tx, "manifest_id = ?", spec.Manifest)
			if err != nil {
				return err
			}
			idx = int(n)
		}
		for _, h := range res.Msgs {
			if _, err := store.InsertIgnore(ctx, tx, &store.AttemptRef{AttID: spec.Att, MsgSeq: h.Seq, TcID: spec.TcID}); err != nil {
				return err
			}
			if spec.Manifest == "" {
				continue
			}
			outcome := "included"
			if h.Partial {
				outcome = "partial"
			}
			m := src.msgs[h.Seq]
			if err := store.Insert(ctx, tx, &store.ManifestItem{ManifestID: spec.Manifest, Idx: idx, Section: "tool:" + spec.TcID, Kind: "backfill",
				Key: strconv.FormatInt(h.Seq, 10), Ref: msgRef(m), Outcome: outcome, Tokens: Tokens(h.Text)}); err != nil {
				return err
			}
			idx++
		}
		return nil
	})
	return res, err
}
