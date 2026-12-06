package app

import (
	"context"

	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// replayGate 是回放的闸门（11 §5.3、03 §4.2）：大脑不健康时等待；仅支持限额窗口的驱动在 Pro 0.6 或 rejected 时暂停回放。
func replayGate(ctx context.Context, a *App) string {
	if a.Wake.Paused(ctx) { // 全局暂停也停回放（评审 C-14）
		return "全局暂停中"
	}
	prov := "claude"
	supportsWindow := true
	if rt := a.Wake.Runtime(); rt != nil {
		prov = rt.Snapshot().Provider
		supportsWindow = rt.Capabilities(prov).SupportsRateLimitWindow
	}
	bs, err := a.Wake.BrainStates().Get(ctx)
	if err != nil {
		return "读取大脑状态失败"
	}
	if bs.State != wake.BrainHealthy {
		return "大脑状态 " + bs.State
	}
	if supportsWindow {
		p, err := a.Ledger.Pro(ctx, prov)
		if err != nil {
			return "读取 Pro 窗口失败"
		}
		if p.Rejected || usage.Tier(p.Utilization) >= 0.6 {
			return "Pro 使用率达到 0.6"
		}
	}
	return ""
}

// replayCandidateGate 是候选驱动级闸门：即便活动驱动健康，跨驱动候选若自身处于非健康/限流窗口也要停下。
func replayCandidateGate(ctx context.Context, a *App, provider string) string {
	if a.Wake.Paused(ctx) {
		return "全局暂停中"
	}
	ps, err := a.Wake.BrainStates().GetProvider(ctx, provider)
	if err != nil {
		return "读取候选驱动状态失败"
	}
	if ps.State != wake.BrainHealthy {
		return "驱动 " + provider + " 状态 " + ps.State
	}
	supportsWindow := true
	if rt := a.Wake.Runtime(); rt != nil {
		supportsWindow = rt.Capabilities(provider).SupportsRateLimitWindow
	}
	if supportsWindow {
		p, err := a.Ledger.Pro(ctx, provider)
		if err != nil {
			return "读取候选 Pro 窗口失败"
		}
		if p.Rejected || usage.Tier(p.Utilization) >= 0.6 {
			return "候选 " + provider + " Pro 使用率达到 0.6"
		}
	}
	return ""
}
