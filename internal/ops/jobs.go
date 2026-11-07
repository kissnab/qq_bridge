package ops

import (
	"context"
	"strconv"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

// TokenReminder 是 token_reminder 任务（12 §6.1、09 §4.1）：令牌有效期一年，按填入日期在 30、7、1 天前告警。
// 告警键带填入日期，更换令牌（日期改变）后旧的告警不再累加，新的周期重新提醒。
func TokenReminder(a *Alerter, issued string, clock core.Clock) scheduler.Handler {
	if clock == nil {
		clock = core.SystemClock{}
	}
	return scheduler.Handler{Kind: "token_reminder", DailyAt: "10:00", Run: func(ctx context.Context, _ store.Job) error {
		if issued == "" {
			a.Open(ctx, "token_issued_unknown", "token_issued_unknown", "normal", nil)
			return nil
		}
		a.Resolve(ctx, "token_issued_unknown")
		day, err := time.ParseInLocation("2006-01-02", issued, time.Local)
		if err != nil {
			a.Open(ctx, "token_issued_unknown", "token_issued_unknown", "normal", map[string]any{"reason": "日期格式不是 YYYY-MM-DD"})
			return nil
		}
		left := int(day.AddDate(1, 0, 0).Sub(clock.Now()).Hours() / 24)
		for _, n := range []int{1, 7, 30} {
			if left <= n {
				level := "normal"
				if n == 1 {
					level = "urgent"
				}
				a.Open(ctx, "token_expiring", "token_expiring:"+issued+":"+strconv.Itoa(n), level, map[string]any{"days_left": left})
				return nil
			}
		}
		return nil
	}}
}
