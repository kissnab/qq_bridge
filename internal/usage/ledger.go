// Package usage 是用量账本（00 §6.2–§6.6）：加权 token、按请求计入、预留与追加、超额终止、结算、Pro 使用率窗口。
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Scope 是额度范围（00 §6.5）。
type Scope string

const (
	ScopePlan             Scope = "plan"
	ScopeCheck            Scope = "check"
	ScopeCheckFloor       Scope = "check_floor"
	ScopeFreeTime         Scope = "free_time"
	ScopeManualReflection Scope = "reflection_manual" // 与正式复盘共用上限，不抵扣保护额
	ScopePrivate          Scope = "private"
	ScopeMention          Scope = "mention"
	ScopeFollowUp         Scope = "follow_up"
	ScopeReplay           Scope = "replay"
	ScopeMaintenance      Scope = "maintenance"
	ScopeReflection       Scope = "reflection"
	ScopeDigest           Scope = "digest" // 积压概要（04 §4.7）
	ScopeMediaAnalysis    Scope = "media_analysis"
	ScopeTotal            Scope = "total" // 总上限：所有范围合计
)

// Config 是账本的参数 [初始值]。
type Config struct {
	PriorityGuardEnabled bool
	WIn, WCW, WCR, WOut float64 // 加权 token 的经验权重（00 §6.2）
	OutCap              int64   // CLAUDE_CODE_MAX_OUTPUT_TOKENS（00 §6.4）
	Protocol            int64   // 协议余量 P
	NewSessionExtraIn   int64   // 新会话的超限余量：后台 Haiku 请求等看不到的消耗
	NewSessionExtraOut  int64
	OverrunFraction     float64         // 每段运行再加一个请求上界的这一比例
	Limits              map[Scope]int64 // 每个范围每天的上限；ScopeTotal 是总上限
	RejectedBackoff     time.Duration   // 被拒绝但没有 resetsAt 时的等待（00 §6.2）
	StaleAfter          time.Duration   // 没有 resetsAt 的使用率，观测多久后作废
}

// DefaultConfig 是初始值。权重只用于控制本程序自己的消耗，不代表 Pro 的剩余额度（T-17）。
func DefaultConfig() Config {
	return Config{WIn: 1, WCW: 1.25, WCR: 0.1, WOut: 5, OutCap: 4000, Protocol: 500, NewSessionExtraIn: 2000, NewSessionExtraOut: 1000,
		OverrunFraction: 0.2, RejectedBackoff: 30 * time.Minute, StaleAfter: 6 * time.Hour,
		Limits: map[Scope]int64{ScopeTotal: 10_000_000, ScopePrivate: 3_000_000, ScopeMention: 5_000_000, ScopeFollowUp: 1_000_000,
			ScopePlan: 250_000, ScopeCheck: 1_000_000, ScopeCheckFloor: 150_000, ScopeFreeTime: 200_000,
			ScopeMediaAnalysis: 500_000, ScopeReplay: 300_000, ScopeMaintenance: 100_000, ScopeDigest: 1_000_000, ScopeReflection: 1_500_000}} // 维护：一次 /check 的预留约 5.4 万（05 §6.4），实际约 1,300
}

// ErrInsufficient 表示额度不足（预留失败）。
type ErrInsufficient struct {
	Scope Scope
	Need  int64
	Avail int64
}

func (e *ErrInsufficient) Error() string {
	return fmt.Sprintf("额度不足：%s 需要 %d，剩余 %d", e.Scope, e.Need, e.Avail)
}

// Ledger 是账本。预留、追加和计入都在单写连接的事务中完成（00 §6.5）。
type Ledger struct {
	priorityGuard atomic.Bool
	db    *store.DB
	cfg   Config
	clock core.Clock
	log   *slog.Logger
}

// New 创建账本。
func New(db *store.DB, cfg Config, clock core.Clock, log *slog.Logger) *Ledger {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	l := &Ledger{db: db, cfg: cfg, clock: clock, log: log.With("module", "usage")}
	l.SetPriorityGuardEnabled(cfg.PriorityGuardEnabled)
	return l
}

func (l *Ledger) SetPriorityGuardEnabled(enabled bool) {
	l.priorityGuard.Store(enabled)
}

func (l *Ledger) windowKey(t time.Time) string { return t.In(time.Local).Format("2006-01-02") }

// Weighted 计算加权 token（00 §6.2）。
func (l *Ledger) Weighted(t brain.Tokens) int64 {
	return int64(math.Ceil(float64(t.Input)*l.cfg.WIn + float64(t.CacheWrite)*l.cfg.WCW + float64(t.CacheRead)*l.cfg.WCR + float64(t.Output)*l.cfg.WOut))
}

// RequestBound 是一次请求的上界：输入部分全部按缓存写入的权重计算，输出按上限（00 §6.4）。
func (l *Ledger) RequestBound(input int64) int64 { return l.boundWith(input, l.cfg.OutCap) }

// boundWith 按给定的输出上限计算一次请求的上界。
func (l *Ledger) boundWith(input, outCap int64) int64 {
	return int64(math.Ceil(float64(input)*l.cfg.WCW + float64(outCap)*l.cfg.WOut))
}

// capOf 是这条预留的输出上限：预留上记了就用它，否则用账本的配置（05 §6.5）。
func (l *Ledger) capOf(r store.Reservation) int64 {
	if r.OutCap > 0 {
		return r.OutCap
	}
	return l.cfg.OutCap
}

func (l *Ledger) overrun(bound int64, newSession bool) int64 {
	m := int64(math.Ceil(float64(bound) * l.cfg.OverrunFraction))
	if newSession {
		m += int64(math.Ceil(float64(l.cfg.NewSessionExtraIn)*l.cfg.WCW + float64(l.cfg.NewSessionExtraOut)*l.cfg.WOut))
	}
	return m
}

// available 计算一个范围的可用额度：上限 − 已用 − 未结算预留（00 §6.5）。
func (l *Ledger) available(ctx context.Context, tx *store.Tx, window string, scope Scope) (int64, error) {
	if scope == ScopeReflection && l.priorityGuard.Load() {
		if limit, ok := l.cfg.Limits[scope]; ok {
			charges, err := tx.WindowCharges(ctx, window)
			return limit - charges[string(scope)] - charges[string(ScopeManualReflection)], err
		}
	}
	limit, ok := l.cfg.Limits[scope]
	if !ok {
		return math.MaxInt64 / 4, nil
	}
	sc := string(scope)
	if scope == ScopeTotal {
		sc = ""
	}
	used, err := tx.WindowUsed(ctx, window, sc)
	if err != nil {
		return 0, err
	}
	rs, err := tx.OpenReservations(ctx, window, sc)
	if err != nil {
		return 0, err
	}
	var pending int64
	for _, r := range rs {
		u, err := tx.AttemptUsed(ctx, r.AttID)
		if err != nil {
			return 0, err
		}
		if d := r.Total - u; d > 0 {
			pending += d
		}
	}
	return limit - used - pending, nil
}

var ErrPriorityReserved = errors.New("BUDGET_PRIORITY_RESERVED")

// guarded 在同一写事务中先判定真实限额，再判定本次申请须为其他任务留下的余额。
func (l *Ledger) guarded(ctx context.Context, tx *store.Tx, window string, scope Scope, need int64, maintainer bool) error {
	charges, err := tx.WindowCharges(ctx, window)
	if err != nil {
		return err
	}
	var used int64
	for _, n := range charges {
		used += n
	}
	account := scope
	if account == ScopeManualReflection {
		account = ScopeReflection
	}
	spent := charges[string(account)]
	if account == ScopeReflection {
		spent += charges[string(ScopeManualReflection)]
	}
	if limit, ok := l.cfg.Limits[account]; ok && limit-spent < need {
		return &ErrInsufficient{Scope: account, Need: need, Avail: limit - spent}
	}
	total, ok := l.cfg.Limits[ScopeTotal]
	if !ok {
		return nil
	}
	left := total - used
	if left < need {
		return &ErrInsufficient{Scope: ScopeTotal, Need: need, Avail: left}
	}
	direct := max(0, total/5-charges[string(ScopePrivate)]-charges[string(ScopeMention)]-charges[string(ScopeFollowUp)])
	reflection := total/100*7 + total%100*7/100
	if limit, ok := l.cfg.Limits[ScopeReflection]; ok {
		reflection = min(reflection, limit)
	}
	reflection = max(0, reflection-charges[string(ScopeReflection)])
	if reflection > 0 && scope != ScopeReflection {
		// daily 的 business_day 是前一业务日，按实际截止时刻归入账本日。
		day, err := time.ParseInLocation(time.DateOnly, window, time.Local)
		if err != nil {
			return err
		}
		n, err := store.Count[store.ReflectionRun](ctx, tx,
			"trigger_kind = 'daily' AND state IN ('succeeded','skipped') AND ((cutoff_at >= ? AND cutoff_at < ?) OR (cutoff_at = 0 AND business_day = ?))",
			store.Ms(day), store.Ms(day.AddDate(0, 0, 1)), window)
		if err != nil {
			return err
		}
		if n > 0 {
			reflection = 0
		}
	}
	reserve := direct + reflection
	switch scope {
	case ScopePrivate, ScopeMention, ScopeFollowUp, ScopeMaintenance, ScopeDigest:
		reserve = reflection
		if maintainer && scope == ScopePrivate && left-need < need {
			reserve = 0
		}
	case ScopeReflection:
		reserve = direct
	}
	if left-need < reserve {
		return ErrPriorityReserved
	}
	return nil
}

func (l *Ledger) ensure(ctx context.Context, tx *store.Tx, window string, scope Scope, need int64) error {
	if l.priorityGuard.Load() {
		return l.guarded(ctx, tx, window, scope, need, false)
	}
	for _, s := range []Scope{scope, ScopeTotal} {
		a, err := l.available(ctx, tx, window, s)
		if err != nil {
			return err
		}
		if a < need {
			return &ErrInsufficient{Scope: s, Need: need, Avail: a}
		}
	}
	return nil
}

// Available 返回一个范围当前的可用额度（状态显示用）。
func (l *Ledger) Available(ctx context.Context, scope Scope) (int64, error) {
	var a int64
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		a, err = l.available(ctx, tx, l.windowKey(l.clock.Now()), scope)
		return err
	})
	return a, err
}

// Begin 在主运行开始前预留：第一次请求的上界 + 收尾余量 + 超限余量（00 §6.4）。
// firstInput 是 04 估算的完整提示词；恢复会话时由调用方加上上一次请求的输入侧和输出。余额不足返回 *ErrInsufficient。
func (l *Ledger) Begin(ctx context.Context, att string, scope Scope, firstInput int64, newSession bool) (*Tracker, error) {
	return l.BeginFor(ctx, "claude", att, scope, firstInput, newSession)
}

// BeginFor 为指定驱动预留主运行额度。
func (l *Ledger) BeginFor(ctx context.Context, provider, att string, scope Scope, firstInput int64, newSession bool) (*Tracker, error) {
	return l.beginFor(ctx, provider, att, scope, firstInput, newSession, false)
}

// BeginMaintainerFor 仅首次维护者私聊预留可使用极端余额豁免。
func (l *Ledger) BeginMaintainerFor(ctx context.Context, provider, att string, firstInput int64, newSession bool) (*Tracker, error) {
	return l.beginFor(ctx, provider, att, ScopePrivate, firstInput, newSession, true)
}

func (l *Ledger) beginFor(ctx context.Context, provider, att string, scope Scope, firstInput int64, newSession, maintainer bool) (*Tracker, error) {
	var t *Tracker
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		t, err = l.beginTx(ctx, tx, provider, att, scope, firstInput, newSession, 0, maintainer)
		return err
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// BeginTx 和 Begin 相同，在调用方的事务中预留：调用方需要把预留和其他准入条件放在同一个事务中（05 §6.4）。
func (l *Ledger) BeginTx(ctx context.Context, tx *store.Tx, att string, scope Scope, firstInput int64, newSession bool) (*Tracker, error) {
	return l.BeginTxFor(ctx, tx, "claude", att, scope, firstInput, newSession)
}

// BeginTxFor 和 BeginTx 相同，显式绑定驱动名。
func (l *Ledger) BeginTxFor(ctx context.Context, tx *store.Tx, provider, att string, scope Scope, firstInput int64, newSession bool) (*Tracker, error) {
	return l.beginTx(ctx, tx, provider, att, scope, firstInput, newSession, 0, false)
}

// BeginCapped 和 Begin 相同，但这次运行有自己的输出上限（例如积压概要）：
// 首次预留、之后的追加和过程中的暂记都按它计算，不影响其他预留（05 §6.5）。
func (l *Ledger) BeginCapped(ctx context.Context, att string, scope Scope, firstInput, outCap int64) (*Tracker, error) {
	return l.BeginCappedFor(ctx, "claude", att, scope, firstInput, outCap)
}

// BeginCappedFor 和 BeginCapped 相同，显式绑定驱动名。
func (l *Ledger) BeginCappedFor(ctx context.Context, provider, att string, scope Scope, firstInput, outCap int64) (*Tracker, error) {
	return l.BeginCappedWith(ctx, provider, att, scope, firstInput, outCap, nil)
}

// BeginCappedWith 在同一事务内预留额度并执行准入后的业务写入。
func (l *Ledger) BeginCappedWith(ctx context.Context, provider, att string, scope Scope, firstInput, outCap int64, admitted func(*store.Tx) error) (*Tracker, error) {
	var t *Tracker
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		t, err = l.beginTx(ctx, tx, provider, att, scope, firstInput, true, outCap, false)
		if err == nil && admitted != nil {
			return admitted(tx)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (l *Ledger) beginTx(ctx context.Context, tx *store.Tx, provider, att string, scope Scope, firstInput int64, newSession bool, outCap int64, maintainer bool) (*Tracker, error) {
	if provider == "" {
		provider = "claude"
	}
	now := l.clock.Now()
	window := l.windowKey(now)
	c := outCap
	if c == 0 {
		c = l.cfg.OutCap
	}
	bound := l.boundWith(firstInput, c)
	total := bound + bound + l.overrun(bound, newSession)
	var err error
	if maintainer && l.priorityGuard.Load() {
		err = l.guarded(ctx, tx, window, scope, total, true)
	} else {
		err = l.ensure(ctx, tx, window, scope, total)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.InsertReservation(ctx, &store.Reservation{ID: core.NewID("rsv"), AttID: att, Scope: string(scope), WindowKey: window,
		Total: total, Closing: bound, LastInput: firstInput, State: "open", CreatedAt: now, OutCap: outCap}); err != nil {
		return nil, err
	}
	return &Tracker{l: l, provider: provider, att: att, scope: scope, window: window}, nil
}

// CountToday 统计当前窗口中这个范围的预留次数（每次尝试一次）。用于按次数限制的范围，例如 /check 每天 10 次；重启后保留。
func (l *Ledger) CountToday(ctx context.Context, q store.Querier, scope Scope) (int64, error) {
	return store.Count[store.Reservation](ctx, q, "scope = ? AND window_key = ?", string(scope), l.windowKey(l.clock.Now()))
}

// Tracker 是一次尝试的计账。实现 brain.UsageSink。
type Tracker struct {
	WindowFence func(context.Context, *store.Tx) bool
	l        *Ledger
	provider string
	att      string
	scope    Scope
	window   string
	mu       sync.Mutex
}

var _ brain.UsageSink = (*Tracker)(nil)

// MarkDelivering 在子进程启动前记录这一段的交付意图。
func (t *Tracker) MarkDelivering(ctx context.Context, run int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.l.db.Write(ctx, func(tx *store.Tx) error {
		return tx.UpsertReservationRun(ctx, store.ReservationRun{
			AttID: t.att, RunNo: run, Delivered: true, UsageKnown: false, UpdatedAt: t.l.clock.Now(),
		})
	})
}

// CancelDelivering 在确认子进程未启动时关闭这一段的交付意图。
func (t *Tracker) CancelDelivering(ctx context.Context, run int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.l.db.Write(ctx, func(tx *store.Tx) error {
		return tx.UpsertReservationRun(ctx, store.ReservationRun{
			AttID: t.att, RunNo: run, Delivered: false, UsageKnown: false, UpdatedAt: t.l.clock.Now(),
		})
	})
}

// Request 计入一次请求：输入侧三项直接计入，输出先按上限计入（00 §6.5）。已用量超过预留总额时返回 ErrOverBudgetSignal。
func (t *Tracker) Request(ctx context.Context, run int, model, msgID string, u brain.Tokens) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	prov := u
	over := false
	err := t.l.db.Write(ctx, func(tx *store.Tx) error {
		r0, _, err := tx.GetReservation(ctx, t.att)
		if err != nil {
			return err
		}
		prov.Output = t.l.capOf(r0)
		ok, err := tx.InsertUsageRequest(ctx, &store.UsageRequest{AttID: t.att, RunNo: run, MsgID: msgID, Model: model, Scope: string(t.scope),
			WindowKey: t.window, Input: u.Input, CacheWrite: u.CacheWrite, CacheRead: u.CacheRead, Output: prov.Output,
			Weighted: t.l.Weighted(prov), Provisional: true, At: t.l.clock.Now()})
		if err != nil || !ok {
			return err
		}
		r, _, err := tx.GetReservation(ctx, t.att)
		if err != nil {
			return err
		}
		if err := tx.UpdateReservation(ctx, t.att, r.Total, r.Closing, u.InputSide()); err != nil {
			return err
		}
		used, err := tx.AttemptUsed(ctx, t.att)
		if err != nil {
			return err
		}
		over = used > r.Total // 停止阈值和账本占用用同一个预留总额（00 §6.4）
		return nil
	})
	if err != nil {
		return err
	}
	if over {
		return brain.ErrOverBudgetSignal
	}
	return nil
}

// appendBound 追加一次请求的上界，并把收尾余量补足到按当前上下文计算的大小（00 §6.4）。
func (t *Tracker) appendBound(ctx context.Context, extraInput int64) error {
	return t.l.db.Write(ctx, func(tx *store.Tx) error {
		r, ok, err := tx.GetReservation(ctx, t.att)
		if err != nil || !ok {
			return errors.New("没有预留")
		}
		next := r.LastInput + t.l.capOf(r) + extraInput + t.l.cfg.Protocol
		bound := t.l.boundWith(next, t.l.capOf(r))
		add := bound
		closing := r.Closing
		if bound > closing {
			add += bound - closing
			closing = bound
		}
		if err := t.l.ensure(ctx, tx, t.window, t.scope, add); err != nil {
			return err
		}
		return tx.UpdateReservation(ctx, t.att, r.Total+add, closing, next)
	})
}

// Retry 为一次 api_retry 追加一次请求的上界（00 §6.4）。
func (t *Tracker) Retry(ctx context.Context, run int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.appendBound(ctx, 0)
}

// ToolResult 在网关返回任何工具结果之前调用：追加下一次请求的上界（00 §6.4）。toolTokens 是返回内容的估算。
func (t *Tracker) ToolResult(ctx context.Context, toolTokens int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.appendBound(ctx, toolTokens)
}

// Correction 在校正运行开始前追加：这一段第一次请求的上界 + 超限余量（00 §6.4）。
func (t *Tracker) Correction(ctx context.Context, promptTokens int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.l.db.Write(ctx, func(tx *store.Tx) error {
		r, ok, err := tx.GetReservation(ctx, t.att)
		if err != nil || !ok {
			return errors.New("没有预留")
		}
		next := r.LastInput + t.l.capOf(r) + promptTokens
		bound := t.l.boundWith(next, t.l.capOf(r))
		add := bound + t.l.overrun(bound, false)
		if err := t.l.ensure(ctx, tx, t.window, t.scope, add); err != nil {
			return err
		}
		return tx.UpdateReservation(ctx, t.att, r.Total+add, r.Closing, next)
	})
}

// RunEnd 用这一段的 result.usage 和 modelUsage 差值校正，并在 known=true 且落库成功时标记段用量已知（00 §6.5）。
func (t *Tracker) RunEnd(ctx context.Context, run int, result brain.Tokens, modelDelta brain.ModelUsage, known bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	err := t.l.db.Write(ctx, func(tx *store.Tx) error {
		settledAt := t.l.clock.Now()
		reqs, err := tx.UsageRequests(ctx, t.att)
		if err != nil {
			return err
		}
		var mine []store.UsageRequest
		counted := map[string]brain.Tokens{}
		for _, q := range reqs {
			if q.RunNo == run && q.Provisional {
				mine = append(mine, q)
			}
		}
		// 流中的输出数不是最终值：这一段的输出合计以 result.usage 为准，记在最后一次请求上
		for i, q := range mine {
			out := int64(0)
			if i == len(mine)-1 {
				out = result.Output
			}
			tk := brain.Tokens{Input: q.Input, CacheWrite: q.CacheWrite, CacheRead: q.CacheRead, Output: out}
			if err := tx.SetUsageWeighted(ctx, q.ID, out, t.l.Weighted(tk), settledAt); err != nil {
				return err
			}
			counted[q.Model] = counted[q.Model].Add(tk)
		}
		for model, d := range modelDelta {
			extra := d.Sub(counted[model])
			if extra.Input < 0 {
				extra.Input = 0
			}
			if extra.CacheWrite < 0 {
				extra.CacheWrite = 0
			}
			if extra.CacheRead < 0 {
				extra.CacheRead = 0
			}
			if extra.Output < 0 {
				extra.Output = 0
			}
			if extra == (brain.Tokens{}) {
				continue
			}
			if _, err := tx.InsertUsageRequest(ctx, &store.UsageRequest{AttID: t.att, RunNo: run, MsgID: "modelusage:" + strconv.Itoa(run) + ":" + model,
				Model: model, Scope: string(t.scope), WindowKey: t.window, Input: extra.Input, CacheWrite: extra.CacheWrite, CacheRead: extra.CacheRead,
				Output: extra.Output, Weighted: t.l.Weighted(extra), At: settledAt}); err != nil {
				return err
			}
		}
		if known {
			if err := tx.MarkReservationRunKnown(ctx, t.att, run, t.l.clock.Now()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.l.log.Error("校正用量失败", "att", t.att, "run", run, "err", err)
	}
	return err
}

// RunEndTotal 用于不逐请求上报用量的驱动：幂等写入本段增量，known=true 且入账成功时标记用量已知。
func (t *Tracker) RunEndTotal(ctx context.Context, run int, model string, delta brain.Tokens, known bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	err := t.l.db.Write(ctx, func(tx *store.Tx) error {
		if known || delta != (brain.Tokens{}) {
			if _, err := tx.InsertUsageRequest(ctx, &store.UsageRequest{
				AttID: t.att, RunNo: run, MsgID: "seg:" + strconv.Itoa(run), Model: model,
				Scope: string(t.scope), WindowKey: t.window,
				Input: delta.Input, CacheWrite: delta.CacheWrite, CacheRead: delta.CacheRead, Output: delta.Output,
				Weighted: t.l.Weighted(delta), Provisional: false, At: t.l.clock.Now(),
			}); err != nil {
				return err
			}
		}
		if known {
			return tx.MarkReservationRunKnown(ctx, t.att, run, t.l.clock.Now())
		}
		return nil
	})
	if err != nil {
		t.l.log.Error("写入运行段总量失败", "att", t.att, "run", run, "err", err)
	}
	return err
}

// Settle 结算一次尝试（00 §6.6）：统一以正式账本中的 reservation_runs 裁定用量是否完整。
func (t *Tracker) Settle(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.l.SettleAttempt(ctx, t.att)
}

// SettleAttempt 结算一次尝试（正常结束和启动恢复统一调用）。重复调用不会重复结算。
func (l *Ledger) SettleAttempt(ctx context.Context, att string) error {
	return l.db.Write(ctx, func(tx *store.Tx) error {
		r, ok, err := tx.GetReservation(ctx, att)
		if err != nil || !ok {
			return err
		}
		rrs, err := tx.ReservationRuns(ctx, att)
		if err != nil {
			return err
		}
		unknown := false
		for _, rr := range rrs {
			if rr.Delivered && !rr.UsageKnown {
				unknown = true
				break
			}
		}
		used, err := tx.AttemptUsed(ctx, att)
		if err != nil {
			return err
		}
		amount := used
		if unknown && r.Total > amount {
			// 用量缺失：补记差额，使已用量等于预留（00 §6.6）
			if _, err := tx.InsertUsageRequest(ctx, &store.UsageRequest{AttID: att, RunNo: -1, MsgID: "unknown", Model: "unknown", Scope: r.Scope,
				WindowKey: r.WindowKey, Weighted: r.Total - amount, At: l.clock.Now()}); err != nil {
				return err
			}
			amount = r.Total
		}
		_, err = tx.Settle(ctx, &store.Settlement{AttID: att, Scope: r.Scope, WindowKey: r.WindowKey, Weighted: amount, Unknown: unknown, At: l.clock.Now()})
		return err
	})
}

// BindWindow 在驱动开始运行前绑定连接修订和健康版本。过期事件不更新窗口，
// 已发生的用量仍按本次预留正常结算。
func (t *Tracker) BindWindow(current func(context.Context, *store.Tx) bool, ver int64) {
	provider := t.provider
	t.WindowFence = func(ctx context.Context, tx *store.Tx) bool {
		if current != nil && !current(ctx, tx) {
			return false
		}
		ps, _, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", provider)
		return err == nil && ps.Ver == ver
	}
}

// RateLimit 保存限流使用率事件（00 §6.2）：每个驱动和窗口一行；没有使用率就不更新使用率，不当作 0。
func (t *Tracker) RateLimit(ctx context.Context, _ int, rep brain.RateLimitReport) {
	t.l.saveRateLimitReport(ctx, t.provider, t.att, rep, t.WindowFence)
}

// SaveRateLimit 解析并保存一个 Claude rate_limit_event（兼容保留）。
func (l *Ledger) SaveRateLimit(ctx context.Context, att string, raw json.RawMessage) {
	var ev struct {
		Info struct {
			Status   string   `json:"status"`
			ResetsAt int64    `json:"resetsAt"`
			Type     string   `json:"rateLimitType"`
			Util     *float64 `json:"utilization"`
			Windows  map[string]struct {
				Util     *float64 `json:"utilization"`
				ResetsAt int64    `json:"resetsAt"`
			} `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	rep := brain.RateLimitReport{
		WindowName:  ev.Info.Type,
		Status:      ev.Info.Status,
		Utilization: ev.Info.Util,
		Raw:         raw,
	}
	if ev.Info.ResetsAt > 0 {
		rep.ResetsAt = time.Unix(ev.Info.ResetsAt, 0)
	}
	if w, ok := ev.Info.Windows[ev.Info.Type]; ok && rep.Utilization == nil {
		rep.Utilization = w.Util
	}
	for name, w := range ev.Info.Windows {
		if name == ev.Info.Type {
			continue
		}
		var rt time.Time
		if w.ResetsAt > 0 {
			rt = time.Unix(w.ResetsAt, 0)
		}
		rep.SubWindows = append(rep.SubWindows, brain.RateLimitSubWindow{
			WindowName:  name,
			Utilization: w.Util,
			ResetsAt:    rt,
		})
	}
	l.SaveRateLimitReport(ctx, "claude", att, rep)
}

// SaveRateLimitReport 保存一个归一化后的限流窗口报告。
func (l *Ledger) SaveRateLimitReport(ctx context.Context, provider, att string, rep brain.RateLimitReport) {
	l.saveRateLimitReport(ctx, provider, att, rep, nil)
}

func (l *Ledger) saveRateLimitReport(ctx context.Context, provider, att string, rep brain.RateLimitReport, fence func(context.Context, *store.Tx) bool) {
	if provider == "" {
		provider = "claude"
	}
	now := l.clock.Now()
	status := rep.Status
	switch status {
	case "allowed", "allowed_warning", "rejected":
	default:
		l.log.Warn("未知的限流状态，按 allowed_warning 处理", "provider", provider, "status", status)
		status = "allowed_warning"
	}
	_ = l.db.Write(ctx, func(tx *store.Tx) error {
		if fence != nil && !fence(ctx, tx) {
			return nil
		}
		if rep.WindowName != "" {
			if err := tx.UpsertProWindow(ctx, store.ProWindow{
				Provider: provider, Name: rep.WindowName, Utilization: rep.Utilization,
				Status: status, ObservedAt: now, ResetsAt: rep.ResetsAt, AttID: att,
			}); err != nil {
				return err
			}
		}
		for _, sw := range rep.SubWindows {
			if sw.WindowName == "" || sw.WindowName == rep.WindowName {
				continue
			}
			if err := tx.UpsertProWindow(ctx, store.ProWindow{
				Provider: provider, Name: sw.WindowName, Utilization: sw.Utilization,
				Status: "observed", ObservedAt: now, ResetsAt: sw.ResetsAt, AttID: att,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// ProState 是 Pro 刹车的输入（00 §6.2）。
type ProState struct {
	Utilization float64   // 所有有效窗口中最高的使用率
	Rejected    bool      // 有效窗口中有被拒绝的
	RetryAt     time.Time // 所有被拒绝的窗口都到达各自 resetsAt 的时间
}

// Pro 返回指定驱动当前的限流状态。provider 为空时按 claude。
func (l *Ledger) Pro(ctx context.Context, provider ...string) (ProState, error) {
	p := "claude"
	if len(provider) > 0 && provider[0] != "" {
		p = provider[0]
	}
	return l.ProIn(ctx, l.db, p)
}

// ProIn 和 Pro 相同，在调用方的事务中读取。
func (l *Ledger) ProIn(ctx context.Context, q store.Querier, provider string) (ProState, error) {
	if provider == "" {
		provider = "claude"
	}
	ws, err := store.List[store.ProWindow](ctx, q, "name", 0, "provider = ?", provider)
	if err != nil {
		return ProState{}, err
	}
	now := l.clock.Now()
	var s ProState
	for _, w := range ws {
		valid := (!w.ResetsAt.IsZero() && now.Before(w.ResetsAt)) || (w.ResetsAt.IsZero() && now.Sub(w.ObservedAt) < l.cfg.StaleAfter)
		if !valid {
			continue
		}
		if w.Utilization != nil && *w.Utilization > s.Utilization {
			s.Utilization = *w.Utilization
		}
		if w.Status == "rejected" {
			s.Rejected = true
			at := w.ResetsAt
			if at.IsZero() {
				at = w.ObservedAt.Add(l.cfg.RejectedBackoff)
			}
			if at.After(s.RetryAt) {
				s.RetryAt = at
			}
		}
	}
	return s, nil
}

// Tier 把使用率换成刹车档位（00 §6.2）：0、0.6、0.75、0.9。
func Tier(util float64) float64 {
	switch {
	case util >= 0.9:
		return 0.9
	case util >= 0.75:
		return 0.75
	case util >= 0.6:
		return 0.6
	}
	return 0
}

// OutCap 是单次请求的输出上限（恢复会话时第一次请求的估算要加上上一次的输出，00 §6.4）。
func (l *Ledger) OutCap() int64 { return l.cfg.OutCap }

// CheckInitialTx 在首阶段预留前按同一账本公式检查多个新会话的启动额度。
func (l *Ledger) CheckInitialTx(ctx context.Context, tx *store.Tx, scope Scope, inputs ...int64) error {
	var need int64
	for _, input := range inputs {
		bound := l.RequestBound(input)
		need += 2*bound + l.overrun(bound, true)
	}
	return l.ensure(ctx, tx, l.windowKey(l.clock.Now()), scope, need)
}
