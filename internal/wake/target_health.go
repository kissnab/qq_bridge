package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// 与启动时清除 config_error 一致，模型故障只保留至重启、解绑或连接换代。
// 由 RuntimeStore.mu 保护，写入时先进入 DB 单写事务。
func (b *BrainStates) targetIn(ctx context.Context, q store.Querier, key modelKey) (store.BrainState, error) {
	bs, err := b.effectiveIn(ctx, q, key.provider)
	if err != nil || b.rt == nil {
		return bs, err
	}
	b.rt.mu.RLock()
	reason := b.rt.modelErrors[key]
	b.rt.mu.RUnlock()
	if reason != "" && (bs.State == BrainHealthy || bs.State == BrainLimited) {
		bs.State, bs.Reason = BrainConfigError, reason
	}
	return bs, nil
}

func (b *BrainStates) setModelError(ctx context.Context, tx *store.Tx, key modelKey, reason string) error {
	if b.rt == nil || key.model == "" {
		return nil
	}
	if err := tx.InsertDecision(ctx, store.Decision{
		At: b.clock.Now(), Module: "05", SubjectType: "brain", SubjectID: "brain:" + key.provider,
		Outcome: BrainConfigError, Reason: "BRAIN_STATE",
		Detail: map[string]any{"provider": key.provider, "model": key.model, "revision": key.rev, "reason": reason},
	}); err != nil {
		return err
	}
	b.rt.mu.Lock()
	b.rt.modelErrors[key] = reason
	b.rt.mu.Unlock()
	return nil
}

// BindHealthyTx 在预留事务里绑定后台任务的连接状态版本，不抢占聊天探测。
func (r *RuntimeStore) BindHealthyTx(ctx context.Context, tx *store.Tx, s *RuntimeSnapshot) bool {
	cur, err := r.SnapshotTx(ctx, tx)
	if err != nil || cur.Gen != s.Gen || cur.Revision(s.Provider) != s.ProviderRev || !r.usable(*s) {
		return false
	}
	bs, err := r.states.targetIn(ctx, tx, s.target())
	if err != nil || bs.State != BrainHealthy {
		return false
	}
	s.stateVer = bs.Ver
	return true
}

func (s RuntimeSnapshot) BindTracker(t *usage.Tracker) {
	if s.Gen > 0 {
		t.BindWindow(s.WindowFence(s.Provider), s.stateVer)
	}
}

func (r *RuntimeStore) ReportResult(ctx context.Context, s RuntimeSnapshot, res brain.Result) {
	if !res.OK {
		r.states.reportBound(ctx, s, res.ErrorClass, res.RetryAt)
	}
}

func (b *BrainStates) reportBound(ctx context.Context, s RuntimeSnapshot, class brain.ErrorClass, retry time.Time) {
	ctx = context.WithoutCancel(ctx)
	_ = b.db.Write(ctx, func(tx *store.Tx) error {
		cur, err := b.rt.SnapshotTx(ctx, tx)
		if err != nil || cur.Revision(s.Provider) != s.ProviderRev {
			return err
		}
		ps, err := b.getProvider(ctx, tx, s.Provider)
		if err != nil || ps.Ver != s.stateVer {
			return err
		}
		if isModelConfigReason(string(class)) && cur.Gen != s.Gen {
			return nil
		}
		return b.reportFailureTx(ctx, tx, s.target(), class, retry)
	})
}

func (b *BrainStates) reportFailureTx(ctx context.Context, tx *store.Tx, key modelKey, class brain.ErrorClass, retry time.Time) error {
	reason := string(class)
	switch class {
	case brain.ErrMCPUnavailable:
		return b.ReportShared(ctx, tx, BrainGatewayDown, reason)
	case brain.ErrRateLimited:
		return b.ReportLimitedProvider(ctx, tx, key.provider, reason, b.resolveLimitedRetryAtTx(ctx, tx, key.provider, retry))
	case brain.ErrProxyUnavailable:
		return b.ReportProvider(ctx, tx, key.provider, BrainProxyDown, reason, time.Time{})
	case brain.ErrAuth:
		return b.ReportProvider(ctx, tx, key.provider, BrainAuthFailed, reason, time.Time{})
	case brain.ErrSpawnFailed:
		return b.ReportProvider(ctx, tx, key.provider, BrainConfigError, reason, time.Time{})
	}
	if isModelConfigReason(reason) {
		return b.setModelError(ctx, tx, key, reason)
	}
	return nil
}
