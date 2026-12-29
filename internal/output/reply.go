package output

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type StickerSender interface {
	LoadForSend(context.Context, string) (store.Sticker, []byte, error)
	MarkUsed(context.Context, string)
}

func (s *Sender) SetStickers(lib StickerSender) { s.stickers = lib }

// SentNotifier 是 02 的回调：她的一条回复发出时调用一次（06 §5.4、02 §2）。
type SentNotifier interface {
	OnSent(ctx context.Context, chat core.ChatKey, outID, wakeKind string, sentAt time.Time)
}

// SetNotifier 接上 02。
func (s *Sender) SetNotifier(n SentNotifier) { s.notifier = n }

// Kick 实现 wake.Stager：发布之后立即检查一次发送队列。
func (s *Sender) Kick() { s.kick() }

// typing 是打字延迟：每字 0.15 秒，最多 3 秒（06 §5.2）。
func typing(text string) time.Duration {
	d := time.Duration(utf8.RuneCountInString(text)) * 150 * time.Millisecond
	if d > 3*time.Second {
		d = 3 * time.Second
	}
	return d
}

// Stage 实现 wake.Stager：在发布事务中把回复写成待发消息（06 §2）。只能发往这次唤醒所属的会话。
func (s *Sender) Stage(ctx context.Context, tx *store.Tx, in wake.StageInput) (int, error) {
	if core.QQForbidden(ctx) || in.Kind == core.JobFreeTime {
		err := tx.AuditDecision(ctx, store.Decision{Module: "06", SubjectType: "wake", SubjectID: in.Wak,
			Outcome: "blocked", Reason: "FREE_TIME_EGRESS_BLOCKED"})
		return 0, errors.Join(errors.New("内部任务禁止 QQ 外发"), err)
	}
	now := s.clock.Now()
	typ, _, _ := core.ParseChat(in.Chat)
	expire := 2 * time.Minute // 06 §5.5
	if typ == core.ChatPrivate {
		expire = 5 * time.Minute
	}
	n := 0
	add := func(kind, text, title string, quote int64) error {
		o := store.Outbox{ID: core.NewID("out"), Source: "reply", WakID: in.Wak, AttID: in.Att, BatID: in.Bat, SesID: in.Ses, Chat: in.Chat, Ordinal: n,
			Kind: kind, Text: text, LongTitle: title, QuoteSeq: quote, State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(expire)}
		if n == 0 {
			// 第一条：打字延迟再扣除从触发消息到发布已经过去的时间（06 §5.2）
			d := typing(text)
			if kind == "long" {
				d = 2 * time.Second
			}
			if !in.TriggerAt.IsZero() {
				d -= now.Sub(in.TriggerAt)
			}
			if d > 0 {
				o.NextAttemptAt = now.Add(d)
			}
		}
		n++
		return store.Insert(ctx, tx, &o)
	}
	if in.Reply.Silent {
		return 0, nil
	}
	for _, note := range in.Reply.Notes {
		if note == "STICKER_LIMITED" {
			if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "06", SubjectType: "attempt", SubjectID: in.Att, Outcome: "skipped", Reason: "STICKER_LIMITED"}); err != nil {
				return 0, err
			}
		}
	}
	for _, m := range in.Reply.Messages {
		if m.StickerID != "" {
			_, ok, err := store.Get[store.Sticker](ctx, tx, "stk_id = ?", m.StickerID)
			if err != nil {
				return 0, err
			}
			if !ok || s.stickers == nil {
				if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "06", SubjectType: "attempt", SubjectID: in.Att, Outcome: "skipped", Reason: "STICKER_NOT_FOUND"}); err != nil {
					return 0, err
				}
				continue
			}
			if err := add("sticker", m.StickerID, "", m.QuoteOf); err != nil {
				return 0, err
			}
			continue
		}
		if err := add("text", m.Text, "", m.QuoteOf); err != nil {
			return 0, err
		}
	}
	if lf := in.Reply.LongForm; lf != nil {
		text := lf.Body
		if lf.Title != "" {
			text = lf.Title + "\n\n" + lf.Body
		}
		if err := add("long", text, lf.Title, 0); err != nil {
			return 0, err
		}
	}
	if n > 0 {
		for _, d := range in.Deps {
			if _, err := store.InsertIgnore(ctx, tx, &store.OutboxDep{AttID: in.Att, DepOutID: d}); err != nil {
				return 0, err
			}
		}
		if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "06", SubjectType: "attempt", SubjectID: in.Att, Outcome: "staged", Reason: "SEND_STAGED",
			Detail: map[string]any{"messages": n, "deps": len(in.Deps)}}); err != nil {
			return 0, err
		}
	}
	return n, nil
}

var (
	mdBold  = regexp.MustCompile(`\*\*(.+?)\*\*|__(.+?)__`)
	mdItal  = regexp.MustCompile(`(^|[^*])\*([^*\n]+)\*`)
	mdCode  = regexp.MustCompile("`([^`\n]+)`")
	mdHead  = regexp.MustCompile(`(?m)^#{1,6}\s+`)
	mdList  = regexp.MustCompile(`(?m)^\s*[-*]\s+`)
	mdFence = regexp.MustCompile("(?m)^```.*$")
)

// tidy 去掉 Markdown 格式（06 §3）：加粗、斜体、行内代码的标记，标题的 #，列表符号，代码块的围栏。
func tidy(s string) string {
	s = mdFence.ReplaceAllString(s, "")
	s = mdBold.ReplaceAllString(s, "$1$2")
	s = mdItal.ReplaceAllString(s, "$1$2")
	s = mdCode.ReplaceAllString(s, "$1")
	s = mdHead.ReplaceAllString(s, "")
	s = mdList.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

// depState 检查一条回复的依赖（06 §6）：同一次回复中前面的消息，以及 outbox_deps 中的消息。
// 返回 "send"、"wait" 或 "cancel"。
func (s *Sender) depState(ctx context.Context, o store.Outbox) string {
	if o.Source != "reply" {
		return "send"
	}
	var ids []string
	prev, _ := store.List[store.Outbox](ctx, s.db, "ordinal", 0, "att_id = ? AND ordinal < ?", o.AttID, o.Ordinal)
	deps, _ := store.List[store.OutboxDep](ctx, s.db, "", 0, "att_id = ?", o.AttID)
	for _, d := range deps {
		ids = append(ids, d.DepOutID)
	}
	others, _ := store.List[store.Outbox](ctx, s.db, "", 0, "out_id IN ?", ids)
	wait := false
	for _, d := range append(prev, others...) {
		switch d.State {
		case store.OutSent:
		case store.OutPending, store.OutSending:
			wait = true
		case store.OutUnknown:
			if d.ConfirmClosedAt.IsZero() {
				wait = true
			} else {
				return "cancel"
			}
		default: // failed、blocked、expired、cancelled
			return "cancel"
		}
	}
	if wait {
		return "wait"
	}
	return "send"
}

// cancelRest 取消这条以及同一回复中还没发出的消息（06 §6：可传递，依赖它们的回复在各自发送前也会被取消）。
func (s *Sender) cancelRest(ctx context.Context, o store.Outbox) {
	rest, _ := store.List[store.Outbox](ctx, s.db, "ordinal", 0, "att_id = ? AND ordinal >= ? AND state = ?", o.AttID, o.Ordinal, string(store.OutPending))
	for _, r := range rest {
		s.finish(ctx, r, store.OutPending, store.OutCancelled, "SEND_DEP_CANCELLED")
	}
}

// longImage 是长内容的默认方式：文转图（06 §4.2）。一条消息含 1–2 个 image 段，只有一个发送动作（06 §4.1）。
// 渲染失败、字体缺失或两张放不下时返回 false，调用方改用合并转发（06 §4.4）。
func (s *Sender) longImage(o store.Outbox, text string, typ core.ChatType, target int64) (string, map[string]any, []string, bool) {
	if s.img == nil {
		return "", nil, nil, false
	}
	body := text
	if o.LongTitle != "" {
		if _, rest, ok := strings.Cut(text, "\n\n"); ok {
			body = rest
		}
	}
	pages, err := s.img.Render(o.LongTitle, body)
	if err != nil {
		s.log.Warn("文转图失败，改用合并转发", "out", o.ID, "err", err)
		return "", nil, nil, false
	}
	var msg []map[string]any
	var ids []string
	for _, p := range pages {
		h := sha256.Sum256(p)
		id := hex.EncodeToString(h[:])
		if s.mediaDir != "" { // 保存一份，sha256 命名；来源指向这条待发消息（outbox.media_ids）
			if err := os.MkdirAll(s.mediaDir, 0o700); err == nil {
				_ = os.WriteFile(filepath.Join(s.mediaDir, id+".png"), p, 0o600)
			}
		}
		ids = append(ids, id)
		msg = append(msg, map[string]any{"type": "image", "data": map[string]any{"file": "base64://" + base64.StdEncoding.EncodeToString(p)}})
	}
	action, params := "send_private_msg", map[string]any{"user_id": target, "message": msg}
	if typ == core.ChatGroup {
		action, params = "send_group_msg", map[string]any{"group_id": target, "message": msg}
	}
	return action, params, ids, true
}

// replyPayload 组装她的回复的消息段（06 §5.4 第 2 步）。长内容先试文转图，不行再用合并转发（06 §4.4）；方式在发送前确定并记下。
func (s *Sender) replyPayload(ctx context.Context, o store.Outbox, text string, typ core.ChatType, target int64) (string, map[string]any, []core.Segment) {
	if o.Kind == "long" {
		seg := []core.Segment{{Type: "long", Data: map[string]any{"title": o.LongTitle, "text": text}}} // 她自己的记录里是全文（04 §4.2）
		// 方式一旦记下就不再重选：频率限制重试、图片类失败之后都按记下的方式发（评审 C-12）
		if o.LongMode != "forward" {
			if action, params, ids, ok := s.longImage(o, text, typ, target); ok {
				seg[0].Data["mode"] = "image"
				s.setLongMode(ctx, o, "image", ids, "")
				return action, params, seg
			}
			s.setLongMode(ctx, o, "forward", nil, "SEND_LONG_IMAGE_FAILED")
		}
		seg[0].Data["mode"] = "forward"
		paras := strings.Split(text, "\n\n")
		for len(paras) > 100 { // 段落多于 100 个时，相邻的段落合并到同一个节点中
			var merged []string
			for i := 0; i < len(paras); i += 2 {
				if i+1 < len(paras) {
					merged = append(merged, paras[i]+"\n\n"+paras[i+1])
				} else {
					merged = append(merged, paras[i])
				}
			}
			paras = merged
		}
		var nodes []map[string]any
		for _, p := range paras {
			if strings.TrimSpace(p) == "" {
				continue
			}
			nodes = append(nodes, map[string]any{"type": "node", "data": map[string]any{"user_id": s.id.SelfQQ, "nickname": "c小姐",
				"content": []map[string]any{{"type": "text", "data": map[string]any{"text": p}}}}})
		}
		action, params := "send_private_forward_msg", map[string]any{"user_id": target, "messages": nodes}
		if typ == core.ChatGroup {
			action, params = "send_group_forward_msg", map[string]any{"group_id": target, "messages": nodes}
		}
		return action, params, seg
	}
	var msg []map[string]any
	var segs []core.Segment
	if o.QuoteSeq != 0 {
		if q, ok, _ := store.Get[store.Message](ctx, s.db, "msg_seq = ?", o.QuoteSeq); ok && q.Chat == o.Chat && q.PlatformID != "" && q.RecalledAt.IsZero() {
			msg = append(msg, map[string]any{"type": "reply", "data": map[string]any{"id": q.PlatformID}})
			segs = append(segs, core.Segment{Type: "reply", Data: map[string]any{"platform_id": q.PlatformID}})
		}
	}
	if o.Kind == "sticker" {
		if s.stickers == nil {
			return "", nil, nil
		}
		stk, b, err := s.stickers.LoadForSend(ctx, o.Text)
		if err != nil || len(b) == 0 {
			return "", nil, nil
		}
		msg = append(msg, map[string]any{"type": "image", "data": map[string]any{
			"file": "base64://" + base64.StdEncoding.EncodeToString(b), "sub_type": 1,
		}})
		segs = append(segs, core.Segment{Type: "sticker", Data: map[string]any{"stk_id": stk.ID, "meaning": stk.Meaning}})
	} else {
		msg = append(msg, map[string]any{"type": "text", "data": map[string]any{"text": text}})
		segs = append(segs, core.Segment{Type: "text", Data: map[string]any{"text": text}})
	}
	action, params := "send_private_msg", map[string]any{"user_id": target, "message": msg}
	if typ == core.ChatGroup {
		action, params = "send_group_msg", map[string]any{"group_id": target, "message": msg}
	}
	return action, params, segs
}

// leakRules 是发送前最后一道检查用的标记列表，和 05 §5.3 同一份。
var leakRules = brain.DefaultRules()

func leakedTitle(o store.Outbox) bool {
	return o.Kind == "long" && (brain.Leaked(o.LongTitle, leakRules) || brain.Leaked(tidy(o.LongTitle), leakRules))
}

// setLongMode 记下长内容实际使用的方式（06 §9.1）。改用转发时记一条决策。
func (s *Sender) setLongMode(ctx context.Context, o store.Outbox, mode string, ids []string, reason core.ReasonCode) {
	err := s.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		if _, err := store.Update[store.Outbox](ctx, tx, map[string]any{"long_mode": mode, "media_ids": strings.Join(ids, ",")}, "out_id = ?", o.ID); err != nil {
			return err
		}
		if reason == "" {
			return nil
		}
		return tx.InsertDecision(ctx, store.Decision{At: s.clock.Now(), Module: "06", SubjectType: "outbox", SubjectID: o.ID, Outcome: mode, Reason: reason})
	})
	if err != nil {
		s.log.Error("记录长内容的方式失败", "out", o.ID, "err", err)
	}
}
