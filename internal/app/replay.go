package app

import (
	"context"

	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// replayGate 是回放的闸门（11 §5.3、03 §4.2）：大脑不健康时等待；Pro 使用率达到 0.6 或有窗口被拒绝时暂停回放，不和正常聊天抢额度。
func replayGate(ctx context.Context, a *App) string {
	if a.Wake.Paused(ctx) { // 全局暂停也停回放（评审 C-14）
		return "全局暂停中"
	}
	bs, err := a.Wake.BrainStates().Get(ctx)
	if err != nil {
		return "读取大脑状态失败"
	}
	if bs.State != wake.BrainHealthy {
		return "大脑状态 " + bs.State
	}
	p, err := a.Ledger.Pro(ctx)
	if err != nil {
		return "读取 Pro 窗口失败"
	}
	if p.Rejected || usage.Tier(p.Utilization) >= 0.6 {
		return "Pro 使用率达到 0.6"
	}
	return ""
}
