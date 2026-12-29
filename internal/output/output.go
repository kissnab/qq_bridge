// Package output 是发送模块（06）。P0 只有系统消息（06 §2.1）：维护者命令的回复和告警。
// 她的回复（source=reply）、打字延迟、长内容、发送依赖在 P1 加入。
package output

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Channel 是发送用到的通道动作。
type Channel interface {
	DoLate(ctx context.Context, action string, params any, late func(onebot.Response)) (onebot.Response, error)
	State() onebot.State
}

// ActivePolicy 在出站状态转换的事务中复核和结算主动联系。
type ActivePolicy interface {
	BeforeSend(context.Context, *store.Tx, store.Outbox) (bool, error)
	SettleSend(context.Context, *store.Tx, store.Outbox, store.OutState) error
}

// Sender 按会话顺序发送待发消息，确认送达，并维护系统回声的隔离（06 §2.1、§5）。
type Sender struct {
	stickers StickerSender
	OnReplySentTx func(context.Context, *store.Tx, store.Outbox) error
	Active ActivePolicy
	db    *store.DB
	ch    Channel
	ing   *ingest.Processor
	id    core.Identity
	cfg   config.Config
	clock core.Clock
	log   *slog.Logger
	wake  chan struct{}

	notifier SentNotifier
	img      *TextImage // 文转图；为空时长内容用合并转发
	mediaDir string

	sends    sync.WaitGroup // 在途的发送：停止时等它们收尾（06 §8，评审 C-06）
	rateMu   sync.Mutex
	sentLog  []sentAt // 最近一分钟的发送，频率限制用（06 §9.3）
	inflight map[core.ChatKey]bool
}

type sentAt struct {
	chat core.ChatKey
	at   time.Time
}

// New 创建 Sender。
func New(db *store.DB, ch Channel, ing *ingest.Processor, id core.Identity, cfg config.Config, clock core.Clock, log *slog.Logger) *Sender {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Sender{db: db, ch: ch, ing: ing, id: id, cfg: cfg, clock: clock, log: log.With("module", "06"),
		wake: make(chan struct{}, 1), inflight: map[core.ChatKey]bool{}}
}

func (s *Sender) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// SendSystem 写一行系统消息（06 §2.1）：不进入批次，没有唤醒、尝试和会话，只发往维护者私聊。
func (s *Sender) SendSystem(ctx context.Context, text string) (string, error) {
	if core.QQForbidden(ctx) {
		return "", errors.New("内部任务禁止 QQ 外发")
	}
	now := s.clock.Now()
	o := store.Outbox{ID: core.NewID("out"), Source: "system", Chat: s.id.MaintainerChat(), Kind: "text", Text: text,
		State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(s.cfg.Send.ExpireSystem.Duration)}
	err := s.db.Write(ctx, func(tx *store.Tx) error { return tx.InsertOutbox(ctx, o) })
	if err == nil {
		s.kick()
	}
	return o.ID, err
}

func (s *Sender) decide(ctx context.Context, tx *store.Tx, outID, outcome string, reason core.ReasonCode, detail map[string]any) error {
	return tx.InsertDecision(ctx, store.Decision{At: s.clock.Now(), Module: "06", SubjectType: "outbox", SubjectID: outID,
		Outcome: outcome, Reason: reason, Detail: detail})
}

// Recover 是启动恢复（06 §8）：sending 改为 unknown 并直接结束确认等待（重启后不会再有晚到的响应），不重发。
func (s *Sender) Recover(ctx context.Context) error {
	now := s.clock.Now()
	outs, err := s.db.OutboxByState(ctx, store.OutSending, store.OutUnknown, store.OutPending)
	if err != nil {
		return err
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		for _, o := range outs {
			switch {
			case o.State == store.OutSending:
				if _, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutSending, To: store.OutUnknown, Reason: "SEND_UNKNOWN",
					ConfirmClosedAt: now, IncResultVer: true}); err != nil {
					return err
				}
				if err := s.decide(ctx, tx, o.ID, "unknown", "SEND_UNKNOWN", map[string]any{"restart": true}); err != nil {
					return err
				}
				if err := s.findCandidate(ctx, tx, o); err != nil { // 06 §8：按第 5.6 节找候选
					return err
				}
			case o.State == store.OutUnknown && o.ConfirmClosedAt.IsZero():
				if _, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutUnknown, To: store.OutUnknown, ConfirmClosedAt: now, IncResultVer: true}); err != nil {
					return err
				}
				if err := s.findCandidate(ctx, tx, o); err != nil {
					return err
				}
			case o.State == store.OutPending && !now.Before(o.ExpiresAt):
				if _, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutPending, To: store.OutExpired, Reason: "SEND_EXPIRED", IncResultVer: true}); err != nil {
					return err
				}
				if err := s.decide(ctx, tx, o.ID, "expired", "SEND_EXPIRED", nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	recent, err := s.db.SentSince(ctx, now.Add(-time.Minute))
	if err != nil {
		return err
	}
	s.rateMu.Lock()
	for _, o := range recent {
		s.sentLog = append(s.sentLog, sentAt{o.Chat, o.SentAt})
	}
	s.rateMu.Unlock()
	return nil
}

// Run 是发送循环。不同会话之间并行，同一会话按顺序（06 §5.1）。
// Run 运行发送循环。ctx 取消后不再开始新的发送，等在途的发送收尾（接口返回或超时记为 unknown）后返回（06 §8）。
func (s *Sender) Run(ctx context.Context) {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.sends.Wait()
			return
		case <-t.C:
		case <-s.wake:
		}
		s.tick(ctx)
	}
}

func (s *Sender) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	outs, err := s.db.OutboxByState(ctx, store.OutPending)
	if err != nil {
		s.log.Error("读取待发消息失败", "err", err)
		return
	}
	now := s.clock.Now()
	seen := map[core.ChatKey]bool{}
	for _, o := range outs {
		if seen[o.Chat] {
			continue // 同一会话一次只发最前面的一条
		}
		seen[o.Chat] = true
		if !now.Before(o.ExpiresAt) {
			s.finish(ctx, o, store.OutPending, store.OutExpired, "SEND_EXPIRED")
			continue
		}
		if now.Before(o.NextAttemptAt) {
			continue
		}
		s.rateMu.Lock()
		busy := s.inflight[o.Chat]
		s.rateMu.Unlock()
		if busy || s.ch.State() != onebot.StateOnline || !s.rateAllows(o.Chat, now) {
			continue
		}
		s.rateMu.Lock()
		s.inflight[o.Chat] = true
		s.rateMu.Unlock()
		s.sends.Add(1)
		go func(o store.Outbox) {
			defer s.sends.Done()
			defer func() {
				s.rateMu.Lock()
				delete(s.inflight, o.Chat)
				s.rateMu.Unlock()
				s.kick()
			}()
			s.sendOne(ctx, o)
		}(o)
	}
}

// rateAllows 检查频率限制（06 §5.3）：同一会话两条之间至少 1 秒、每分钟 20 条；全局每分钟 40 条。
func (s *Sender) rateAllows(chat core.ChatKey, now time.Time) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	cut := now.Add(-time.Minute)
	kept := s.sentLog[:0]
	for _, x := range s.sentLog {
		if x.at.After(cut) {
			kept = append(kept, x)
		}
	}
	s.sentLog = kept
	nChat := 0
	var last time.Time
	for _, x := range s.sentLog {
		if x.chat == chat {
			nChat++
			if x.at.After(last) {
				last = x.at
			}
		}
	}
	if len(s.sentLog) >= s.cfg.Send.PerMinuteGlobal || nChat >= s.cfg.Send.PerMinuteChat {
		return false
	}
	return last.IsZero() || now.Sub(last) >= s.cfg.Send.MinGap.Duration
}

func (s *Sender) noteSent(chat core.ChatKey, at time.Time) {
	s.rateMu.Lock()
	s.sentLog = append(s.sentLog, sentAt{chat, at})
	s.rateMu.Unlock()
}

func (s *Sender) chatActive(ctx context.Context, k core.ChatKey) bool {
	if s.id.IsMaintainerChat(k) {
		return true
	}
	c, ok, err := s.db.GetChat(ctx, k)
	return err == nil && ok && c.Status == store.ChatActive
}

func (s *Sender) sendOne(ctx context.Context, o store.Outbox) {
	// 第 1 步：检查会话（06 §5.4，评审 B2-02）
	if !s.chatActive(ctx, o.Chat) {
		s.finish(ctx, o, store.OutPending, store.OutCancelled, "SEND_CHAT_INACTIVE")
		return
	}
	// 发送依赖（06 §6）
	switch s.depState(ctx, o) {
	case "wait":
		return
	case "cancel":
		s.cancelRest(ctx, o)
		return
	}
	text := strings.TrimSpace(o.Text)
	if o.Source == "reply" {
		clean := tidy(text)
		if brain.Leaked(text, leakRules) || brain.Leaked(clean, leakRules) || leakedTitle(o) { // 最后的泄漏检查：命中就不发，告警（06 §3）
			s.finish(ctx, o, store.OutPending, store.OutBlocked, "SEND_BLOCKED_LEAK")
			s.cancelRest(ctx, o)
			return
		}
		text = clean
		if o.Kind != "long" {
			if r := []rune(text); len(r) > 500 {
				text = string(r[:500])
			}
			if o.Ordinal > 0 { // 后面每条：打字延迟（06 §5.2）
				select {
				case <-ctx.Done():
					return
				case <-time.After(typing(text)):
				}
			}
		}
	}
	if text == "" {
		s.finish(ctx, o, store.OutPending, store.OutBlocked, "SEND_EMPTY")
		return
	}
	typ, target, err := core.ParseChat(o.Chat)
	if err != nil {
		s.finish(ctx, o, store.OutPending, store.OutFailed, "SEND_FAILED_OTHER")
		return
	}
	started := s.clock.Now()
	var ok bool
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		if s.Active != nil {
			allowed, err := s.Active.BeforeSend(ctx, tx, o)
			if err != nil {
				return err
			}
			if !allowed {
				_, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutPending, To: store.OutCancelled, Reason: "ACTIVE_SEND_DISABLED", IncResultVer: true})
				return err
			}
		}
		ok, err = s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutPending, To: store.OutSending, SendStartedAt: started})
		return err
	})
	if err != nil || !ok {
		return
	}
	o.SendStartedAt = started
	// 已经标为 sending：之后的动作和记录不随停止信号取消，由动作超时（10 秒）约束（06 §8）
	ctx = context.WithoutCancel(ctx)
	var action string
	var params map[string]any
	var segs []core.Segment
	if o.Source == "reply" {
		action, params, segs = s.replyPayload(ctx, o, text, typ, target)
		if action == "" {
			s.finish(ctx, o, store.OutSending, store.OutFailed, "STICKER_NOT_FOUND")
			return
		}
	} else {
		action, params = "send_private_msg", map[string]any{"user_id": target}
		if typ == core.ChatGroup {
			action, params = "send_group_msg", map[string]any{"group_id": target}
		}
		segs = []core.Segment{{Type: "text", Data: map[string]any{"text": text}}}
		params["message"] = []map[string]any{{"type": "text", "data": map[string]any{"text": text}}}
	}
	resp, err := s.ch.DoLate(ctx, action, params, func(r onebot.Response) { s.late(context.WithoutCancel(ctx), o, segs, r) })
	switch {
	case errors.Is(err, onebot.ErrChannelDown):
		// 还没发出：退回 pending
		_ = s.db.Write(ctx, func(tx *store.Tx) error {
			_, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutSending, To: store.OutPending})
			return err
		})
	case err != nil:
		// 超时或调用后断开：不确定，不重发（概要设计 §2 第 6 条）
		s.toUnknown(ctx, o)
	case resp.OK() && resp.MessageID() != "":
		s.succeeded(ctx, o, segs, resp.MessageID(), false)
	default:
		s.failed(ctx, o, resp)
	}
}

func (s *Sender) toUnknown(ctx context.Context, o store.Outbox) {
	_ = s.db.Write(ctx, func(tx *store.Tx) error {
		ok, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutSending, To: store.OutUnknown, Reason: "SEND_UNKNOWN"})
		if err != nil || !ok {
			return err
		}
		return s.decide(ctx, tx, o.ID, "unknown", "SEND_UNKNOWN", nil)
	})
	// 等待晚到的响应（06 §5.6 第 5 条）；等待结束只是停止等待，不是结论
	time.AfterFunc(s.cfg.Send.LateResponseWait.Duration, func() {
		_ = s.db.Write(context.Background(), func(tx *store.Tx) error {
			ok, err := s.transition(context.Background(), tx, o, store.OutboxUpdate{From: store.OutUnknown, To: store.OutUnknown,
				ConfirmClosedAt: s.clock.Now(), IncResultVer: true})
			if err != nil || !ok {
				return err
			}
			return s.findCandidate(context.Background(), tx, o)
		})
	})
}

func (s *Sender) late(ctx context.Context, o store.Outbox, segs []core.Segment, r onebot.Response) {
	if r.OK() && r.MessageID() != "" {
		s.succeeded(ctx, o, segs, r.MessageID(), true)
	}
}

// succeeded：按平台消息 ID 确认（06 §5.6）。消息已由回声写入时只关联；没有时由响应写入。
func (s *Sender) succeeded(ctx context.Context, o store.Outbox, segs []core.Segment, pid string, late bool) {
	confirmed := false
	now := s.clock.Now()
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		cur, err := tx.GetOutbox(ctx, o.ID)
		if err != nil {
			return err
		}
		if cur.State != store.OutSending && cur.State != store.OutUnknown {
			return nil
		}
		reason := core.ReasonCode("SEND_SENT")
		if late || cur.State == store.OutUnknown {
			reason = "SEND_CONFIRMED_LATE"
		}
		if ok, err := s.transition(ctx, tx, cur, store.OutboxUpdate{From: cur.State, To: store.OutSent, Reason: reason, PlatformMessageID: pid,
			SentAt: now, IncResultVer: cur.State == store.OutUnknown && !cur.ConfirmClosedAt.IsZero()}); err != nil || !ok {
			return err
		}
		seq, _, err := s.ing.UpsertSelfResponse(ctx, tx, o.Chat, pid, segs, now)
		if err != nil {
			return err
		}
		confirmed = true
		if o.Kind == "long" || o.Kind == "sticker" { // 回声先到时记录的是图片或转发：改成全文，她以后看到的是自己写的内容（04 §4.2）
			b, _ := json.Marshal(segs)
			body := o.Text
			if o.Kind == "sticker" {
				body = ""
			}
			if _, err := store.Update[store.Message](ctx, tx, map[string]any{"segments_json": string(b), "text": body}, "msg_seq = ?", seq); err != nil {
				return err
			}
		}
		if err := s.link(ctx, tx, seq, o.ID, o.Source); err != nil {
			return err
		}
		if cur.Source == "reply" && s.OnReplySentTx != nil {
			cur.State, cur.SentAt, cur.PlatformMessageID = store.OutSent, now, pid
			if err := s.OnReplySentTx(ctx, tx, cur); err != nil {
				return err
			}
		}
		if err := s.releaseSuspects(ctx, tx, o); err != nil {
			return err
		}
		return s.decide(ctx, tx, o.ID, "sent", reason, map[string]any{"msg_seq": seq})
	})
	if err != nil {
		s.log.Error("记录发送成功失败", "out", o.ID, "err", err)
		return
	}
	if confirmed && o.Kind == "sticker" && s.stickers != nil {
		s.stickers.MarkUsed(ctx, o.Text)
	}
	s.noteSent(o.Chat, now)
	if o.Source == "reply" && s.notifier != nil {
		kind := ""
		if w, ok, _ := store.Get[store.Wake](ctx, s.db, "wak_id = ?", o.WakID); ok {
			kind = w.Kind
		}
		s.notifier.OnSent(ctx, o.Chat, o.ID, kind, now)
	}
}

func (s *Sender) link(ctx context.Context, tx *store.Tx, seq int64, outID, source string) error {
	ok, err := tx.LinkOut(ctx, seq, outID)
	if err != nil || !ok {
		return err
	}
	switch source {
	case "system":
		if err := tx.SetKind(ctx, seq, core.KindSystem); err != nil {
			return err
		}
	case "reply":
		// 回声先到时可能被隔离为 system_suspect（06 §2.1）。按平台 ID 关联到她的回复是可靠证据：恢复为聊天消息（评审 C-04）
		m, err := tx.GetMessage(ctx, seq)
		if err != nil {
			return err
		}
		if m.Kind == core.KindSystemSuspect {
			if err := s.releaseToChat(ctx, tx, m.Chat, seq, outID); err != nil {
				return err
			}
		}
		// 07 §5.2（MR-02 / M-C01）：按包含匹配确认码的具体已发送问句逐单绑定 confirm_msg_seq
		if ob, ok, err := store.Get[store.Outbox](ctx, tx, "out_id = ?", outID); err == nil && ok && ob.AttID != "" {
			if err := memory.BindConfirmMessageSeqTx(ctx, tx, ob.AttID, m.Chat, seq, m.Text); err != nil {
				return err
			}
		}
	}
	return s.decide(ctx, tx, outID, "linked", "SEND_ECHO_LINKED", map[string]any{"msg_seq": seq})
}

// releaseToChat 把隔离的消息改回 chat，并登记为暂缓的回声（04 §4.1）：处理位置可能已经越过它，04 仍会在下一次组装时补入。
func (s *Sender) releaseToChat(ctx context.Context, tx *store.Tx, chat core.ChatKey, seq int64, outID string) error {
	if err := tx.SetKind(ctx, seq, core.KindChat); err != nil {
		return err
	}
	if _, err := store.InsertIgnore(ctx, tx, &store.HeldMessage{Chat: chat, MsgSeq: seq, HeldAt: s.clock.Now()}); err != nil {
		return err
	}
	return s.decide(ctx, tx, outID, "released", "SEND_SUSPECT_RELEASED", map[string]any{"msg_seq": seq})
}

// classify 把明确失败的返回归类（01 §3.3）。归类表按 P1 试跑补全，这里只认常见的说法。
func classify(r onebot.Response) (core.ReasonCode, bool) {
	w := r.Wording + " " + r.Message
	switch {
	case strings.Contains(w, "频率") || strings.Contains(w, "过快") || strings.Contains(strings.ToLower(w), "rate"):
		return "SEND_RATE_LIMITED", true
	case strings.Contains(w, "禁言"):
		return "SEND_FAILED_MUTED", false
	case strings.Contains(w, "好友"):
		return "SEND_FAILED_NOT_FRIEND", false
	case strings.Contains(w, "群") && (strings.Contains(w, "不存在") || strings.Contains(w, "不在")):
		return "SEND_FAILED_NOT_MEMBER", false
	case mediaFailure(w):
		return "SEND_FAILED_MEDIA", false
	}
	return "SEND_FAILED_OTHER", false
}

func (s *Sender) failed(ctx context.Context, o store.Outbox, r onebot.Response) {
	reason, retry := classify(r)
	if reason == "SEND_FAILED_MEDIA" && o.Kind == "long" && s.imageToForward(ctx, o) {
		return
	}
	if retry && o.RetryCount < 2 {
		next := s.clock.Now().Add(5 * time.Second)
		_ = s.db.Write(ctx, func(tx *store.Tx) error {
			if _, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutSending, To: store.OutPending, Reason: reason,
				NextAttemptAt: &next, IncRetry: true}); err != nil {
				return err
			}
			return s.decide(ctx, tx, o.ID, "retry", reason, map[string]any{"retcode": r.Retcode})
		})
		return
	}
	s.finish(ctx, o, store.OutSending, store.OutFailed, reason)
}

// mediaFailure 判断明确失败是不是图片类的（上传失败等）。返回码要在 P1 试跑中确认（06 §14），这里先按常见说法识别。
func mediaFailure(w string) bool {
	w = strings.ToLower(w)
	for _, k := range []string{"图片", "image", "pic", "上传", "upload", "rich media", "richmedia", "富媒体"} {
		if strings.Contains(w, k) {
			return true
		}
	}
	return false
}

// imageToForward：长图明确没有发出、并且是图片类失败时，改用合并转发，只换一次（06 §4.4，评审 C-12）。
// 超时、断线、结果不明不走这里（那时图片可能已经发出，概要设计 §2 第 6 条）。返回 true 表示已经退回待发。
func (s *Sender) imageToForward(ctx context.Context, o store.Outbox) bool {
	switched := false
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		n, err := store.Update[store.Outbox](ctx, tx, map[string]any{"long_mode": "forward", "media_ids": ""}, "out_id = ? AND long_mode = ?", o.ID, "image")
		if err != nil || n == 0 {
			return err
		}
		now := s.clock.Now()
		if _, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutSending, To: store.OutPending, Reason: "SEND_FAILED_MEDIA", NextAttemptAt: &now}); err != nil {
			return err
		}
		switched = true
		return s.decide(ctx, tx, o.ID, "forward", "SEND_LONG_IMAGE_FAILED", map[string]any{"after": "SEND_FAILED_MEDIA"})
	})
	if err != nil {
		s.log.Error("长图改用转发失败", "out", o.ID, "err", err)
	}
	return switched
}

// finish 把待发消息改为终态；明确失败或作废的系统消息不再隔离任何消息（06 §2.1）。
func (s *Sender) finish(ctx context.Context, o store.Outbox, from, to store.OutState, reason core.ReasonCode) {
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		ok, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: from, To: to, Reason: reason, IncResultVer: true})
		if err != nil || !ok {
			return err
		}
		if to == store.OutFailed {
			if err := s.releaseSuspects(ctx, tx, o); err != nil {
				return err
			}
		}
		return s.decide(ctx, tx, o.ID, string(to), reason, nil)
	})
	if err != nil {
		s.log.Error("更新待发消息失败", "out", o.ID, "err", err)
	}
}

// SuspectAt 实现 ingest.SelfHooks（06 §2.1）：平台时间在某条 sending 或 unknown 的系统消息开始发送前 2 秒之后。
func (s *Sender) SuspectAt(ctx context.Context, tx *store.Tx, chat core.ChatKey, platformTime time.Time) (bool, error) {
	if !s.id.IsMaintainerChat(chat) {
		return false, nil
	}
	starts, err := tx.SuspectWindowStarts(ctx, chat)
	if err != nil {
		return false, err
	}
	for _, st := range starts {
		if !platformTime.Before(st.Add(-s.cfg.Send.SuspectLead.Duration)) {
			return true, nil
		}
	}
	return false, nil
}

// LinkSelf 实现 ingest.SelfHooks：回声的平台消息 ID 已经对应到待发消息时关联（06 §5.6 第 2 条）。
func (s *Sender) LinkSelf(ctx context.Context, tx *store.Tx, seq int64, chat core.ChatKey, pid string) error {
	o, found, err := tx.OutboxByPlatformID(ctx, pid)
	if err != nil || !found || o.Chat != chat {
		return err
	}
	return s.link(ctx, tx, seq, o.ID, o.Source)
}

// releaseSuspects：系统消息有了可靠结果后，它的隔离范围内、不在其他范围内的消息恢复为聊天消息（06 §2.1）。
// 04 的补入登记在 P1 加入。
func (s *Sender) releaseSuspects(ctx context.Context, tx *store.Tx, o store.Outbox) error {
	if o.Source != "system" || o.SendStartedAt.IsZero() {
		return nil
	}
	ms, err := tx.UnlinkedSelf(ctx, o.Chat, core.KindSystemSuspect, o.SendStartedAt.Add(-s.cfg.Send.SuspectLead.Duration))
	if err != nil {
		return err
	}
	for _, m := range ms {
		still, err := s.SuspectAt(ctx, tx, o.Chat, m.PlatformTime)
		if err != nil {
			return err
		}
		if still {
			continue
		}
		if err := s.releaseToChat(ctx, tx, o.Chat, m.Seq, o.ID); err != nil {
			return err
		}
	}
	return nil
}

// OnDeactivated 实现 ingest.ChatHooks：会话停用时，还没开始发送的待发消息取消（06 §5.4）。
func (s *Sender) OnDeactivated(ctx context.Context, tx *store.Tx, chat core.ChatKey) error {
	// 发送循环在发送前还会再检查一次；这里先把排队中的取消，免得它们等到作废时间
	outs, err := s.db.OutboxByState(ctx, store.OutPending)
	if err != nil {
		return err
	}
	for _, o := range outs {
		if o.Chat != chat {
			continue
		}
		ok, err := s.transition(ctx, tx, o, store.OutboxUpdate{From: store.OutPending, To: store.OutCancelled, Reason: "SEND_CHAT_INACTIVE", IncResultVer: true})
		if err != nil {
			return err
		}
		if ok {
			if err := s.decide(ctx, tx, o.ID, "cancelled", "SEND_CHAT_INACTIVE", nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetTextImage 设置文转图（06 §4.2）和生成图片的保存目录。
func (s *Sender) SetTextImage(t *TextImage, mediaDir string) { s.img, s.mediaDir = t, mediaDir }

// candidateWindow 是候选回声的时间窗（06 §12）[初始值]。
const candidateWindow = 30 * time.Second

// findCandidate 在确认等待结束时找候选回声（06 §5.6 第 6 条）：同一会话中一条未关联的、她的账号发出的聊天消息，
// 正文和这条待发消息整理后的文字相同，时间在发送开始之后 30 秒以内。只记为候选、改说明，不改为 sent，也不关联。
// 图片和合并转发没有可比对的正文，不找。
func (s *Sender) findCandidate(ctx context.Context, tx *store.Tx, o store.Outbox) error {
	if o.Kind != "text" || o.SendStartedAt.IsZero() {
		return nil
	}
	text := strings.TrimSpace(o.Text)
	if o.Source == "reply" {
		text = tidy(text)
		if r := []rune(text); len(r) > 500 {
			text = string(r[:500])
		}
	}
	ms, err := store.List[store.Message](ctx, tx, "platform_time", 0, "chat = ? AND from_self = ? AND out_id IS NULL AND kind = ? AND platform_time >= ? AND platform_time <= ?",
		string(o.Chat), true, string(core.KindChat), store.Ms(o.SendStartedAt.Add(-time.Second)), store.Ms(o.SendStartedAt.Add(candidateWindow)))
	if err != nil {
		return err
	}
	for _, m := range ms {
		if strings.TrimSpace(m.Text) != text {
			continue
		}
		if _, err := store.Update[store.Outbox](ctx, tx, map[string]any{"candidate_msg_seq": m.Seq, "reason_code": "SEND_UNKNOWN_CANDIDATE"}, "out_id = ?", o.ID); err != nil {
			return err
		}
		return s.decide(ctx, tx, o.ID, "unknown", "SEND_UNKNOWN_CANDIDATE", map[string]any{"msg_seq": m.Seq})
	}
	return nil
}

func (s *Sender) transition(ctx context.Context, tx *store.Tx, o store.Outbox, u store.OutboxUpdate) (bool, error) {
	ok, err := tx.UpdateOutbox(ctx, o.ID, u)
	if err == nil && ok && s.Active != nil {
		err = s.Active.SettleSend(ctx, tx, o, u.To)
	}
	return ok, err
}
