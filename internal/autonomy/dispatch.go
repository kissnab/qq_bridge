package autonomy

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const (
	JobPlanDue = "plan_due"
	JobPlanReconcile = "plan_reconcile"
	planEvent = "chat_plan"
)

type planPayload struct {
	ID string `json:"plan_id"`
	Ver string `json:"ver_id"`
	Epoch int64 `json:"target_epoch"`
}

func (s *Service) schedulePlan(ctx context.Context, tx *store.Tx, p store.Plan, due time.Time) error {
	if !s.planAllowed(p.TargetChat) {
		return nil
	}
	_, err := s.Sched.Schedule(ctx, tx, scheduler.JobSpec{Kind: JobPlanDue, DedupeKey: p.JobKey, Chat: p.TargetChat,
		Payload: planPayload{p.PlanID, p.VerID, p.TargetEpoch}, DueAt: due, ExpiresAt: p.ExpiresAt, OnExists: scheduler.Replace, CreatedBy: "14"})
	return err
}

func (s *Service) validPlan(ctx context.Context, tx *store.Tx, p store.Plan) (bool, error) {
	if !s.Clock.Now().Before(p.ExpiresAt) {
		return false, s.terminal(ctx, tx, p, "expired", "PLAN_EXPIRED")
	}
	c, ok, err := tx.GetChat(ctx, p.TargetChat)
	if err != nil {
		return false, err
	}
	if !ok || c.Status != store.ChatActive || c.ChatEpoch != p.TargetEpoch {
		return false, s.terminal(ctx, tx, p, "invalid", "PLAN_INVALIDATED")
	}
	return true, nil
}

func bound(ctx context.Context, tx *store.Tx, p store.Plan) (bool, error) {
	_, ok, err := store.Get[store.PlanDispatch](ctx, tx, `plan_id=? AND ver_id=? AND state IN ('queued','running')
		AND wak_id IN (SELECT wak_id FROM wakes WHERE kind='chat_plan' AND chat=? AND state IN ('queued','running','deferred','publish_pending'))`, p.PlanID, p.VerID, p.TargetChat)
	return ok, err
}

func (s *Service) ReconcilePlans(ctx context.Context, _ store.Job) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error { return s.reconcilePlans(ctx, tx, "") })
}

func (s *Service) reconcilePlans(ctx context.Context, tx *store.Tx, chat core.ChatKey) error {
	cond := "state='scheduled'"
	var args []any
	if chat != "" {
		cond += " AND target_chat=?"
		args = append(args, chat)
	}
	rows, err := store.List[store.Plan](ctx, tx, "due_at", 0, cond, args...)
	if err != nil {
		return err
	}
	for _, p := range rows {
		ok, err := s.validPlan(ctx, tx, p)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if !s.planAllowed(p.TargetChat) {
			if p.JobKey != "" {
				if err := s.Sched.CancelByKey(ctx, tx, p.JobKey); err != nil {
					return err
				}
			}
			continue
		}
		busy, err := bound(ctx, tx, p)
		if err != nil {
			return err
		}
		if busy {
			continue
		}
		if p.JobKey == "" {
			p.JobKey = "plan_due:" + p.VerID
			if _, err := store.Update[store.Plan](ctx, tx, map[string]any{"job_key": p.JobKey, "updated_at": store.Ms(s.Clock.Now())}, "plan_id=? AND ver_id=?", p.PlanID, p.VerID); err != nil {
				return err
			}
		}
		j, exists, err := store.Get[store.Job](ctx, tx, "dedupe_key=? AND state IN ('pending','running')", p.JobKey)
		if err != nil {
			return err
		}
		var payload planPayload
		if exists && j.Kind == JobPlanDue && j.Chat == p.TargetChat && json.Unmarshal(j.Payload, &payload) == nil &&
			payload.ID == p.PlanID && payload.Ver == p.VerID && payload.Epoch == p.TargetEpoch {
			continue
		}
		if err := s.schedulePlan(ctx, tx, p, p.DueAt); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) postpone(ctx context.Context, tx *store.Tx, p store.Plan) error {
	now := s.Clock.Now()
	due := now.Add(time.Minute)
	if end := wake.QuietUntil(s.cfg().Schedule, now); !end.IsZero() {
		due = end.Add(rand.N(10*time.Minute))
		if !due.Before(p.ExpiresAt) {
			return s.terminal(ctx, tx, p, "expired", "PLAN_EXPIRED")
		}
	}
	return s.schedulePlan(ctx, tx, p, due)
}

func (s *Service) noReply(ctx context.Context, tx *store.Tx, chat core.ChatKey) (bool, error) {
	typ, qq, _ := core.ParseChat(chat)
	n := s.cfg().Autonomy.PlanNoReplyLimit
	if typ != core.ChatPrivate || n <= 0 {
		return false, nil
	}
	rows, err := store.List[store.AutonomyEvent](ctx, tx, "updated_at DESC", n, `chat=? AND event_kind='active_contact' AND state='consumed'
		AND ref_id IN (SELECT wak_id FROM wakes WHERE kind='chat_plan')`, chat)
	if err != nil || len(rows) < n {
		return false, err
	}
	for _, id := range s.cfg().Router.IgnoredSenders {
		if id == qq {
			return true, nil
		}
	}
	_, replied, err := store.Get[store.Message](ctx, tx, `chat=? AND sender=? AND from_self=0 AND kind='chat' AND recalled_at=0
		AND received_at>? AND (platform_time=0 OR platform_time>=?)`, chat, core.QQPerson(qq), store.Ms(rows[n - 1].UpdatedAt), store.Ms(rows[n - 1].UpdatedAt.Truncate(time.Second)))
	return !replied, err
}

func (s *Service) planReason(ctx context.Context, tx *store.Tx, chat core.ChatKey) (core.ReasonCode, error) {
	a := s.cfg().Autonomy
	if !a.ActiveSendEnabled || !allowed(chat, a.ActiveSendAllowChats) {
		return "ACTIVE_SEND_DISABLED", nil
	}
	if paused, err := s.noReply(ctx, tx, chat); err != nil || paused {
		return "PLAN_NO_REPLY_PAUSED", err
	}
	full, err := limited(ctx, tx, chat, planEvent, day(s.Clock.Now()), a.PlanDailyGlobal, a.PlanDailyPerChat)
	if err != nil || full {
		return "PLAN_RATE_LIMITED", err
	}
	return "", nil
}

func (s *Service) PlanDue(ctx context.Context, j store.Job) error {
	var x planPayload
	if err := json.Unmarshal(j.Payload, &x); err != nil {
		return err
	}
	err := s.DB.Write(ctx, func(tx *store.Tx) error {
		p, ok, err := store.Get[store.Plan](ctx, tx, "plan_id=? AND ver_id=? AND target_epoch=? AND target_chat=? AND state='scheduled'", x.ID, x.Ver, x.Epoch, j.Chat)
		if err != nil {
			return err
		}
		if !ok {
			return s.decision(ctx, tx, j.Chat, "PLAN_SUPERSEDED")
		}
		if ok, err := s.validPlan(ctx, tx, p); err != nil || !ok {
			return err
		}
		now := s.Clock.Now()
		if !s.planAllowed(j.Chat) || p.DueAt.After(now) || j.DueAt.After(now) {
			return nil
		}
		if busy, err := bound(ctx, tx, p); err != nil || busy {
			return err
		}
		if !wake.QuietUntil(s.cfg().Schedule, now).IsZero() || s.HasPendingDebounce != nil && s.HasPendingDebounce(j.Chat) {
			return s.postpone(ctx, tx, p)
		}
		_, merging, err := store.Get[store.Wake](ctx, tx, "chat=? AND kind='chat_plan' AND state IN ('queued','deferred')", j.Chat)
		if err != nil {
			return err
		}
		if !merging {
			reason, err := s.planReason(ctx, tx, j.Chat)
			if err != nil {
				return err
			}
			if reason != "" {
				if err := s.decision(ctx, tx, j.Chat, reason); err != nil {
					return err
				}
				return s.postpone(ctx, tx, p)
			}
		}
		rows, err := store.List[store.Plan](ctx, tx, "due_at,plan_id", 0, "target_chat=? AND target_epoch=? AND state='scheduled' AND due_at<=? AND expires_at>?", j.Chat, x.Epoch, store.Ms(now), store.Ms(now))
		if err != nil {
			return err
		}
		for _, r := range rows {
			if busy, err := bound(ctx, tx, r); err != nil {
				return err
			} else if busy {
				continue
			}
			res, err := s.Wake.EnqueueTx(ctx, tx, wake.Request{Kind: planEvent, Chat: j.Chat,
				Trigger: store.Trigger{ChatEpoch: x.Epoch, Reason: "WAKE_CREATED", Deadline: store.Ms(r.ExpiresAt)}})
			if err != nil {
				return err
			}
			switch res.Outcome {
			case wake.Returned:
				return s.postpone(ctx, tx, p)
			case wake.Created:
				if err := reserve(ctx, tx, planEvent, j.Chat, res.Wake, now); err != nil {
					return err
				}
			case wake.Merged:
				if err := s.decision(ctx, tx, j.Chat, "PLAN_MERGED"); err != nil {
					return err
				}
			}
			if err := s.filterNote(ctx, tx, &r); err != nil {
				return err
			}
			if err := store.Put(ctx, tx, &store.PlanDispatch{PlanID: r.PlanID, VerID: r.VerID, WakID: res.Wake, State: "queued", CreatedAt: now, UpdatedAt: now}); err != nil {
				return err
			}
			if err := s.Sched.CancelByKey(ctx, tx, r.JobKey); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && s.Wake != nil {
		s.Wake.Poke()
	}
	return err
}

func (s *Service) filterNote(ctx context.Context, tx *store.Tx, p *store.Plan) error {
	if p.Note != "" && !s.cfg().IdentityInfo().IsMaintainerChat(p.TargetChat) &&
		!visibility.PlanVisible(ctx, tx, p.PlanID, p.VerID, p.ExposureComplete, p.TargetChat) {
		p.Note = ""
		return s.decision(ctx, tx, p.TargetChat, "PLAN_NOTE_WITHHELD")
	}
	return nil
}

func bindings(ctx context.Context, tx *store.Tx, w store.Wake) ([]store.Plan, error) {
	return store.List[store.Plan](ctx, tx, "due_at,plan_id", 0, `target_chat=? AND state='scheduled' AND EXISTS
		(SELECT 1 FROM plan_dispatches d WHERE d.plan_id=plans.plan_id AND d.ver_id=plans.ver_id AND d.wak_id=? AND d.state IN ('queued','running'))`, w.Chat, w.ID)
}

// 合并唤醒只移除被替代的触发，最后一条离队时释放预占。
func (s *Service) detachQueued(ctx context.Context, tx *store.Tx, p store.Plan, now time.Time) error {
	w, ok, err := store.Get[store.Wake](ctx, tx, `kind='chat_plan' AND state IN ('queued','deferred')
		AND wak_id IN (SELECT wak_id FROM plan_dispatches WHERE plan_id=? AND ver_id=?)`, p.PlanID, p.VerID)
	if err != nil || !ok {
		return err
	}
	for i, t := range w.Triggers {
		if t.Deadline == store.Ms(p.ExpiresAt) && t.ChatEpoch == p.TargetEpoch {
			w.Triggers = append(w.Triggers[:i], w.Triggers[i + 1:]...)
			break
		}
	}
	if len(w.Triggers) > 0 {
		data, err := json.Marshal(w.Triggers)
		if err != nil {
			return err
		}
		_, err = store.Update[store.Wake](ctx, tx, map[string]any{"triggers_json": string(data)}, "wak_id=?", w.ID)
		return err
	}
	if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": wake.StateCancelled, "ended_at": store.Ms(now), "end_reason": "PLAN_SUPERSEDED"}, "wak_id=?", w.ID); err != nil {
		return err
	}
	return settle(ctx, tx, planEvent, w.ID, false, now)
}

func (s *Service) planGate(ctx context.Context, tx *store.Tx, w store.Wake) (string, error) {
	c, ok, err := tx.GetChat(ctx, w.Chat)
	a := s.cfg().Autonomy
	if !a.ActiveSendEnabled || !allowed(w.Chat, a.ActiveSendAllowChats) {
		return "ACTIVE_SEND_DISABLED", nil
	}
	if !wake.QuietUntil(s.cfg().Schedule, s.Clock.Now()).IsZero() {
		return "WAKE_QUIET_HOURS", nil
	}
	if err != nil || !ok || c.Status != store.ChatActive || !s.planAllowed(w.Chat) {
		return "PLAN_INVALIDATED", err
	}
	rows, err := bindings(ctx, tx, w)
	if err != nil || len(rows) == 0 || len(rows) != len(w.Triggers) {
		return "PLAN_SUPERSEDED", err
	}
	now := s.Clock.Now()
	for _, p := range rows {
		if p.TargetEpoch != c.ChatEpoch || p.DueAt.After(now) || !p.ExpiresAt.After(now) {
			return "PLAN_SUPERSEDED", nil
		}
	}
	if _, ok, err := store.Get[store.AutonomyEvent](ctx, tx, "event_key=? AND state='reserved' AND business_day=?", planEvent + ":" + w.ID, day(now)); err != nil || !ok {
		return "PLAN_RATE_LIMITED", err
	}
	if paused, err := s.noReply(ctx, tx, w.Chat); err != nil || paused {
		return "PLAN_NO_REPLY_PAUSED", err
	}
	if s.HasPendingDebounce != nil && s.HasPendingDebounce(w.Chat) {
		return "WAKE_DEFERRED", nil
	}
	return "", nil
}

func (s *Service) PlanContextTx(ctx context.Context, tx *store.Tx, w store.Wake, att string) ([]store.Plan, error) {
	if reason, err := s.planGate(ctx, tx, w); err != nil {
		return nil, err
	} else if reason != "" {
		return nil, ErrPlanTarget
	}
	rows, err := bindings(ctx, tx, w)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if err := s.filterNote(ctx, tx, &rows[i]); err != nil {
			return nil, err
		}
	}
	_, err = store.Update[store.PlanDispatch](ctx, tx, map[string]any{"att_id": att, "state": "running", "updated_at": store.Ms(s.Clock.Now())}, "wak_id=? AND state IN ('queued','running')", w.ID)
	return rows, err
}

func (s *Service) finishPlans(ctx context.Context, tx *store.Tx, w store.Wake, success, failed bool) error {
	now := s.Clock.Now()
	if err := settle(ctx, tx, planEvent, w.ID, success, now); err != nil {
		return err
	}
	rows, err := bindings(ctx, tx, w)
	if err != nil {
		return err
	}
	state, reason := "failed", "WAKE_ABANDONED"
	if success {
		n, err := store.Count[store.Outbox](ctx, tx, "wak_id=?", w.ID)
		if err != nil {
			return err
		}
		state, reason = "completed", ""
		if n == 0 {
			state, reason = "skipped", "PLAN_SKIPPED"
		}
	}
	for _, p := range rows {
		if ok, err := s.validPlan(ctx, tx, p); err != nil {
			return err
		} else if !ok {
			continue
		}
		if success || failed {
			if err := s.terminal(ctx, tx, p, state, reason); err != nil {
				return err
			}
		} else {
			if _, err := store.Update[store.PlanDispatch](ctx, tx, map[string]any{"state": "scheduled", "updated_at": store.Ms(now)}, "plan_id=? AND ver_id=?", p.PlanID, p.VerID); err != nil {
				return err
			}
			if err := s.postpone(ctx, tx, p); err != nil {
				return err
			}
		}
	}
	return nil
}
