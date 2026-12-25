package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Forever 表示一直暂停或静音，直到手动恢复。
var Forever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// Pause 暂停所有需要模型的唤醒（03 §4.2、12 的 /pause）。消息照常保存。
func (o *Orchestrator) Pause(ctx context.Context, until time.Time, by string) error {
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := o.d.Clock.Now()
		if _, ok, err := store.Get[store.Pause](ctx, tx, "id = 1"); err != nil {
			return err
		} else if !ok {
			return store.Insert(ctx, tx, &store.Pause{ID: 1, Until: until, By: by, At: now})
		}
		_, err := store.Update[store.Pause](ctx, tx, map[string]any{"until_at": store.Ms(until), "by_who": by, "at": store.Ms(now)}, "id = 1")
		return err
	})
}

// Resume 解除全局暂停。
func (o *Orchestrator) Resume(ctx context.Context, by string) error {
	err := o.Pause(ctx, time.Time{}, by)
	o.wakeUp()
	return err
}

// Mute 静音一个会话；until 为零值时解除（03 §4.2）。消息照常保存，处理位置不动。
func (o *Orchestrator) Mute(ctx context.Context, chat core.ChatKey, until time.Time) error {
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		if _, ok, err := store.Get[store.ChatState](ctx, tx, "chat = ?", string(chat)); err != nil {
			return err
		} else if !ok {
			return store.Insert(ctx, tx, &store.ChatState{Chat: chat, MutedUntil: until})
		}
		_, err := store.Update[store.ChatState](ctx, tx, map[string]any{"muted_until": store.Ms(until)}, "chat = ?", string(chat))
		return err
	})
	o.wakeUp()
	return err
}

// ResetSession 关闭会话的 Claude 会话，下次新建（03 §6.2 的 manual）。chat 为空时关闭全部。
func (o *Orchestrator) ResetSession(ctx context.Context, chat core.ChatKey, by string) (int, error) {
	n := 0
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		cond, args := "state = ?", []any{"active"}
		if chat != "" {
			cond, args = "state = ? AND chat = ?", []any{"active", string(chat)}
		}
		ss, err := store.List[store.Session](ctx, tx, "", 0, cond, args...)
		if err != nil {
			return err
		}
		for _, s := range ss {
			if _, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "closed", "closed_at": store.Ms(o.d.Clock.Now()), "close_reason": "manual"},
				"ses_id = ? AND state = ?", s.ID, "active"); err != nil {
				return err
			}
			if err := o.decide(ctx, tx, "session", s.ID, "closed", "SESSION_CLOSED", map[string]any{"reason": "manual", "by": by}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

// SweepSessions 是 session_sweep 任务（03 §6.4）：带私聊信息的会话空闲超过 12 分钟，或距第一次注入超过 1 小时，提前关闭。
// 只改仍然 active、并且没有运行中唤醒的会话；其他轮换条件只在下一次选择会话时检查。
func (o *Orchestrator) SweepSessions(ctx context.Context) error {
	now := o.d.Clock.Now()
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		ss, err := store.List[store.Session](ctx, tx, "", 0, "state = ? AND first_private_injection_at > 0", "active")
		if err != nil {
			return err
		}
		for _, s := range ss {
			idle := now.Sub(s.LastUsedAt)
			if s.LastUsedAt.IsZero() {
				idle = now.Sub(s.OpenedAt)
			}
			if idle <= 12*time.Minute && now.Sub(s.FirstPrivateInjectionAt) <= time.Hour {
				continue
			}
			if n, err := store.Count[store.Wake](ctx, tx, "chat = ? AND state IN ?", string(s.Chat), []string{StateRunning, StatePublishPending}); err != nil || n > 0 {
				if err != nil {
					return err
				}
				continue
			}
			n, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "closed", "closed_at": store.Ms(now), "close_reason": "privacy"}, "ses_id = ? AND state = ?", s.ID, "active")
			if err != nil {
				return err
			}
			if n == 1 {
				if err := o.decide(ctx, tx, "session", s.ID, "closed", "SESSION_CLOSED", map[string]any{"reason": "privacy", "by": "session_sweep"}); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// BrainProviderView 描述某个已配置/已注册大脑驱动的当前状态。
type BrainProviderView struct {
	Provider   string
	Registered bool
	AllowProd  bool
	ReadyErr   string
	State      string
	Reason     string
	RetryAt    time.Time
}

// BrainStatusView 描述当前运行时大脑与共享/各驱动健康状态的完整视图。
type BrainStatusView struct {
	Runtime        RuntimeSnapshot
	DigestProvider string // 实际生效的概要驱动（由 ResolveDigestTarget 统一解析）
	DigestModel    string // 实际生效的概要模型
	Effective      store.BrainState
	Shared         store.BrainState
	Providers      []BrainProviderView
}

// BrainStatus 读取当前运行中的大脑驱动、有效概要目标与动态汇总的全部驱动健康状态（API-08）。
func (o *Orchestrator) BrainStatus(ctx context.Context) (BrainStatusView, error) {
	snap, release := o.rt.Acquire()
	defer release()
	cfg := snap.Config()
	dt := ResolveDigestTarget(snap, cfg)

	sh, err := o.brain.getShared(ctx, o.d.DB)
	if err != nil {
		return BrainStatusView{}, err
	}
	eff, err := o.brain.effectiveIn(ctx, o.d.DB, snap.Provider)
	if err != nil {
		return BrainStatusView{}, err
	}

	candidates := append([]string(nil), snap.set.order...)
	if len(candidates) == 0 {
		candidates = []string{"claude", "antigravity"}
	}
	candidates = append(candidates, snap.Provider, dt.Provider)
	for _, name := range cfg.APINames() {
		candidates = append(candidates, "api:"+name)
	}
	providers := uniqueStrings(candidates...)

	views := make([]BrainProviderView, 0, len(providers))
	for _, p := range providers {
		ps, err := o.brain.getProvider(ctx, o.d.DB, p)
		if err != nil {
			return BrainStatusView{}, err
		}
		v := BrainProviderView{
			Provider:  p,
			AllowProd: snap.Allows(p),
			State:     ps.State,
			Reason:    ps.Reason,
			RetryAt:   ps.RetryAt,
		}
		if d := snap.Driver(p); d == nil && o.rt.reg != nil {
			v.State, v.Reason = BrainConfigError, "driver_missing"
			if p == snap.Provider {
				eff.State, eff.Reason = v.State, v.Reason
			}
		} else if d != nil {
			v.Registered = true
			if rerr := d.ReadyCheck(); rerr != nil {
				v.ReadyErr = rerr.Error()
			}
		}
		views = append(views, v)
	}
	return BrainStatusView{
		Runtime:        snap,
		DigestProvider: dt.Provider,
		DigestModel:    dt.Model,
		Effective:      eff,
		Shared:         sh,
		Providers:      views,
	}, nil
}

// SwitchBrain 热切换活动大脑驱动（及可选覆盖模型）。
func (o *Orchestrator) SwitchBrain(ctx context.Context, target string, overrides ModelOverrides, force bool, by string) (RuntimeSnapshot, error) {
	return o.rt.Switch(ctx, target, overrides, force, by)
}

// SetBrainModels 在当前活动驱动上热更新模型配置。
func (o *Orchestrator) SetBrainModels(ctx context.Context, overrides ModelOverrides, by string) (RuntimeSnapshot, error) {
	return o.rt.Switch(ctx, "", overrides, true, by)
}

// ReloadBrain 按 config.toml 重新加载活动大脑配置。
func (o *Orchestrator) ReloadBrain(ctx context.Context, force bool) (RuntimeSnapshot, error) {
	return o.rt.Reload(ctx, force)
}
