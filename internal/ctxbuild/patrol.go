package ctxbuild

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// PatrolReadSpec 由主聊恢复方提供冻结的准入代次、本轮序号和处理位置。
// FromSeq 是常规 new_messages 的开区间下界，避免和正常读取重复。
type PatrolReadSpec struct {
	Chat      core.ChatKey
	Session   string
	ChatEpoch int64
	Turn      int64
	FromSeq   int64
	Start     time.Time
	Budget    int
}

type PatrolLine struct {
	Seq      int64
	Ref      string
	Manifest string
	Self     bool
	Text     string
}

// PatrolReadPrototype 只读实验，不接入 Build 或尝试执行。
// Schema 18 原有记录不足：sessions.closed 不能证明独立巡群，清单没有
// chat_epoch，毫秒时间戳也不能证明同毫秒先后。不能从当前群状态反推历史。
// 零 DDL 的条件是 P1d 在同一事务中为每份清单保留一条 context_items 元数据：
// idx=-1, item_kind=route, section=main/transient_chat_check, item_key=chat_epoch,
// item_ref=同群代次内严格递增的轮次序号。旧清单无标记则不猜测。
// 若不采用元数据约定，需在清单持久化 chat_epoch、轨道和严格有序的交付边界。
func (b *Builder) PatrolReadPrototype(ctx context.Context, s PatrolReadSpec) ([]PatrolLine, error) {
	kind, _, err := core.ParseChat(s.Chat)
	if err != nil || kind != core.ChatGroup || s.Session == "" || s.ChatEpoch <= 0 ||
		s.Turn <= 0 || s.FromSeq <= 0 || s.Start.IsZero() || s.Budget <= 0 {
		return nil, nil
	}
	var result []PatrolLine
	err = b.db.View(ctx, func(q store.Querier) error {
		// 先找到这一条仍可恢复的主聊的最后成功交付，冷启动不跨会话补读。
		const delivered = `idx=-1 AND item_kind='route' AND item_key=? AND outcome='included'
			AND CAST(item_ref AS INTEGER)>0 AND CAST(item_ref AS INTEGER)<?
			AND item_ref=CAST(CAST(item_ref AS INTEGER) AS TEXT)
			AND manifest_id IN (SELECT m.manifest_id FROM context_manifests m
				JOIN sessions s ON s.ses_id=m.ses_id AND s.chat=m.chat
				WHERE m.chat=? AND m.delivery='succeeded' AND m.submitted_at>0
				AND m.settled_at>=m.submitted_at AND m.settled_at<=? AND `
		args := []any{itoa(s.ChatEpoch), s.Turn, s.Chat, store.Ms(s.Start)}
		const newest = "CAST(item_ref AS INTEGER) DESC"
		main, err := store.List[store.ManifestItem](ctx, q, newest, 1,
			delivered+"s.ses_id=? AND s.state='active') AND section='main'", append(args, s.Session)...)
		if err != nil || len(main) == 0 {
			return err
		}
		last, err := strconv.ParseInt(main[0].Ref, 10, 64)
		if err != nil {
			return err
		}
		patrols, err := store.List[store.ManifestItem](ctx, q, newest, 0,
			delivered+`s.state='closed') AND section='transient_chat_check' AND CAST(item_ref AS INTEGER)>?`,
			append(args, last)...)
		if err != nil {
			return err
		}

		// 同一快照检查当前消息和发送结果。只接纳能证明是本群实际交付的版本。
		bySeq := make(map[int64]PatrolLine)
		seen := make(map[string]bool)
		for _, marker := range patrols {
			if seen[marker.Ref] {
				return fmt.Errorf("巡群轮次序号重复 %s", marker.Ref)
			}
			seen[marker.Ref] = true
			items, err := store.List[store.ManifestItem](ctx, q, "idx DESC", 0,
				"manifest_id=? AND item_kind IN ('msg','backfill') AND outcome IN ('included','partial') AND delivery_verified=1", marker.ManifestID)
			if err != nil {
				return err
			}
			for _, it := range items {
				seq, err := strconv.ParseInt(it.Key, 10, 64)
				if err != nil || seq <= 0 || seq > s.FromSeq || it.Key != itoa(seq) {
					continue
				}
				if _, exists := bySeq[seq]; exists {
					continue
				}
				m, ok, err := store.Get[store.Message](ctx, q,
					"msg_seq=? AND chat=? AND kind='chat' AND recalled_at=0 AND from_self=0", seq, s.Chat)
				if err != nil {
					return err
				}
				if !ok || it.Ref != msgRef(m) || m.ReceivedAt.After(s.Start) {
					continue
				}
				body := m.Text
				if it.Outcome == "partial" {
					// 片段可能内嵌引用。原型不重放不能独立验证的引用内容。
					if m.ReplyToSeq != 0 || m.ReplyPlatformID != "" {
						continue
					}
					body = it.RenderedExcerpt
				}
				if strings.TrimSpace(body) != "" {
					bySeq[seq] = PatrolLine{seq, it.Ref, marker.ManifestID, false, body}
				}
			}
			// 发送成功响应与回声共用同一 messages 行。仅按此尝试、会话和平台 ID 确认。
			replies, err := store.List[store.Message](ctx, q, "msg_seq DESC", 0,
				`chat=? AND kind='chat' AND from_self=1 AND recalled_at=0 AND msg_seq<=?
				AND received_at<=? AND EXISTS (SELECT 1 FROM outbox o JOIN context_manifests m
				ON o.att_id=m.att_id AND o.ses_id=m.ses_id AND o.chat=m.chat
				WHERE m.manifest_id=? AND o.chat=messages.chat AND o.source='reply'
				AND o.state='sent' AND o.sent_at>0 AND o.sent_at<=?
				AND o.out_id=messages.out_id AND o.platform_message_id=messages.platform_msg_id)`,
				s.Chat, s.FromSeq, store.Ms(s.Start), marker.ManifestID, store.Ms(s.Start))
			if err != nil {
				return err
			}
			for _, m := range replies {
				if strings.TrimSpace(m.Text) != "" {
					bySeq[m.Seq] = PatrolLine{m.Seq, msgRef(m), marker.ManifestID, true, m.Text}
				}
			}
		}
		var lines []PatrolLine
		for _, line := range bySeq {
			lines = append(lines, line)
		}
		sort.Slice(lines, func(i, j int) bool { return lines[i].Seq > lines[j].Seq })
		left := s.Budget
		for _, line := range lines {
			n, err := store.Count[store.ManifestItem](ctx, q, `item_ref=? AND item_kind IN ('msg','backfill')
				AND outcome='included' AND delivery_verified=1 AND manifest_id IN
				(SELECT manifest_id FROM context_manifests WHERE chat=? AND ses_id=? AND delivery='succeeded' AND settled_at<=?)`,
				line.Ref, s.Chat, s.Session, store.Ms(s.Start))
			if err != nil {
				return err
			}
			if n > 0 {
				continue
			}
			source := "巡群"
			if line.Self {
				source = "巡群已发送"
			}
			prefix := "[" + source + " " + line.Ref + "] "
			line.Text = prefix + esc(line.Text) + "\n"
			if Tokens(line.Text) > left {
				if left <= Tokens(prefix+"…\n") {
					break
				}
				line.Text = truncateTokens(line.Text, left-2) + "\n"
			}
			left -= Tokens(line.Text)
			result = append(result, line)
		}
		// 最近优先取舍，按时间正序拼装。
		for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
			result[i], result[j] = result[j], result[i]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
