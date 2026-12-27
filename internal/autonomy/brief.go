package autonomy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

const briefPrefix = "out_brief_"

func (s *Service) briefEnabled() bool {
	cfg := s.cfg()
	return cfg.Autonomy.Enabled && cfg.Reflect.DailyBriefToMaintainer
}

// briefTargetTime 计算业务日 day 次日早上的指定汇报时间；未配置则返回零值。
func briefTargetTime(day, hhmm string, loc *time.Location) time.Time {
	hhmm = strings.TrimSpace(hhmm)
	if hhmm == "" {
		return time.Time{}
	}
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return time.Time{}
	}
	t, err := time.Parse("15:04", hhmm)
	if err != nil {
		return time.Time{}
	}
	if loc == nil {
		loc = time.Local
	}
	next := d.AddDate(0, 0, 1)
	return time.Date(next.Year(), next.Month(), next.Day(), t.Hour(), t.Minute(), 0, 0, loc)
}

// formatBriefCard 渲染人类可读的昨日运行状态文本小卡片。
func formatBriefCard(day string, stats store.DailyStat) string {
	return fmt.Sprintf(
		"📋 昨日状态 · %s\n消息：收 %d 条 / 发 %d 条\n运行：唤醒 %d 次（放弃 %d）· 看图 %d 张\n沉淀：新记忆 %d 条 / 摘要 %d 段 · 告警 %d 条",
		day,
		stats.MsgsReceived, stats.MsgsSent,
		stats.WakesSucceeded, stats.WakesAbandoned, stats.ImagesViewed,
		stats.MemoriesCreated, stats.EpisodesCreated, stats.AlertsOpened,
	)
}

// DailyBrief 将预占和可视化状态卡片一起提交，并顺手唤醒维护者私聊由 A 小姐亲口补充汇报。
// 最终状态由发送器的 SettleSend 结算。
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
	var pokeWake bool
	err := s.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.Clock.Now()
		if target := briefTargetTime(day, s.cfg().Reflect.DailyBriefTime, now.Location()); !target.IsZero() && now.Before(target) {
			return &scheduler.DeferError{Until: target}
		}
		if end := wake.QuietUntil(s.cfg().Schedule, now); !end.IsZero() {
			return &scheduler.DeferError{Until: end}
		}
		stats, ok, err := store.Get[store.DailyStat](ctx, tx, "day=?", day)
		if err != nil || !ok {
			return err
		}
		chat := s.cfg().IdentityInfo().MaintainerChat()
		id := core.NewID("out_brief")
		added, err := store.InsertIgnore(ctx, tx, &store.AutonomyEvent{
			EventKey: "brief:" + day, BusinessDay: day, EventKind: "brief", Chat: chat,
			RefID: id, State: "reserved", CreatedAt: now, UpdatedAt: now,
		})
		if err != nil || !added {
			return err
		}
		body := formatBriefCard(day, stats)
		if err := tx.InsertOutbox(ctx, store.Outbox{ID: id, Source: "system", Chat: chat, Kind: "text",
			Text: body, State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(s.cfg().Send.ExpireSystem.Duration)}); err != nil {
			return err
		}
		if s.Wake != nil {
			res, err := s.Wake.EnqueueTx(ctx, tx, wake.Request{
				Kind: wake.KindBrief.Name,
				Chat: chat,
				Trigger: store.Trigger{
					Kind:        wake.KindBrief.Name,
					Reason:      core.ReasonCode(day),
					RequestedAt: store.Ms(now),
				},
			})
			if err != nil {
				return err
			}
			if res.Outcome == wake.Created || res.Outcome == wake.Merged {
				pokeWake = true
			}
		}
		return nil
	})
	if err == nil && pokeWake && s.Wake != nil {
		s.Wake.Poke()
	}
	return err
}
