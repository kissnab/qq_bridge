package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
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
	db       *store.DB
	clock    core.Clock
	onChange func(from, to, reason string) // 12：状态变化时告警
}

// OnChange 设置状态变化的回调（在写入之后调用）。
func (b *BrainStates) OnChange(f func(from, to, reason string)) { b.onChange = f }

func (b *BrainStates) changed(from, to, reason string) {
	if b.onChange != nil && from != to {
		go b.onChange(from, to, reason)
	}
}

// ResetConfigErrorOnStart：config_error 的恢复条件是“维护者修复后重启”（05 §6.3），所以启动时清除，之后重新检查。
func (b *BrainStates) ResetConfigErrorOnStart(ctx context.Context) error {
	return b.db.Write(ctx, func(tx *store.Tx) error {
		cur, err := b.get(ctx, tx)
		if err != nil || cur.State != BrainConfigError {
			return err
		}
		ok, err := b.Recover(ctx, tx, BrainConfigError, cur.Ver)
		if ok {
			b.changed(BrainConfigError, BrainHealthy, "restart")
		}
		return err
	})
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
		b.changed(cur.State, state, reason)
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: state, Reason: "BRAIN_STATE",
			Detail: map[string]any{"from": cur.State, "reason": reason}})
	}
	return nil
}

// Recover 由当前状态自己的恢复条件触发：比较后更新，状态和版本仍是检查时读到的值才改为 healthy（05 §6.3）。
func (b *BrainStates) Recover(ctx context.Context, tx *store.Tx, from string, ver int64) (bool, error) {
	n, err := store.Update[store.BrainState](ctx, tx, map[string]any{"state": BrainHealthy, "ver": ver + 1, "since": store.Ms(b.clock.Now()), "reason": "", "retry_at": int64(0),
		"probe_backoff_ms": int64(0)},
		"id = 1 AND state = ? AND ver = ?", from, ver)
	if err != nil || n == 0 {
		return false, err
	}
	b.changed(from, BrainHealthy, "recovered")
	return true, tx.InsertDecision(ctx, store.Decision{At: b.clock.Now(), Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: BrainHealthy, Reason: "BRAIN_STATE",
		Detail: map[string]any{"from": from}})
}

// ReportFault 实现 05 的 ReportFault：不经过运行发现的故障（例如 04 的 CTX_OVER_BUDGET、身份文件缺失）。
func (b *BrainStates) ReportFault(ctx context.Context, state, reason string) error {
	return b.db.Write(ctx, func(tx *store.Tx) error { return b.Report(ctx, tx, state, reason, time.Time{}) })
}

// RecoveryChecks 是不消耗额度的恢复检查（05 §6.3）。为空的检查按通过处理。
type RecoveryChecks struct {
	Proxy   func(context.Context) error // proxy_down：经代理能连到服务端
	Gateway func(context.Context) error // gateway_down：本机网关能初始化并列出工具
}

// RunRecovery 每分钟检查一次 proxy_down 和 gateway_down 的恢复条件，通过就按读到的版本比较后改回 healthy；
// 检查期间别的槽位报告了更严重的故障时，版本已变，不会覆盖（评审 C-13）。
// limited 不在这里恢复：到达 retry_at 后由 03 的闸门放行一次探测，探测拿到服务端的有效回应才恢复（03 §4.3）。
func (b *BrainStates) RunRecovery(ctx context.Context, checks RecoveryChecks) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cur, err := b.Get(ctx)
		if err != nil {
			continue
		}
		b.checkOnce(ctx, cur, checks)
	}
}

// checkOnce 执行一次当前状态的恢复检查。
func (b *BrainStates) checkOnce(ctx context.Context, cur store.BrainState, checks RecoveryChecks) {
	var check func(context.Context) error
	switch cur.State {
	case BrainProxyDown:
		check = checks.Proxy
	case BrainGatewayDown:
		check = checks.Gateway
	default:
		return
	}
	if check != nil && check(ctx) != nil {
		return
	}
	_ = b.db.Write(ctx, func(tx *store.Tx) error { _, err := b.Recover(ctx, tx, cur.State, cur.Ver); return err })
}

// 恢复探测的退避（00 §6.2）[初始值]：被拒绝但没有 resetsAt 时从 30 分钟开始加倍，最长 4 小时；探测没有结论时 5 分钟后再探。
const (
	probeBackoffMin  = 30 * time.Minute
	probeBackoffMax  = 4 * time.Hour
	probeInconclusiv = 5 * time.Minute
)

// ReportLimited 报告服务端的拒绝（05 §6.3）。retry_at 用拒绝窗口的 resetsAt；没有时按退避，每次加倍（03 §4.3 第 3 步）。
func (b *BrainStates) ReportLimited(ctx context.Context, tx *store.Tx, reason string, resetsAt time.Time) error {
	cur, err := b.get(ctx, tx)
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
	if err := b.Report(ctx, tx, BrainLimited, reason, retry); err != nil {
		return err
	}
	_, err = store.Update[store.BrainState](ctx, tx, map[string]any{"probe_backoff_ms": backoff.Milliseconds()}, "id = 1 AND state = ?", BrainLimited)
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

// endProbe 在尝试结束时释放这次尝试持有的租约，并按结果处理大脑状态。不持有租约时什么都不做。
// 恢复用比较后更新：只有状态仍是 limited、租约仍是这次尝试时才改为 healthy；探测期间别的槽位报告了更严重的故障，就只释放租约。
func (b *BrainStates) endProbe(ctx context.Context, att string, r probeEnd) {
	ctx = context.WithoutCancel(ctx)
	_ = b.db.Write(ctx, func(tx *store.Tx) error {
		cur, ok, err := store.Get[store.BrainState](ctx, tx, "id = 1 AND probe_att = ?", att)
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
		if _, err := store.Update[store.BrainState](ctx, tx, set, "id = 1 AND probe_att = ? AND state = ?", att, cur.State); err != nil {
			return err
		}
		if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "03", SubjectType: "attempt", SubjectID: att, Outcome: "released", Reason: "PROBE_RELEASED",
			Detail: map[string]any{"state": cur.State, "recovered": recovered}}); err != nil {
			return err
		}
		if recovered {
			b.changed(BrainLimited, BrainHealthy, "probe")
			return tx.InsertDecision(ctx, store.Decision{At: now, Module: "05", SubjectType: "brain", SubjectID: "brain", Outcome: BrainHealthy, Reason: "BRAIN_STATE",
				Detail: map[string]any{"from": BrainLimited, "via": "probe", "att": att}})
		}
		return nil
	})
}
