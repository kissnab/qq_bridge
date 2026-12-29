package wake

import (
	"context"
	"errors"
	"slices"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// ForRole 只改本次调用的投影，保留整张角色表和已借用的连接集。
func (s RuntimeSnapshot) ForRole(name string) RuntimeSnapshot {
	if role, ok := s.ResolvedRoles[name]; ok {
		s.Provider, s.ModelChat = role.Provider, role.Model
		s.ProviderRev = s.Revision(role.Provider)
	} else if name == "reflection_compact" && s.ModelChatLow != "" {
		s.ModelChat = s.ModelChatLow
	}
	return s
}

func (s RuntimeSnapshot) RoleProviders() []string {
	var names []string
	for _, role := range config.RoleNames() {
		if r := s.ResolvedRoles[role]; !r.Disabled() {
			names = append(names, r.Provider)
		}
	}
	return uniqueStrings(names...)
}

type modelKey struct {
	provider, model string
	rev             int64
}

func (s RuntimeSnapshot) target() modelKey {
	return modelKey{s.Provider, s.ModelChat, s.ProviderRev}
}

func (r *RuntimeStore) usable(s RuntimeSnapshot) bool {
	if r.allowProdCheck && !s.Allows(s.Provider) {
		return false
	}
	d := s.Driver(s.Provider)
	return r.reg == nil && !s.Config().Brain.Roles.IsExplicit() || d != nil && d.ReadyCheck() == nil
}

func (o *Orchestrator) useIndependentCheck(chat core.ChatKey, s RuntimeSnapshot) bool {
	typ, _, err := core.ParseChat(chat)
	cfg := s.Config()
	if err != nil || typ != core.ChatGroup || !cfg.Brain.Roles.IsExplicit() || s.ResolvedRoles["chat_check"].Provider == "" {
		return false
	}
	list := cfg.IsolatedChats()
	return !slices.Contains(list, "none") && (len(list) == 0 || slices.Contains(list, string(chat)))
}

func (o *Orchestrator) wakeRoute(ctx context.Context, tx *store.Tx, w store.Wake, s RuntimeSnapshot) (RuntimeSnapshot, bool, string) {
	if w.Kind != KindCheck.Name || !o.useIndependentCheck(w.Chat, s) {
		target, reason := o.chatRoute(ctx, tx, w, s)
		return target, false, reason
	}
	target := s.ForRole("chat_check")
	if o.d.Ledger != nil && target.Capabilities(target.Provider).SupportsRateLimitWindow {
		pro, err := o.d.Ledger.ProIn(ctx, tx, target.Provider)
		if err != nil {
			return target, true, "WAKE_BRAIN_DOWN"
		}
		if brake(w.Kind, pro) {
			return target, true, "WAKE_PRO_BRAKE"
		}
	}
	return target, true, ""
}

// 只在 DB 单写队列中读写档位。基准窗口决定是否降档，目标窗口只做制动。
func (o *Orchestrator) chatRoute(ctx context.Context, tx *store.Tx, w store.Wake, s RuntimeSnapshot) (RuntimeSnapshot, string) {
	base := s.ForRole("chat")
	if o.d.Ledger == nil || !base.Capabilities(base.Provider).SupportsRateLimitWindow {
		return base, ""
	}
	pro, err := o.d.Ledger.ProIn(ctx, tx, base.Provider)
	if err != nil {
		return base, "WAKE_BRAIN_DOWN"
	}
	// 硬限时只允许原连接按原有到期探测规则复核，绝不改投其他连接。
	if brake(w.Kind, pro) {
		return base, "WAKE_PRO_BRAKE"
	}
	low := s.ForRole("chat_low")
	prev, ok := o.lowChats[w.Chat]
	wasLow := ok && prev == base.target()
	useLow := low.target() != base.target() && (pro.Utilization >= .60 || wasLow && pro.Utilization >= .55)
	if useLow {
		return low, ""
	}
	return base, ""
}

// 只有实际通过准入的尝试才改变滞回状态。
func (o *Orchestrator) noteTier(ctx context.Context, tx *store.Tx, w store.Wake, chosen RuntimeSnapshot) {
	base := chosen.ForRole("chat").target()
	prev, ok := o.lowChats[w.Chat]
	useLow := chosen.target() != base
	if useLow == (ok && prev == base) {
		return
	}
	if useLow {
		o.lowChats[w.Chat] = base
	} else {
		delete(o.lowChats, w.Chat)
	}
	o.tierChanges++
	_ = o.decide(ctx, tx, "wake", w.ID, "routed", "CHAT_TIER_CHANGED", map[string]any{
		"low": useLow, "provider": chosen.Provider, "model": chosen.ModelChat,
		"revision": chosen.ProviderRev, "changes": o.tierChanges,
	})
}

// recheck 不取新租约、不改档。概要期间路由改变时交给下一次准入。
func (o *Orchestrator) recheck(ctx context.Context, w store.Wake, att string, bound RuntimeSnapshot) error {
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		s, err := o.rt.SnapshotTx(ctx, tx)
		if err != nil {
			return err
		}
		cur, _, reason := o.wakeRoute(ctx, tx, w, s)
		if reason != "" {
			return errors.New(reason)
		}
		if !o.rt.usable(cur) || cur.target() != bound.target() {
			return errors.New("WAKE_BRAIN_DOWN")
		}
		p, _, err := store.Get[store.Pause](ctx, tx, "id=1")
		if err != nil || p.Until.After(o.d.Clock.Now()) {
			return errors.New("WAKE_PAUSED")
		}
		bs, err := o.brain.targetIn(ctx, tx, cur.target())
		if err != nil || bs.Ver != bound.stateVer || bs.State != BrainHealthy && !(bs.State == BrainLimited && att != "" && bs.ProbeAtt == att) {
			return errors.New("WAKE_BRAIN_DOWN")
		}
		if o.d.Ledger != nil && cur.Capabilities(cur.Provider).SupportsRateLimitWindow {
			pro, err := o.d.Ledger.ProIn(ctx, tx, cur.Provider)
			if err != nil {
				return err
			}
			if brake(w.Kind, pro) {
				return errors.New("WAKE_PRO_BRAKE")
			}
		}
		return nil
	})
}
