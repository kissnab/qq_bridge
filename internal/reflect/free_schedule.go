package reflect

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const freeKey = "periodic:free_time"

func (s *Service) freeEnabled() bool {
	return s.Config.Autonomy.Enabled && s.Config.Autonomy.FreeTimeEnabled && len(s.Config.Schedule.FreeTimeSlots) > 0
}

// payload 保存原始时段，静默、槽位延期及重启改变 due_at 时仍能合并积压。
func freeJob(at time.Time) scheduler.JobSpec {
	return scheduler.JobSpec{Kind: core.JobFreeTime, DedupeKey: freeKey, OnExists: scheduler.Replace,
		DueAt: at, Payload: store.Ms(at), CreatedBy: "14"}
}

func (s *Service) slots(day time.Time) []time.Time {
	var slots []time.Time
	for _, hhmm := range s.Config.Schedule.FreeTimeSlots {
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
	ctx = core.WithoutQQ(ctx)
	if !s.freeEnabled() {
		return nil
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.Clock.Now().In(zone)
		slots := s.slots(now)
		if len(slots) == 0 {
			return nil
		}
		first := slots[0]
		j, ok, err := store.Get[store.Job](ctx, tx, "dedupe_key=? AND state='pending'", freeKey)
		if err != nil {
			return err
		}
		if ok {
			cursor := freeCursor(j)
			if !cursor.After(now) {
				return nil
			}
			// 配置变更后以新时段为准，不回放已经执行过的检查。
			first = s.slots(now.AddDate(0, 0, 1))[0]
			for _, at := range slots {
				if at.After(now) {
					first = at
					break
				}
			}
		}
		_, err = s.Scheduler.Schedule(ctx, tx, freeJob(first))
		return err
	})
}

func (s *Service) FreeTime(ctx context.Context, j store.Job) error {
	ctx = core.WithoutQQ(ctx)
	if !s.freeEnabled() {
		return nil
	}
	now := s.Clock.Now().In(zone)
	if end := wake.QuietUntil(s.Config.Schedule, now); !end.IsZero() {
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
	for _, at := range s.slots(now) {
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
	if err := s.DB.Write(ctx, func(tx *store.Tx) error {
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
	return s.runFree(ctx)
}
