package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// 大脑状态（05 §6.3）。
const (
	BrainHealthy     = "healthy"
	BrainLimited     = "limited"
	BrainProxyDown   = "proxy_down"
	BrainGatewayDown = "gateway_down"
	BrainAuthFailed  = "auth_failed"
	BrainConfigError = "config_error"
)

// severity：新的故障只能把状态改为更严重或同级的状态（05 §6.3）。
var severity = map[string]int{BrainHealthy: 0, BrainLimited: 1, BrainProxyDown: 2, BrainGatewayDown: 3, BrainAuthFailed: 4, BrainConfigError: 5}

// BrainStates 读写大脑状态。
type BrainStates struct {
	db    *store.DB
	clock core.Clock
}

func (b *BrainStates) get(ctx context.Context, q store.Querier) (store.BrainState, error) {
	s, ok, err := store.Get[store.BrainState](ctx, q, "id = 1")
	if err != nil {
		return s, err
	}
	if !ok {
		return store.BrainState{ID: 1, State: BrainHealthy}, nil
	}
	return s, nil
}

// Get 读取当前的大脑状态。
func (b *BrainStates) Get(ctx context.Context) (store.BrainState, error) { return b.get(ctx, b.db) }

// Report 报告一个故障：只能改为更严重或同级的状态（05 §6.3）。retryAt 只用于 limited。
func (b *BrainStates) Report(ctx context.Context, tx *store.Tx, state, reason string, retryAt time.Time) error {
	cur, err := b.get(ctx, tx)
	if err != nil {
		return err
	}
	if severity[state] < severity[cur.State] {
		return nil
	}
	now := b.clock.Now()
	if _, found, err := store.Get[store.BrainState](ctx, tx, "id = 1"); err != nil {
		return err
	} else if !found {
		if err := store.Insert(ctx, tx, &store.BrainState{ID: 1, State: BrainHealthy, Since: now}); err != nil {
			return err
		}
	}
	set := map[string]any{"state": state, "ver": cur.Ver + 1, "reason": reason, "retry_at": store.Ms(retryAt)}
	if cur.State != state {
		set["since"] = store.Ms(now)
	}
	if _, err := store.Update[store.BrainState](ctx, tx, set, "id = 1"); err != nil {
		return err
	}
	if cur.State != state {
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: state, Reason: "BRAIN_STATE",
			Detail: map[string]any{"from": cur.State, "reason": reason}})
	}
	return nil
}

// Recover 由当前状态自己的恢复条件触发：比较后更新，状态和版本仍是检查时读到的值才改为 healthy（05 §6.3）。
func (b *BrainStates) Recover(ctx context.Context, tx *store.Tx, from string, ver int64) (bool, error) {
	n, err := store.Update[store.BrainState](ctx, tx, map[string]any{"state": BrainHealthy, "ver": ver + 1, "since": store.Ms(b.clock.Now()), "reason": "", "retry_at": int64(0)},
		"id = 1 AND state = ? AND ver = ?", from, ver)
	if err != nil || n == 0 {
		return false, err
	}
	return true, tx.InsertDecision(ctx, store.Decision{At: b.clock.Now(), Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: BrainHealthy, Reason: "BRAIN_STATE",
		Detail: map[string]any{"from": from}})
}

// ReportFault 实现 05 的 ReportFault：不经过运行发现的故障（例如 04 的 CTX_OVER_BUDGET、身份文件缺失）。
func (b *BrainStates) ReportFault(ctx context.Context, state, reason string) error {
	return b.db.Write(ctx, func(tx *store.Tx) error { return b.Report(ctx, tx, state, reason, time.Time{}) })
}
