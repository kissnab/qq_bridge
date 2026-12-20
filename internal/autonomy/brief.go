package autonomy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const briefPrefix = "out_brief_"

func (s *Service) briefEnabled() bool {
	return s.Config.Autonomy.Enabled && s.Config.Reflect.DailyBriefToMaintainer
}

// DailyBrief 将预占和系统消息一起提交。最终状态由发送器的 SettleSend 结算。
func (s *Service) DailyBrief(ctx context.Context, j store.Job) error {
	if !s.briefEnabled() {
		return nil
	}
	if core.QQForbidden(ctx) {
		return errors.New("内部任务禁止 QQ 外发")
	}
	var day string
	if err := json.Unmarshal(j.Payload, &day); err != nil {
		return err
	}
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return err
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.Clock.Now()
		if end := wake.QuietUntil(s.Config.Schedule, now); !end.IsZero() {
			return &scheduler.DeferError{Until: end}
		}
		stats, ok, err := store.Get[store.DailyStat](ctx, tx, "day=?", day)
		if err != nil || !ok {
			return err
		}
		chat := s.Config.IdentityInfo().MaintainerChat()
		id := core.NewID("out_brief")
		added, err := store.InsertIgnore(ctx, tx, &store.AutonomyEvent{
			EventKey: "brief:" + day, BusinessDay: day, EventKind: "brief", Chat: chat,
			RefID: id, State: "reserved", CreatedAt: now, UpdatedAt: now,
		})
		if err != nil || !added {
			return err
		}
		// 固定顺序：收、发、成功唤醒、放弃唤醒、新记忆、摘要。
		body := fmt.Sprintf("%d %d %d %d %d %d", stats.MsgsReceived, stats.MsgsSent,
			stats.WakesSucceeded, stats.WakesAbandoned, stats.MemoriesCreated, stats.EpisodesCreated)
		return tx.InsertOutbox(ctx, store.Outbox{ID: id, Source: "system", Chat: chat, Kind: "text",
			Text: body, State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(s.Config.Send.ExpireSystem.Duration)})
	})
}
