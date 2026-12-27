package reflect

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const freeKey = "periodic:free_time"

func freeEnabled(c config.Config) bool {
	return c.Autonomy.Enabled && c.Autonomy.FreeTimeEnabled && len(c.Schedule.FreeTimeSlots) > 0
}

// payload 保存原始时段，静默、槽位延期及重启改变 due_at 时仍能合并积压。
func freeJob(at time.Time) scheduler.JobSpec {
	return scheduler.JobSpec{Kind: core.JobFreeTime, DedupeKey: freeKey, OnExists: scheduler.Replace,
		DueAt: at, Payload: store.Ms(at), CreatedBy: "14"}
}

func freeSlots(day time.Time, c config.Config) []time.Time {
	var slots []time.Time
	for _, hhmm := range c.Schedule.FreeTimeSlots {
		at, err := time.ParseInLocation("2006-01-02 15:04", day.In(zone).Format(time.DateOnly)+" "+hhmm, zone)
		if err == nil {
			slots = append(slots, at)
		}
	}
	slices.SortFunc(slots, time.Time.Compare)
	return slices.Compact(slots)
}

func freeCursor(j store.Job) time.Time {
	var ms int64
	if json.Unmarshal(j.Payload, &ms) == nil && ms > 0 {
		return core.FromMillis(ms).In(zone)
	}
	return j.DueAt.In(zone)
}

func (s *Service) RecoverFreeTime(ctx context.Context) error {
	return s.syncFreeTime(ctx, true)
}

// SyncFreeTime 热更新只安排未来的槽位，不补跑旧配置的积压。
func (s *Service) SyncFreeTime(ctx context.Context) error {
	return s.syncFreeTime(ctx, false)
}

func (s *Service) syncFreeTime(ctx context.Context, recoverMissed bool) error {
	ctx = core.WithoutQQ(ctx)
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		c := s.cfg()
		now := s.Clock.Now().In(zone)
		slots := freeSlots(now, c)
		if !freeEnabled(c) || len(slots) == 0 {
			return s.Scheduler.CancelPeriodic(ctx, tx, core.JobFreeTime)
		}
		next := slots[0].AddDate(0, 0, 1)
		for _, at := range slots {
			if at.After(now) {
				next = at
				break
			}
		}
		if recoverMissed {
			j, ok, err := store.Get[store.Job](ctx, tx, "dedupe_key=? AND state='pending'", freeKey)
			if err != nil {
				return err
			}
			if !ok {
				next = slots[0]
			} else if !freeCursor(j).After(now) {
				return nil
			}
		}
		_, err := s.Scheduler.Schedule(ctx, tx, freeJob(next))
		return err
	})
}

func (s *Service) FreeTime(ctx context.Context, j store.Job) error {
	ctx = core.WithoutQQ(ctx)
	c := s.cfg()
	if !freeEnabled(c) {
		return nil
	}
	now := s.Clock.Now().In(zone)
	if end := wake.QuietUntil(c.Schedule, now); !end.IsZero() {
		return &scheduler.DeferError{Until: end}
	}
	if s.FreeSlot != nil {
		release, err := s.FreeSlot(ctx)
		if err != nil {
			return err
		}
		if release == nil {
			return scheduler.ErrPending
		}
		defer release()
	}
	first := freeCursor(j)
	if first.IsZero() {
		first = now
	}
	if first.After(now) {
		return &scheduler.DeferError{Until: first}
	}
	// 每个时段独立折算已过的天数，停机数年也只需遍历一天的时段。
	count := 0
	var next time.Time
	for _, at := range freeSlots(now, c) {
		if !at.After(now) {
			at = at.AddDate(0, 0, 1)
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
		last := at.AddDate(0, 0, -1)
		if !last.Before(first) {
			count += 1 + int(last.Sub(first)/(24*time.Hour))
		}
	}
	if next.IsZero() {
		return nil
	}
	var scheduled bool
	if err := s.DB.Write(ctx, func(tx *store.Tx) error {
		current := s.cfg()
		if !freeEnabled(current) || !slices.Equal(current.Schedule.FreeTimeSlots, c.Schedule.FreeTimeSlots) {
			return nil
		}
		scheduled = true
		if count > 1 {
			if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "14", SubjectType: "job",
				SubjectID: j.ID, Outcome: "coalesced", Reason: "FREE_TIME_MISSED",
				Detail: map[string]any{"missed": count - 1}}); err != nil {
				return err
			}
		}
		_, err := s.Scheduler.Schedule(ctx, tx, freeJob(next))
		return err
	}); err != nil {
		return err
	}
	if !scheduled {
		return nil
	}
	return s.runFree(ctx)
}
