package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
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

// BrainStates 读写共享阻断（brain_state）与各驱动私有状态（brain_provider_states）。
type BrainStates struct {
	db       *store.DB
	clock    core.Clock
	rt       *RuntimeStore
	ledger   *usage.Ledger
	onChange func(from, to, reason string) // 12：状态变化时告警
}

// OnChange 设置状态变化的回调（在写入之后调用）。
func (b *BrainStates) OnChange(f func(from, to, reason string)) { b.onChange = f }

func (b *BrainStates) changed(from, to, reason string) {
	if b.onChange != nil && from != to {
		go b.onChange(from, to, reason)
	}
}

func (b *BrainStates) activeProvider() string {
	if b.rt != nil {
		return b.rt.Snapshot().Provider
	}
	return "claude"
}

func isSharedFault(state, reason string) bool {
	if state == BrainGatewayDown {
		return true
	}
	return state == BrainConfigError && (reason == "CTX_NO_IDENTITY" || reason == "CTX_OVER_BUDGET")
}

// ResetConfigErrorOnStart：config_error 的恢复条件是“维护者修复后重启”（05 §6.3），启动时清除共享与各驱动的 config_error，之后重新检查。
func (b *BrainStates) ResetConfigErrorOnStart(ctx context.Context) error {
	return b.db.Write(ctx, func(tx *store.Tx) error {
		cur, err := b.getShared(ctx, tx)
		if err != nil {
			return err
		}
		if cur.State == BrainConfigError {
			ok, err := b.RecoverShared(ctx, tx, BrainConfigError, cur.Ver)
			if err != nil {
				return err
			}
			if ok {
				b.changed(BrainConfigError, BrainHealthy, "restart")
			}
		}
		ps, err := store.List[store.BrainProviderState](ctx, tx, "", 0, "state = ?", BrainConfigError)
		if err != nil {
			return err
		}
		for _, p := range ps {
			ok, err := b.RecoverProvider(ctx, tx, p.Provider, BrainConfigError, p.Ver)
			if err != nil {
				return err
			}
			if ok && p.Provider == b.activeProvider() {
				b.changed(BrainConfigError, BrainHealthy, "restart")
			}
		}
		return nil
	})
}

func (b *BrainStates) getShared(ctx context.Context, q store.Querier) (store.BrainState, error) {
	s, ok, err := store.Get[store.BrainState](ctx, q, "id = 1")
	if err != nil {
		return s, err
	}
	if !ok {
		return store.BrainState{ID: 1, State: BrainHealthy}, nil
	}
	return s, nil
}

func (b *BrainStates) getProvider(ctx context.Context, q store.Querier, provider string) (store.BrainProviderState, error) {
	if provider == "" {
		provider = "claude"
	}
	s, ok, err := store.Get[store.BrainProviderState](ctx, q, "provider = ?", provider)
	if err != nil {
		return s, err
	}
	if !ok {
		return store.BrainProviderState{Provider: provider, State: BrainHealthy}, nil
	}
	return s, nil
}

// effectiveIn 合成指定驱动的有效状态：共享阻断优先于驱动私有健康状态，租约字段来自该驱动行。
func (b *BrainStates) effectiveIn(ctx context.Context, q store.Querier, provider string) (store.BrainState, error) {
	sh, err := b.getShared(ctx, q)
	if err != nil {
		return store.BrainState{}, err
	}
	ps, err := b.getProvider(ctx, q, provider)
	if err != nil {
		return store.BrainState{}, err
	}
	out := store.BrainState{
		ID:       1,
		State:    ps.State,
		Ver:      ps.Ver,
		Since:    ps.Since,
		Reason:   ps.Reason,
		RetryAt:  ps.RetryAt,
		ProbeAtt: ps.ProbeAtt,
		CheckAtt: ps.CheckAtt,
		Backoff:  ps.Backoff,
	}
	if sh.State != BrainHealthy && severity[sh.State] >= severity[ps.State] {
		out.State = sh.State
		out.Ver = sh.Ver
		out.Since = sh.Since
		out.Reason = sh.Reason
	}
	return out, nil
}

func (b *BrainStates) get(ctx context.Context, q store.Querier) (store.BrainState, error) {
	return b.effectiveIn(ctx, q, b.activeProvider())
}

// Get 读取当前活动驱动的合成大脑状态。
func (b *BrainStates) Get(ctx context.Context) (store.BrainState, error) {
	return b.get(ctx, b.db)
}

// GetProvider 读取指定驱动的私有状态。
func (b *BrainStates) GetProvider(ctx context.Context, provider string) (store.BrainProviderState, error) {
	return b.getProvider(ctx, b.db, provider)
}

// Report 报告故障（兼容旧单驱动调用：按故障性质自动分流到共享表或当前活动驱动私有表）。
func (b *BrainStates) Report(ctx context.Context, tx *store.Tx, state, reason string, retryAt time.Time) error {
	if isSharedFault(state, reason) {
		return b.ReportShared(ctx, tx, state, reason)
	}
	return b.ReportProvider(ctx, tx, b.activeProvider(), state, reason, retryAt)
}

// ReportShared 写入全局共享阻断（如 gateway_down、公共 CTX_NO_IDENTITY / CTX_OVER_BUDGET）。
func (b *BrainStates) ReportShared(ctx context.Context, tx *store.Tx, state, reason string) error {
	cur, err := b.getShared(ctx, tx)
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
	set := map[string]any{"state": state, "ver": cur.Ver + 1, "reason": reason, "retry_at": int64(0)}
	if cur.State != state {
		set["since"] = store.Ms(now)
	}
	if _, err := store.Update[store.BrainState](ctx, tx, set, "id = 1"); err != nil {
		return err
	}
	if cur.State != state {
		b.changed(cur.State, state, reason)
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: state, Reason: "BRAIN_STATE",
			Detail: map[string]any{"scope": "shared", "from": cur.State, "reason": reason}})
	}
	return nil
}

// ReportProvider 报告指定驱动的私有故障（按 (provider, severity) 写入 brain_provider_states）。
func (b *BrainStates) ReportProvider(ctx context.Context, tx *store.Tx, provider, state, reason string, retryAt time.Time) error {
	if provider == "" {
		provider = "claude"
	}
	cur, err := b.getProvider(ctx, tx, provider)
	if err != nil {
		return err
	}
	if severity[state] < severity[cur.State] {
		return nil
	}
	now := b.clock.Now()
	if _, found, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", provider); err != nil {
		return err
	} else if !found {
		if err := store.Insert(ctx, tx, &store.BrainProviderState{Provider: provider, State: BrainHealthy, Since: now}); err != nil {
			return err
		}
	}
	set := map[string]any{"state": state, "ver": cur.Ver + 1, "reason": reason, "retry_at": store.Ms(retryAt)}
	if cur.State != state {
		set["since"] = store.Ms(now)
	}
	if _, err := store.Update[store.BrainProviderState](ctx, tx, set, "provider = ?", provider); err != nil {
		return err
	}
	if cur.State != state {
		if provider == b.activeProvider() {
			b.changed(cur.State, state, reason)
		}
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain:" + provider, Outcome: state, Reason: "BRAIN_STATE",
			Detail: map[string]any{"provider": provider, "from": cur.State, "reason": reason}})
	}
	return nil
}

// Recover 恢复故障（兼容旧单驱动调用）。
func (b *BrainStates) Recover(ctx context.Context, tx *store.Tx, from string, ver int64) (bool, error) {
	if from == BrainGatewayDown {
		return b.RecoverShared(ctx, tx, from, ver)
	}
	sh, err := b.getShared(ctx, tx)
	if err == nil && sh.State == from && sh.Ver == ver {
		return b.RecoverShared(ctx, tx, from, ver)
	}
	return b.RecoverProvider(ctx, tx, b.activeProvider(), from, ver)
}

// RecoverShared 恢复共享故障（比较后更新，状态和版本仍是检查时读到的值才改为 healthy）。
func (b *BrainStates) RecoverShared(ctx context.Context, tx *store.Tx, from string, ver int64) (bool, error) {
	n, err := store.Update[store.BrainState](ctx, tx, map[string]any{
		"state": BrainHealthy, "ver": ver + 1, "since": store.Ms(b.clock.Now()), "reason": "", "retry_at": int64(0), "probe_backoff_ms": int64(0),
	}, "id = 1 AND state = ? AND ver = ?", from, ver)
	if err != nil || n == 0 {
		return false, err
	}
	b.changed(from, BrainHealthy, "recovered")
	return true, tx.InsertDecision(ctx, store.Decision{At: b.clock.Now(), Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: BrainHealthy, Reason: "BRAIN_STATE",
		Detail: map[string]any{"scope": "shared", "from": from}})
}

// RecoverProvider 恢复指定驱动的私有故障；若此时存在有效 rejected 窗口，直接转为 limited + retry_at。
func (b *BrainStates) RecoverProvider(ctx context.Context, tx *store.Tx, provider, from string, ver int64) (bool, error) {
	if provider == "" {
		provider = "claude"
	}
	toState, toReason, toRetry := BrainHealthy, "", int64(0)
	if b.ledger != nil && (b.rt == nil || b.rt.Capabilities(provider).SupportsRateLimitWindow) {
		if pro, err := b.ledger.ProIn(ctx, tx, provider); err == nil && pro.Rejected {
			toState, toReason, toRetry = BrainLimited, "rate_limited", store.Ms(pro.RetryAt)
		}
	}
	n, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{
		"state": toState, "ver": ver + 1, "since": store.Ms(b.clock.Now()), "reason": toReason, "retry_at": toRetry, "probe_backoff_ms": int64(0),
	}, "provider = ? AND state = ? AND ver = ?", provider, from, ver)
	if err != nil || n == 0 {
		return false, err
	}
	if provider == b.activeProvider() {
		b.changed(from, toState, "recovered")
	}
	return true, tx.InsertDecision(ctx, store.Decision{At: b.clock.Now(), Module: "05", SubjectType: "brain", SubjectID: "brain:" + provider, Outcome: toState, Reason: "BRAIN_STATE",
		Detail: map[string]any{"provider": provider, "from": from}})
}

// ReportFault 写入不经过运行发现的共享故障（例如 04 的 CTX_OVER_BUDGET、身份文件缺失）。
func (b *BrainStates) ReportFault(ctx context.Context, state, reason string) error {
	return b.db.Write(ctx, func(tx *store.Tx) error { return b.Report(ctx, tx, state, reason, time.Time{}) })
}

// RecoveryChecks 是不消耗额度的恢复检查（05 §6.3）。为空的检查按通过处理。
type RecoveryChecks struct {
	Proxy          func(context.Context) error               // 兼容单驱动：proxy_down 检查
	ProxyFor       func(ctx context.Context, p string) error // 多驱动：按当前活动驱动检查代理/连通性
	ActiveProvider func() string
	Gateway        func(context.Context) error // gateway_down：本机网关能初始化并列出工具
}

// RunRecovery 每分钟检查一次共享 gateway_down 和当前活动驱动的 proxy_down 恢复条件。
func (b *BrainStates) RunRecovery(ctx context.Context, checks RecoveryChecks) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sh, err := b.getShared(ctx, b.db)
		if err == nil && sh.State == BrainGatewayDown {
			b.checkSharedOnce(ctx, sh, checks)
		}
		prov := b.activeProvider()
		if checks.ActiveProvider != nil {
			prov = checks.ActiveProvider()
		}
		if ps, err := b.getProvider(ctx, b.db, prov); err == nil && ps.State == BrainProxyDown {
			b.checkProviderOnce(ctx, ps, checks)
		}
	}
}

func (b *BrainStates) checkOnce(ctx context.Context, cur store.BrainState, checks RecoveryChecks) {
	switch cur.State {
	case BrainGatewayDown:
		b.checkSharedOnce(ctx, cur, checks)
	case BrainProxyDown:
		prov := b.activeProvider()
		if checks.ActiveProvider != nil {
			prov = checks.ActiveProvider()
		}
		b.checkProviderOnce(ctx, store.BrainProviderState{Provider: prov, State: cur.State, Ver: cur.Ver}, checks)
	}
}

func (b *BrainStates) checkSharedOnce(ctx context.Context, cur store.BrainState, checks RecoveryChecks) {
	if cur.State != BrainGatewayDown {
		return
	}
	if checks.Gateway != nil && checks.Gateway(ctx) != nil {
		return
	}
	_ = b.db.Write(ctx, func(tx *store.Tx) error { _, err := b.RecoverShared(ctx, tx, cur.State, cur.Ver); return err })
}

func (b *BrainStates) checkProviderOnce(ctx context.Context, cur store.BrainProviderState, checks RecoveryChecks) {
	if cur.State != BrainProxyDown {
		return
	}
	var err error
	switch {
	case checks.ProxyFor != nil:
		err = checks.ProxyFor(ctx, cur.Provider)
	case checks.Proxy != nil:
		err = checks.Proxy(ctx)
	}
	if err != nil {
		return
	}
	_ = b.db.Write(ctx, func(tx *store.Tx) error { _, err := b.RecoverProvider(ctx, tx, cur.Provider, cur.State, cur.Ver); return err })
}

// 恢复探测的退避（00 §6.2）[初始值]：被拒绝但没有 resetsAt 时从 30 分钟开始加倍，最长 4 小时；探测没有结论时 5 分钟后再探。
const (
	probeBackoffMin  = 30 * time.Minute
	probeBackoffMax  = 4 * time.Hour
	probeInconclusiv = 5 * time.Minute
)

// ReportLimited 报告当前活动驱动的限流拒绝（兼容方法）。
func (b *BrainStates) ReportLimited(ctx context.Context, tx *store.Tx, reason string, resetsAt time.Time) error {
	return b.ReportLimitedProvider(ctx, tx, b.activeProvider(), reason, resetsAt)
}

// ReportLimitedProvider 报告指定驱动服务端的拒绝（05 §6.3）。retry_at 用拒绝窗口的 resetsAt；没有时按退避，每次加倍。
func (b *BrainStates) ReportLimitedProvider(ctx context.Context, tx *store.Tx, provider, reason string, resetsAt time.Time) error {
	if provider == "" {
		provider = "claude"
	}
	cur, err := b.getProvider(ctx, tx, provider)
	if err != nil {
		return err
	}
	now := b.clock.Now()
	retry, backoff := resetsAt, time.Duration(cur.Backoff)*time.Millisecond
	if !retry.After(now) {
		if backoff == 0 {
			backoff = probeBackoffMin
		} else if backoff = 2 * backoff; backoff > probeBackoffMax {
			backoff = probeBackoffMax
		}
		retry = now.Add(backoff)
	}
	if err := b.ReportProvider(ctx, tx, provider, BrainLimited, reason, retry); err != nil {
		return err
	}
	_, err = store.Update[store.BrainProviderState](ctx, tx, map[string]any{"probe_backoff_ms": backoff.Milliseconds()}, "provider = ? AND state = ?", provider, BrainLimited)
	return err
}

// probeEnd 是探测尝试结束后对大脑状态的处理（03 §4.3 第 3 步的表）。
type probeEnd int

const (
	probeNone         probeEnd = iota // 只释放租约：CLI 启动之前就结束、被拒绝（已由 ReportLimited 改期）、转为其他故障
	probeRecovered                    // 服务端给出了非拒绝的回应
	probeInconclusive                 // 没有得到结论
)

func probeResult(out outcome, class string) probeEnd {
	if out == outSucceeded {
		return probeRecovered
	}
	switch brain.ErrorClass(class) {
	case brain.ErrInvalidOutput, brain.ErrOutputCap, brain.ErrMaxTurns:
		return probeRecovered
	case brain.ErrServer, brain.ErrTimeout, brain.ErrCrash, brain.ErrSessionLost:
		return probeInconclusive
	}
	if class == "shutdown" || class == "gated" {
		return probeInconclusive
	}
	return probeNone
}

// endProbe 在尝试结束时释放该驱动的探测租约，并按结果更新对应驱动状态。
func (b *BrainStates) endProbe(ctx context.Context, provider, att string, r probeEnd) {
	if provider == "" {
		provider = "claude"
	}
	ctx = context.WithoutCancel(ctx)
	_ = b.db.Write(ctx, func(tx *store.Tx) error {
		cur, ok, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ? AND probe_att = ?", provider, att)
		if err != nil || !ok || att == "" {
			return err
		}
		now := b.clock.Now()
		set := map[string]any{"probe_att": ""}
		recovered := false
		if cur.State == BrainLimited {
			switch r {
			case probeRecovered:
				set = map[string]any{"probe_att": "", "state": BrainHealthy, "ver": cur.Ver + 1, "since": store.Ms(now), "reason": "", "retry_at": int64(0), "probe_backoff_ms": int64(0)}
				recovered = true
			case probeInconclusive:
				set["retry_at"] = store.Ms(now.Add(probeInconclusiv))
			}
		}
		if _, err := store.Update[store.BrainProviderState](ctx, tx, set, "provider = ? AND probe_att = ? AND state = ?", provider, att, cur.State); err != nil {
			return err
		}
		if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "03", SubjectType: "attempt", SubjectID: att, Outcome: "released", Reason: "PROBE_RELEASED",
			Detail: map[string]any{"provider": provider, "state": cur.State, "recovered": recovered}}); err != nil {
			return err
		}
		if recovered {
			if provider == b.activeProvider() {
				b.changed(BrainLimited, BrainHealthy, "probe")
			}
			return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain:" + provider, Outcome: BrainHealthy, Reason: "BRAIN_STATE",
				Detail: map[string]any{"provider": provider, "from": BrainLimited, "via": "probe", "att": att}})
		}
		return nil
	})
}
