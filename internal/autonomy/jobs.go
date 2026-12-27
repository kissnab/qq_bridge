package autonomy

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const (
	JobChatCheck   = "chat_check"
	JobFloorScan   = "floor_scan"
	JobSleepResume = "sleep_resume"
)

type payload struct {
	Epoch    int64  `json:"chat_epoch"`
	FloorDay string `json:"floor_day,omitempty"`
}

func day(t time.Time) string { return t.In(time.Local).Format(time.DateOnly) }

func (s *Service) Register() {
	s.Sched.Register(scheduler.Handler{Kind: core.JobDailyBrief, Run: s.DailyBrief})
	s.Sched.Register(scheduler.Handler{Kind: JobPlanDue, Run: s.PlanDue})
	s.Sched.Register(scheduler.Handler{Kind: JobChatCheck, Run: s.Check})
	s.Sched.Register(scheduler.Handler{Kind: JobPlanReconcile, Run: s.ReconcilePlans, Periodic: func() (time.Duration, string) {
		if s.PlansEnabled() {
			return 15 * time.Minute, ""
		}
		return 0, ""
	}})
	s.Sched.Register(scheduler.Handler{Kind: JobFloorScan, Run: s.Scan, Periodic: func() (time.Duration, string) {
		if s.Enabled() {
			return 0, "20:00"
		}
		return 0, ""
	}})
	s.Sched.Register(scheduler.Handler{Kind: JobSleepResume, Periodic: func() (time.Duration, string) {
		return 0, s.resumeAt()
	}, Run: func(context.Context, store.Job) error {
		if s.resumeAt() != "" {
			s.Wake.Poke()
		}
		return nil
	}})
}

func (s *Service) resumeAt() string {
	cfg := s.cfg().Schedule
	if !cfg.Enabled {
		return ""
	}
	_, end, _ := strings.Cut(cfg.QuietHours, "-")
	return end
}

func (s *Service) schedule(ctx context.Context, tx *store.Tx, r store.AttentionRuntime, due time.Time, floor string) error {
	r.NextDueAt, r.UpdatedAt = due, s.Clock.Now()
	if err := store.Put(ctx, tx, &r); err != nil {
		return err
	}
	_, err := s.Sched.Schedule(ctx, tx, scheduler.JobSpec{Kind: JobChatCheck, Chat: r.Chat,
		DedupeKey: "chat_check:"+string(r.Chat), OnExists: scheduler.Replace, DueAt: due,
		Payload: payload{r.ChatEpoch, floor}, CreatedBy: "14"})
	return err
}

func (s *Service) OnEpochChanged(ctx context.Context, tx *store.Tx, chat core.ChatKey, epoch int64) error {
	if err := s.reconcilePlans(ctx, tx, chat); err != nil {
		return err
	}
	if c, ok, err := tx.GetChat(ctx, chat); err != nil {
		return err
	} else if ok && c.Status != store.ChatActive {
		// 同时终止 running 任务的续排。执行中的处理器仍由代次检查拦截。
		if _, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "cancelled",
			"ended_at": store.Ms(s.Clock.Now()), "followup_spec": ""},
			"chat=? AND kind IN ? AND state IN ('pending','running')", chat, []string{JobPlanDue, JobChatCheck}); err != nil {
			return err
		}
	}
	typ, _, _ := core.ParseChat(chat)
	if typ != core.ChatGroup {
		return nil
	}
	c, _, err := tx.GetChat(ctx, chat)
	if err != nil || c.ChatEpoch != epoch {
		return err
	}
	r, found, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ?", chat)
	if err != nil {
		return err
	}
	now := s.Clock.Now()
	if found && (r.ChatEpoch != epoch || !s.eligible(c)) {
		if err := s.Sched.CancelByChat(ctx, tx, JobChatCheck, chat); err != nil {
			return err
		}
		if r.PendingWak != "" {
			if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": wake.StateCancelled,
				"end_reason": "CHECK_EPOCH_STALE", "ended_at": store.Ms(now)}, "wak_id = ? AND state IN ?",
				r.PendingWak, []string{wake.StateQueued, wake.StateDeferred, wake.StateRunning}); err != nil { return err }
			if err := settleCheck(ctx, tx, r.PendingWak, false, now); err != nil {
				return err
			}
			r.PendingWak = ""
			if err := store.Put(ctx, tx, &r); err != nil {
				return err
			}
		}
		if err := s.decision(ctx, tx, chat, "CHECK_EPOCH_STALE"); err != nil {
			return err
		}
	}
	if !s.eligible(c) {
		return nil
	}
	// 仅无显式偏好的群跟随默认间隔，已发布的版本仍由模型管理。
	if found && r.ChatEpoch == epoch && r.SettingVer == "" {
		d := s.cfg().Autonomy.CheckDefaultInterval.Duration
		n, err := store.Update[store.AttentionState](ctx, tx, map[string]any{
			"interval_min": int64(d / time.Minute), "updated_at": store.Ms(now),
		}, "chat=? AND chat_epoch=? AND ver_id='' AND interval_min<>?", chat, epoch, int64(d/time.Minute))
		if err != nil {
			return err
		}
		if n > 0 && r.PendingWak == "" {
			due := now.Add(d)
			if r.CooldownUntil.After(due) {
				due = r.CooldownUntil
			}
			return s.schedule(ctx, tx, r, due, "")
		}
	}
	if !found || r.ChatEpoch != epoch {
		d := s.cfg().Autonomy.CheckDefaultInterval.Duration
		r = store.AttentionRuntime{Chat: chat, ChatEpoch: epoch, NextDueAt: now.Add(d)}
		if err := store.Put(ctx, tx, &store.AttentionState{Chat: chat, ChatEpoch: epoch,
			IntervalMin: int64(d/time.Minute), UpdatedAt: now}); err != nil { return err }
	} else if r.PendingWak != "" {
		_, alive, err := store.Get[store.Wake](ctx, tx, "wak_id = ? AND state IN ?", r.PendingWak,
			[]string{wake.StateQueued, wake.StateDeferred, wake.StateRunning, wake.StatePublishPending})
		if err != nil || alive {
			return err
		}
		r.PendingWak = ""
	} else if _, ok, err := store.Get[store.Job](ctx, tx, "kind = ? AND chat = ? AND state IN ?", JobChatCheck, chat, []string{"pending","running"}); err != nil || ok {
		return err
	}
	return s.schedule(ctx, tx, r, r.NextDueAt, "")
}

func (s *Service) Recover(ctx context.Context) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		if err := s.releaseOrphans(ctx, tx); err != nil {
			return err
		}
		return s.syncJobs(ctx, tx)
	})
}

// ApplyHotConfig 与巡群、计划处理器共用写事务队列，避免旧排程覆盖新配置。
func (s *Service) ApplyHotConfig(ctx context.Context, cfg config.Config) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		s.UpdateConfig(cfg)
		return s.syncJobs(ctx, tx)
	})
}

func (s *Service) syncJobs(ctx context.Context, tx *store.Tx) error {
	if s.PlansEnabled() {
		if _, err := s.Sched.Schedule(ctx, tx, scheduler.JobSpec{Kind: JobPlanReconcile,
			DedupeKey: "periodic:" + JobPlanReconcile, OnExists: scheduler.Keep,
			DueAt: s.Clock.Now().Add(15 * time.Minute), CreatedBy: "14"}); err != nil {
			return err
		}
	} else {
		if err := s.Sched.CancelPeriodic(ctx, tx, JobPlanReconcile); err != nil {
			return err
		}
	}
	if err := s.reconcilePlans(ctx, tx, ""); err != nil {
		return err
	}
	end := s.resumeAt()
	for _, task := range []struct {
		kind    string
		enabled bool
		at      string
	}{{JobFloorScan, s.Enabled(), "20:00"}, {JobSleepResume, end != "", end}} {
		kind, enabled := task.kind, task.enabled
		if !enabled {
			if err := s.Sched.CancelPeriodic(ctx, tx, kind); err != nil {
				return err
			}
			continue
		}
		// 首次启动时通用调度器会立即补跑昨天的任务。这里只补今天已错过的扫描。
		now := s.Clock.Now()
		due, err := time.ParseInLocation("2006-01-02 15:04", day(now)+" "+task.at, time.Local)
		if err != nil {
			return err
		}
		if !due.After(now) {
			done, err := store.Count[store.Job](ctx, tx, "kind = ? AND state = 'done' AND ended_at >= ?", kind, store.Ms(due))
			if err != nil {
				return err
			}
			if done > 0 || kind == JobSleepResume {
				due = due.AddDate(0, 0, 1)
			}
		}
		if _, err := s.Sched.Schedule(ctx, tx, scheduler.JobSpec{Kind: kind, DedupeKey: "periodic:" + kind,
			OnExists: scheduler.Replace, DueAt: due, CreatedBy: "14"}); err != nil {
			return err
		}
	}
	chats, err := store.List[store.Chat](ctx, tx, "", 0, "type = ? AND (status = ? OR chat IN (SELECT chat FROM attention_runtime))", core.ChatGroup, store.ChatActive)
	if err != nil {
		return err
	}
	for _, c := range chats {
		if err := s.OnEpochChanged(ctx, tx, c.Key, c.ChatEpoch); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Scan(ctx context.Context, _ store.Job) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.Clock.Now()
		rows, err := store.List[store.AttentionRuntime](ctx, tx, "chat", 0, "floor_day <> ? AND pending_wak = ''", day(now))
		if err != nil {
			return err
		}
		for _, r := range rows {
			c, _, err := tx.GetChat(ctx, r.Chat)
			if err != nil {
				return err
			}
			if !s.eligible(c) || c.ChatEpoch != r.ChatEpoch {
				continue
			}
			ok, err := store.InsertIgnore(ctx, tx, &store.AutonomyEvent{EventKey: "scan:"+day(now)+":"+string(r.Chat),
				BusinessDay: day(now), EventKind: JobFloorScan, Chat: r.Chat, State: "consumed", CreatedAt: now, UpdatedAt: now})
			if err != nil {
				return err
			}
			if ok {
				if err := s.schedule(ctx, tx, r, now, day(now)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Service) delay(interval, streak int64) time.Duration {
	a := s.cfg().Autonomy
	return max(time.Minute, min(time.Duration(interval)*time.Minute << min(streak, 2), a.CheckMaxInterval.Duration))
}

// 明确触发检查整个未处理区间，普通新消息只看本次运行冻结的范围。
func (s *Service) checkMessages(ctx context.Context, tx *store.Tx, chat core.ChatKey, after, through int64) (core.ReasonCode, error) {
	if s.HasPendingDebounce != nil && s.HasPendingDebounce(chat) {
		return "WAKE_DEFERRED", nil
	}
	q := "chat = ? AND kind = 'chat' AND from_self = 0 AND recalled_at = 0 AND msg_seq > ?"
	args := []any{chat, after}
	var ignored []core.PersonKey
	for _, id := range s.cfg().Router.IgnoredSenders {
		ignored = append(ignored, core.QQPerson(id))
	}
	if len(ignored) > 0 {
		q += " AND sender NOT IN ?"
		args = append(args, ignored)
	}
	_, explicit, err := store.Get[store.Message](ctx, tx, q+" AND (at_me = 1 OR reply_to_me = 1 OR name_mention = 1)", args...)
	if err != nil || explicit {
		return "WAKE_DEFERRED", err
	}
	if through > 0 {
		q += " AND msg_seq <= ?"
		args = append(args, through)
	}
	_, fresh, err := store.Get[store.Message](ctx, tx, q, args...)
	if !fresh {
		return "CHECK_NO_NEW_MSG", err
	}
	return "", err
}

func (s *Service) CheckGateTx(ctx context.Context, tx *store.Tx, w store.Wake) (string, error) {
	if w.Kind == planEvent {
		return s.planGate(ctx, tx, w)
	}
	c, ok, err := tx.GetChat(ctx, w.Chat)
	if err != nil || !ok || !s.eligible(c) || len(w.Triggers) == 0 {
		return "CHECK_EPOCH_STALE", err
	}
	for _, t := range w.Triggers {
		if t.ChatEpoch != c.ChatEpoch {
			return "CHECK_EPOCH_STALE", nil
		}
	}
	_, ok, err = store.Get[store.AttentionRuntime](ctx, tx, "chat = ? AND chat_epoch = ? AND pending_wak = ?", w.Chat, c.ChatEpoch, w.ID)
	if err != nil || !ok {
		return "CHECK_EPOCH_STALE", err
	}
	cs, _, err := store.Get[store.ChatState](ctx, tx, "chat = ?", w.Chat)
	if err != nil {
		return "", err
	}
	reason, err := s.checkMessages(ctx, tx, w.Chat, cs.ProcessedSeq, w.RangeToSeq)
	return string(reason), err
}

func (s *Service) Check(ctx context.Context, j store.Job) error {
	var p payload
	if err := json.Unmarshal(j.Payload, &p); err != nil {
		return err
	}
	err := s.DB.Write(ctx, func(tx *store.Tx) error {
		c, _, err := tx.GetChat(ctx, j.Chat)
		if err != nil {
			return err
		}
		if !s.eligible(c) || c.ChatEpoch != p.Epoch {
			return s.decision(ctx, tx, j.Chat, "CHECK_EPOCH_STALE")
		}
		r, ok, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ? AND chat_epoch = ?", j.Chat, p.Epoch)
		if err != nil || !ok || r.PendingWak != "" {
			return err
		}
		now := s.Clock.Now()
		if store.Ms(r.NextDueAt) > store.Ms(now) {
			return nil
		}
		st, ok, err := store.Get[store.AttentionState](ctx, tx, "chat = ? AND chat_epoch = ?", j.Chat, p.Epoch)
		if err != nil || !ok {
			return err
		}
		r.LastPollAt = now
		next := now.Add(s.delay(st.IntervalMin, 0))
		deferTo := func(due time.Time, code core.ReasonCode) error {
			if err := s.decision(ctx, tx, j.Chat, code); err != nil {
				return err
			}
			return s.schedule(ctx, tx, r, due, "")
		}
		cs, _, err := store.Get[store.ChatState](ctx, tx, "chat = ?", j.Chat)
		if err != nil {
			return err
		}
		if now.Before(cs.MutedUntil) {
			return deferTo(next, "CHECK_MUTED")
		}
		reason, err := s.checkMessages(ctx, tx, j.Chat, cs.ProcessedSeq, 0)
		if err != nil {
			return err
		}
		if reason == "WAKE_DEFERRED" {
			return deferTo(next, reason)
		}
		if reason == "CHECK_NO_NEW_MSG" {
			r.EmptyStreak++
			return deferTo(now.Add(s.delay(st.IntervalMin, r.EmptyStreak)), "CHECK_NO_NEW_MSG")
		}
		if end := wake.QuietUntil(s.cfg().Schedule, now); !end.IsZero() {
			return deferTo(end.Add(rand.N(10*time.Minute)), "CHECK_QUIET_HOURS")
		}
		if _, busy, err := store.Get[store.AutonomyEvent](ctx, tx, "event_kind = ? AND chat = ? AND state = 'reserved'", contact, j.Chat); err != nil {
			return err
		} else if busy {
			return deferTo(next, "CHECK_COOLDOWN")
		}
		if now.Before(r.CooldownUntil) {
			return deferTo(r.CooldownUntil, "CHECK_COOLDOWN")
		}
		a := s.cfg().Autonomy
		full, err := limited(ctx, tx, j.Chat, JobChatCheck, day(now), a.CheckGlobalDaily, a.CheckPerChatDaily)
		if err != nil {
			return err
		}
		floor := p.FloorDay == day(now) && r.FloorDay != day(now)
		// 当开启了主动发言但今日主动联系额度已用完时，非保底巡群降频为低频只读（至少 3 倍基础间隔且不低于 3 小时），减少无效消耗。
		if !floor && a.ActiveSendEnabled && allowed(j.Chat, a.ActiveSendAllowChats) && !r.LastCheckAt.IsZero() {
			sendFull, err := limited(ctx, tx, j.Chat, contact, day(now), a.ActiveSendGlobalDaily, a.ActiveSendPerChatDaily)
			if err != nil {
				return err
			}
			if sendFull {
				roDelay := max(s.delay(st.IntervalMin, 0)*3, 3*time.Hour)
				if roDue := r.LastCheckAt.Add(roDelay); now.Before(roDue) {
					return deferTo(roDue, "CHECK_READONLY_THROTTLED")
				}
			}
		}
		code := core.ReasonCode("CHECK_DAILY_LIMIT")
		if !full && !floor {
			code, err = s.budgetReason(ctx, tx, usage.ScopeCheck)
			if err != nil {
				return err
			}
			full = code != ""
		}
		if full && r.FloorDay == day(now) {
			return deferTo(next, code)
		}
		if code == "BUDGET_PRIORITY_RESERVED" {
			if err := s.decision(ctx, tx, j.Chat, code); err != nil {
				return err
			}
		}
		floor = floor || full
		if floor {
			floorCode, err := s.budgetReason(ctx, tx, usage.ScopeCheckFloor)
			if err != nil {
				return err
			}
			if floorCode == "BUDGET_PRIORITY_RESERVED" && floorCode != code {
				if err := s.decision(ctx, tx, j.Chat, floorCode); err != nil {
					return err
				}
			}
			if floorCode != "" || !s.Wake.CheckHealthyTx(ctx, tx, j.Chat) {
				return deferTo(next, "CHECK_GUARANTEE_DEFERRED")
			}
		}
		res, err := s.Wake.EnqueueTx(ctx, tx, wake.Request{Kind: JobChatCheck, Chat: j.Chat,
			Trigger: store.Trigger{Floor: floor, ChatEpoch: p.Epoch, Reason: "WAKE_CREATED"}})
		if err != nil {
			return err
		}
		if res.Outcome == wake.Returned {
			return deferTo(next, "WAKE_DEFERRED")
		}
		if floor {
			if err := s.decision(ctx, tx, j.Chat, "CHECK_GUARANTEE_USED"); err != nil {
				return err
			}
		}
		if err := reserve(ctx, tx, JobChatCheck, j.Chat, res.Wake, now); err != nil {
			return err
		}
		r.PendingWak, r.LastCheckAt, r.UpdatedAt = res.Wake, now, now
		r.NextDueAt = next
		return store.Put(ctx, tx, &r)
	})
	if err == nil {
		s.Wake.Poke()
	}
	return err
}

func (s *Service) budgetReason(ctx context.Context, tx *store.Tx, scope usage.Scope) (core.ReasonCode, error) {
	err := s.Ledger.CheckInitialTx(ctx, tx, scope, 0)
	var short *usage.ErrInsufficient
	if errors.Is(err, usage.ErrPriorityReserved) {
		return "BUDGET_PRIORITY_RESERVED", nil
	}
	if errors.As(err, &short) {
		return "CHECK_BUDGET_LIMIT", nil
	}
	return "", err
}
