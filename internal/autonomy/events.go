package autonomy

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const (
	contact = "active_contact"
	message = "active_message"
)

func limited(ctx context.Context, tx store.Querier, chat core.ChatKey, kind, today string, global, local int) (bool, error) {
	q := "business_day = ? AND event_kind = ? AND state IN ('reserved','consumed')"
	n, err := store.Count[store.AutonomyEvent](ctx, tx, q, today, kind)
	if err != nil || n >= int64(global) {
		return true, err
	}
	n, err = store.Count[store.AutonomyEvent](ctx, tx, q+" AND chat = ?", today, kind, chat)
	return n >= int64(local), err
}

func reserve(ctx context.Context, tx *store.Tx, kind string, chat core.ChatKey, ref string, now time.Time) error {
	return store.Insert(ctx, tx, &store.AutonomyEvent{EventKey: kind+":"+ref, EventKind: kind, BusinessDay: day(now),
		Chat: chat, RefID: ref, State: "reserved", CreatedAt: now, UpdatedAt: now})
}

func settle(ctx context.Context, tx *store.Tx, kind, ref string, consumed bool, now time.Time) error {
	state := "released"
	if consumed {
		state = "consumed"
	}
	_, err := store.Update[store.AutonomyEvent](ctx, tx, map[string]any{"state": state, "updated_at": store.Ms(now)},
		"event_key = ? AND state = 'reserved'", kind+":"+ref)
	return err
}

func settleCheck(ctx context.Context, tx *store.Tx, wak string, success bool, now time.Time) error {
	return settle(ctx, tx, JobChatCheck, wak, success, now)
}

func (s *Service) Finish(ctx context.Context, tx *store.Tx, w store.Wake, success bool) error {
	return s.finish(ctx, tx, w, success, !success)
}

func (s *Service) Return(ctx context.Context, tx *store.Tx, w store.Wake) error {
	return s.finish(ctx, tx, w, false, false)
}

func (s *Service) finish(ctx context.Context, tx *store.Tx, w store.Wake, success, failed bool) error {
	if w.Kind == planEvent {
		return s.finishPlans(ctx, tx, w, success, failed)
	}
	if w.Kind != JobChatCheck {
		return nil
	}
	now := s.Clock.Now()
	if err := settleCheck(ctx, tx, w.ID, success, now); err != nil {
		return err
	}
	r, ok, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ? AND pending_wak = ?", w.Chat, w.ID)
	if err != nil || !ok {
		return err
	}
	r.PendingWak = ""
	c, _, err := tx.GetChat(ctx, w.Chat)
	if err != nil {
		return err
	}
	if !s.eligible(c) || c.ChatEpoch != r.ChatEpoch {
		return store.Put(ctx, tx, &r)
	}
	st, ok, err := store.Get[store.AttentionState](ctx, tx, "chat = ? AND chat_epoch = ?", w.Chat, r.ChatEpoch)
	if err != nil {
		return err
	}
	if !ok {
		return store.Put(ctx, tx, &r)
	}
	if success {
		event, found, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key = ?", JobChatCheck+":"+w.ID)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("missing chat_check reservation")
		}
		r.EmptyStreak, r.FailureStreak = 0, 0
		r.LastReadAt, r.LastReadSeq, r.FloorDay = now, w.RangeToSeq, event.BusinessDay
	} else if failed {
		r.FailureStreak++
		if w.Priority == 5 {
			if err := s.decision(ctx, tx, w.Chat, "CHECK_GUARANTEE_DEFERRED"); err != nil {
				return err
			}
		}
	}
	due := now.Add(s.delay(st.IntervalMin, r.FailureStreak))
	if !success && !failed {
		var reason core.ReasonCode
		switch w.DeferReason {
		case "CHECK_NO_NEW_MSG":
			r.EmptyStreak++
			due = now.Add(s.delay(st.IntervalMin, r.EmptyStreak))
			reason = "CHECK_NO_NEW_MSG"
		case "CHECK_EPOCH_STALE":
			reason = "CHECK_EPOCH_STALE"
		case "WAKE_QUIET_HOURS":
			due = wake.QuietUntil(s.cfg().Schedule, now)
			if due.IsZero() {
				due = now
			}
			due = due.Add(rand.N(10*time.Minute))
			reason = "CHECK_QUIET_HOURS"
		case "WAKE_MUTED":
			reason = "CHECK_MUTED"
		case "BUDGET_PRIORITY_RESERVED":
			if err := s.decision(ctx, tx, w.Chat, "BUDGET_PRIORITY_RESERVED"); err != nil {
				return err
			}
			fallthrough
		case "WAKE_DEFERRED:budget":
			// 实际上下文可能超过调度预检的最低启动开销。重新排队以保底优先级检查。
			if w.Priority != 5 && r.FloorDay != day(now) {
				return s.schedule(ctx, tx, r, now, day(now))
			}
			reason = "CHECK_BUDGET_LIMIT"
		case "WAKE_BRAIN_DOWN", "WAKE_PRO_BRAKE":
			reason = "CHECK_BRAIN_DOWN"
		}
		if w.Priority == 5 && (reason == "CHECK_BUDGET_LIMIT" || reason == "CHECK_BRAIN_DOWN") {
			reason = "CHECK_GUARANTEE_DEFERRED"
		}
		if reason != "" {
			if err := s.decision(ctx, tx, w.Chat, reason); err != nil {
				return err
			}
		}
	}
	return s.schedule(ctx, tx, r, due, "")
}

func (s *Service) canSendReason(ctx context.Context, tx *store.Tx, w store.Wake) (core.ReasonCode, error) {
	a := s.cfg().Autonomy
	now := s.Clock.Now()
	if !a.Enabled || !a.ActiveSendEnabled || !allowed(w.Chat, a.ActiveSendAllowChats) || len(w.Triggers) == 0 {
		return "ACTIVE_SEND_DISABLED", nil
	}
	if !wake.QuietUntil(s.cfg().Schedule, now).IsZero() {
		return "ACTIVE_SEND_QUIET_HOURS", nil
	}
	switch w.Kind {
	case JobChatCheck:
		if !s.Allows(w.Chat) {
			return "ACTIVE_SEND_DISABLED", nil
		}
	case wake.KindPlan.Name:
		if _, sent, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key=? AND state='consumed'", contact+":"+w.ID); err != nil {
			return "", err
		} else if !sent {
			if paused, err := s.noReply(ctx, tx, w.Chat); err != nil {
				return "", err
			} else if paused {
				return "ACTIVE_SEND_NO_REPLY_PAUSED", nil
			}
		}
		if !a.PlansEnabled || !allowed(w.Chat, a.PlanAllowChats) {
			return "ACTIVE_SEND_DISABLED", nil
		}
	default:
		return "ACTIVE_SEND_DISABLED", nil
	}
	c, _, err := tx.GetChat(ctx, w.Chat)
	if err != nil {
		return "", err
	}
	if c.Status != store.ChatActive {
		return "ACTIVE_SEND_DISABLED", nil
	}
	if w.Kind == JobChatCheck && !s.eligible(c) {
		return "ACTIVE_SEND_DISABLED", nil
	}
	for _, t := range w.Triggers {
		if t.ChatEpoch != c.ChatEpoch || (t.Deadline != 0 && t.Deadline <= store.Ms(now)) {
			return "ACTIVE_SEND_DISABLED", nil
		}
	}
	cs, _, err := store.Get[store.ChatState](ctx, tx, "chat = ?", w.Chat)
	if err != nil {
		return "", err
	}
	if now.Before(cs.MutedUntil) {
		return "ACTIVE_SEND_DISABLED", nil
	}
	return "", nil
}

func (s *Service) canSend(ctx context.Context, tx *store.Tx, w store.Wake) (bool, error) {
	reason, err := s.canSendReason(ctx, tx, w)
	return reason == "", err
}

// ActiveSendDenyReasonTx 返回主动联系被拦截的具体原因码；允许发送时返回空串。
func (s *Service) ActiveSendDenyReasonTx(ctx context.Context, tx *store.Tx, w store.Wake) (core.ReasonCode, error) {
	if reason, err := s.canSendReason(ctx, tx, w); err != nil || reason != "" {
		return reason, err
	}
	now, a := s.Clock.Now(), s.cfg().Autonomy
	runtime, _, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ?", w.Chat)
	if err != nil {
		return "", err
	}
	if now.Before(runtime.CooldownUntil) {
		return "ACTIVE_SEND_COOLDOWN", nil
	}
	full, err := limited(ctx, tx, w.Chat, contact, day(now), a.ActiveSendGlobalDaily, a.ActiveSendPerChatDaily)
	if err != nil {
		return "", err
	}
	if full {
		return "ACTIVE_SEND_DAILY_LIMIT", nil
	}
	_, busy, err := store.Get[store.AutonomyEvent](ctx, tx,
		"chat = ? AND event_kind = ? AND (state = 'reserved' OR (state = 'consumed' AND updated_at > ?))",
		w.Chat, contact, store.Ms(now.Add(-a.CheckSpeakCooldown.Duration)))
	if err != nil {
		return "", err
	}
	if busy {
		return "ACTIVE_SEND_COOLDOWN", nil
	}
	return "", nil
}

// IsCheckReadOnly 判断当前巡群是否不可主动发言（供上下文组装提示模型直接沉默）。
func (s *Service) IsCheckReadOnly(ctx context.Context, chat core.ChatKey) bool {
	a := s.cfg().Autonomy
	now := s.Clock.Now()
	if !a.Enabled || !a.ActiveSendEnabled || !allowed(chat, a.ActiveSendAllowChats) || !wake.QuietUntil(s.cfg().Schedule, now).IsZero() {
		return true
	}
	if runtime, _, err := store.Get[store.AttentionRuntime](ctx, s.DB, "chat = ?", chat); err == nil && now.Before(runtime.CooldownUntil) {
		return true
	}
	if full, err := limited(ctx, s.DB, chat, contact, day(now), a.ActiveSendGlobalDaily, a.ActiveSendPerChatDaily); err == nil && full {
		return true
	}
	if _, busy, err := store.Get[store.AutonomyEvent](ctx, s.DB,
		"chat = ? AND event_kind = ? AND (state = 'reserved' OR (state = 'consumed' AND updated_at > ?))",
		chat, contact, store.Ms(now.Add(-a.CheckSpeakCooldown.Duration))); err == nil && busy {
		return true
	}
	return false
}

// ReserveContactTx 与 Stage 共用事务。未发送完的联系也占用冷却窗口。
func (s *Service) ReserveContactTx(ctx context.Context, tx *store.Tx, w store.Wake) (bool, error) {
	reason, err := s.ActiveSendDenyReasonTx(ctx, tx, w)
	if err != nil || reason != "" {
		return false, err
	}
	return true, reserve(ctx, tx, contact, w.Chat, w.ID, s.Clock.Now())
}

func (s *Service) ReserveMessagesTx(ctx context.Context, tx *store.Tx, w store.Wake) error {
	rows, err := store.List[store.Outbox](ctx, tx, "", 0, "wak_id = ?", w.ID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return settle(ctx, tx, contact, w.ID, false, s.Clock.Now())
	}
	for _, o := range rows {
		if err := reserve(ctx, tx, message, w.Chat, o.ID, s.Clock.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) BeforeSend(ctx context.Context, tx *store.Tx, o store.Outbox) (bool, error) {
	if o.Source == "system" && strings.HasPrefix(o.ID, briefPrefix) {
		e, ok, err := store.Get[store.AutonomyEvent](ctx, tx, "event_kind='brief' AND ref_id=? AND state='reserved'", o.ID)
		return ok && e.Chat == o.Chat && s.briefEnabled() && o.Chat == s.cfg().IdentityInfo().MaintainerChat() &&
			wake.QuietUntil(s.cfg().Schedule, s.Clock.Now()).IsZero(), err
	}
	if o.WakID == "" {
		return true, nil
	}
	w, found, err := store.Get[store.Wake](ctx, tx, "wak_id = ?", o.WakID)
	if err != nil {
		return false, err
	}
	if !found {
		_, active, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key = ?", message+":"+o.ID)
		return !active, err
	}
	if w.Kind == wake.KindBrief.Name {
		return s.briefEnabled() && o.Chat == s.cfg().IdentityInfo().MaintainerChat() &&
			wake.QuietUntil(s.cfg().Schedule, s.Clock.Now()).IsZero() && s.Clock.Now().Before(o.ExpiresAt), nil
	}
	if w.Kind != JobChatCheck && w.Kind != wake.KindPlan.Name {
		return true, nil
	}
	_, ok, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key = ? AND state = 'reserved'", message+":"+o.ID)
	if err != nil || !ok || !s.Clock.Now().Before(o.ExpiresAt) {
		return false, err
	}
	return s.canSend(ctx, tx, w)
}

// SettleSend 在 outbox 状态变更事务内结算。首条成功或未知即消耗一次联系。
func (s *Service) SettleSend(ctx context.Context, tx *store.Tx, o store.Outbox, state store.OutState) error {
	if state == store.OutSending || state == store.OutPending {
		return nil
	}
	if o.Source == "system" && strings.HasPrefix(o.ID, briefPrefix) {
		result := "released"
		if state == store.OutSent || state == store.OutUnknown {
			result = "consumed"
		}
		_, err := store.Update[store.AutonomyEvent](ctx, tx, map[string]any{
			"state": result, "updated_at": store.Ms(s.Clock.Now()),
		}, "event_kind='brief' AND ref_id=? AND state='reserved'", o.ID)
		return err
	}
	if o.WakID == "" {
		return nil
	}
	_, ok, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key = ? AND state = 'reserved'", message+":"+o.ID)
	if err != nil || !ok {
		return err
	}
	now := s.Clock.Now()
	sent := state == store.OutSent || state == store.OutUnknown
	if err := settle(ctx, tx, message, o.ID, sent, now); err != nil {
		return err
	}
	if !sent {
		_, pending, err := store.Get[store.Outbox](ctx, tx, "wak_id = ? AND state IN ('pending','sending')", o.WakID)
		if err != nil || pending {
			return err
		}
	} else {
		_, err := store.Update[store.AttentionRuntime](ctx, tx, map[string]any{
			"cooldown_until": store.Ms(now.Add(s.cfg().Autonomy.CheckSpeakCooldown.Duration)),
			"updated_at":     store.Ms(now)}, "chat = ?", o.Chat)
		if err != nil {
			return err
		}
	}
	return settle(ctx, tx, contact, o.WakID, sent, now)
}

func (s *Service) releaseOrphans(ctx context.Context, tx *store.Tx) error {
	_, err := store.Update[store.AutonomyEvent](ctx, tx, map[string]any{"state":"released", "updated_at": store.Ms(s.Clock.Now())},
		"state = 'reserved' AND ((event_kind = ? AND ref_id NOT IN (SELECT wak_id FROM outbox WHERE bat_id IN (SELECT bat_id FROM change_batches WHERE state = 'published'))) OR "+
			"(event_kind = ? AND ref_id NOT IN (SELECT out_id FROM outbox WHERE bat_id IN (SELECT bat_id FROM change_batches WHERE state = 'published'))) OR "+
			"(event_kind IN ('chat_plan',?) AND ref_id NOT IN (SELECT wak_id FROM wakes WHERE state IN ('queued','deferred','running','publish_pending'))))",
		contact, message, JobChatCheck)
	return err
}
