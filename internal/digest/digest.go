// Package digest 运行积压概要（04 §4.7.5、05 §6.5）：调用运行器、用账本预留和结算、收尾，并把失败分成三类。
// 选来源、渲染输入、缓存和清单在 ctxbuild 中；这里只负责“给一段输入，得到一段概要”。
package digest

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// Runner 是 05 的运行器。
type Runner interface {
	Run(ctx context.Context, spec brain.RunSpec) brain.Result
}

// CapabilitySource 允许在运行前检查驱动是否支持硬输出上限。
type CapabilitySource interface {
	Registry() *brain.Registry
}

// Config 是概要运行的参数 [初始值]。
type Config struct {
	Timeout  time.Duration // 一次运行的超时
	OutCap   int           // 输出上限：同时用于 CLI 和账本
	ProBrake float64       // Pro 使用率达到它就不生成，把额度留给回复
}

// DefaultConfig 返回初始值。
func DefaultConfig() Config { return Config{Timeout: 20 * time.Second, OutCap: 2048, ProBrake: 0.75} }

// Service 实现 ctxbuild.Digester。
type Service struct {
	db     *store.DB
	runner Runner
	ledger *usage.Ledger
	cfg    Config
	clock  core.Clock
	log    *slog.Logger
	// OnDisabled 在概要因为自己的配置错误被停用时调用一次（告警）
	OnDisabled func(context.Context, string)
	// AllowProd 检查指定驱动是否获准用于正式概要（Scope != ScopeReplay，API-02）。为空时默认放行（兼容旧单测）。
	AllowProd func(provider string) bool
	// State 用于独立概要驱动的健康门禁、内存探测防重与隔离写回（API-03 / R2-a / R2-b）。
	State *wake.BrainStates

	mu       sync.Mutex
	disabled map[string]bool // key: provider + "|" + model
}

// New 创建 Service。
func New(db *store.DB, runner Runner, ledger *usage.Ledger, cfg Config, clock core.Clock, log *slog.Logger) *Service {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, runner: runner, ledger: ledger, cfg: cfg, clock: clock, log: log.With("module", "04", "part", "digest"),
		disabled: map[string]bool{}}
}

func fail(reason string, shared brain.ErrorClass, prov string, retryAt time.Time, invoked bool) error {
	return &ctxbuild.DigestError{Reason: reason, Shared: shared, Provider: prov, RetryAt: retryAt, Invoked: invoked}
}

// ClearDisabled 清除指定驱动（和模型）的概要停用标记（热修改模型时调用）。
func (s *Service) ClearDisabled(provider, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.disabled {
		if k == provider+"|"+model || strings.HasPrefix(k, provider+"|"+model+"\x00") {
			delete(s.disabled, k)
		}
	}
}

func (s *Service) isDisabled(provider, model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disabled[provider+"|"+model]
}

func (s *Service) disable(provider, model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := provider + "|" + model
	if s.disabled[k] {
		return false
	}
	s.disabled[k] = true
	return true
}

// Digest 运行一次概要。它有自己的编号和预留，不碰主尝试的任何状态；所有出口都记录运行并结算（04 §4.7.5）。
func (s *Service) Digest(ctx context.Context, in ctxbuild.DigestInput) (ctxbuild.DigestOutput, error) {
	prov := in.Provider
	if prov == "" {
		prov = "claude"
	}
	key := in.Model
	if token := in.Binding.CacheKey(); token != "" {
		key += "\x00" + token
	}
	if s.isDisabled(prov, key) {
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_DISABLED", "", prov, time.Time{}, false)
	}
	isProd := usage.Scope(in.Scope) != usage.ScopeReplay

	// 1. 准入校验（API-02）：先于任何预留或模型请求，不满足则发零请求直接跳过。
	if isProd && in.Binding.Gen > 0 && !in.Binding.AllowProd {
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
	}
	supportsRateLimit := true
	drv := in.Binding.Driver
	if cs, ok := s.runner.(CapabilitySource); ok || drv != nil {
		if drv == nil && in.Binding.Gen == 0 {
			drv, _ = cs.Registry().Get(prov)
		}
		if drv == nil {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
		}
		if isProd && in.Binding.Gen == 0 && s.AllowProd != nil && !s.AllowProd(prov) {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
		}
		if drv.ReadyCheck() != nil {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
		}
		caps := drv.Capabilities()
		if !caps.SupportsHardOutCap && !in.AllowSoftOutCap {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
		}
		supportsRateLimit = caps.SupportsRateLimitWindow
	} else if isProd && in.Binding.Gen == 0 && s.AllowProd != nil && !s.AllowProd(prov) {
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
	}

	// 2. 独立概要驱动健康门禁与按 provider 内存探测防重（API-03 / R2-a）
	var (
		hasGate     bool
		lease       wake.DigestGateLease
		gateOutcome = wake.DigestGateOutcome{NoWriteback: true}
		completed   bool
	)
	if (in.Independent || in.Background || in.Binding.Gen > 0) && isProd && s.State != nil {
		var ok bool
		lease, ok = s.State.AcquireDigestTarget(ctx, prov, in.Model, in.Binding.Gen, in.Binding.ProviderRev)
		if !ok {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", prov, time.Time{}, false)
		}
		hasGate = true
		defer func() {
			if !completed {
				// panic 等未正常到达结算的异常退出按无结论中断处理，并无条件清除内存探测位
				gateOutcome = wake.DigestGateOutcome{Canceled: true}
			}
			s.State.FinishDigestGate(ctx, lease, gateOutcome)
		}()
	}

	if supportsRateLimit {
		p, err := s.ledger.Pro(ctx, prov)
		if err != nil {
			completed = true
			return ctxbuild.DigestOutput{}, &ctxbuild.DigestError{Reason: "CTX_DIGEST_FAILED", Provider: prov, Cause: err}
		}
		if p.Rejected || p.Utilization >= s.cfg.ProBrake {
			completed = true
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_PRO_BRAKE", "", prov, time.Time{}, false)
		}
	}
	runID := core.NewID("dig")
	est := int64((len(in.System)+len(in.Prompt))/2 + 200)
	// 预留带上这次运行的输出上限：之后的暂记和追加都按它算，不影响聊天的预留
	tracker, err := s.ledger.BeginCappedWith(ctx, prov, runID, usage.Scope(in.Scope), est, int64(s.cfg.OutCap), in.OnReserved)
	if err != nil {
		completed = true
		reason := "CTX_DIGEST_FAILED"
		var insufficient *usage.ErrInsufficient
		if errors.As(err, &insufficient) {
			reason = "CTX_DIGEST_BUDGET"
		}
		return ctxbuild.DigestOutput{}, &ctxbuild.DigestError{Reason: reason, Provider: prov, Cause: err}
	}
	timeout := s.cfg.Timeout
	if in.Timeout > 0 {
		timeout = in.Timeout
	}
	if hasGate {
		tracker.BindWindow(in.Binding.WindowFence, lease.StartVer)
	} else {
		tracker.WindowFence = in.Binding.WindowFence
	}
	res := s.runner.Run(ctx, brain.RunSpec{Driver: drv, Provider: prov, Wak: "digest", Att: runID, Model: in.Model, SystemPrompt: in.System, Prompt: in.Prompt,
		Deadline: s.clock.Now().Add(timeout), MaxTurns: 1, Usage: tracker, Raw: true, NoPersist: true, MaxOutputTokens: s.cfg.OutCap})
	// 同一个收尾：运行记录、结算。账本结算只看 Delivered / UsageKnown（R2-b）。
	wake.RecordRuns(ctx, s.db, runID, res)
	if err := tracker.Settle(context.WithoutCancel(ctx)); err != nil {
		s.log.Error("概要结算失败，留给启动恢复", "run", runID, "err", err)
	}
	invoked := res.Delivered()

	// 端点健康裁定只看错误分类，不以 Delivered==true 为前提（R2-b）
	if hasGate {
		gateOutcome = wake.DigestGateOutcome{
			OK:         res.OK,
			ErrorClass: res.ErrorClass,
			RetryAt:    res.RetryAt,
			Canceled:   errors.Is(ctx.Err(), context.Canceled),
		}
		completed = true
	}

	if res.OK {
		return ctxbuild.DigestOutput{Text: res.Text, RunID: runID}, nil
	}
	s.log.Info("积压概要没有生成", "run", runID, "for", in.ForAttempt, "provider", prov, "independent", in.Independent, "class", res.ErrorClass)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", "", prov, time.Time{}, invoked)
	case res.ErrorClass == brain.ErrServer, res.ErrorClass == brain.ErrContentBlocked:
		return ctxbuild.DigestOutput{}, &ctxbuild.DigestError{Reason: "CTX_DIGEST_FAILED", Provider: prov, Class: res.ErrorClass, Invoked: invoked}
	case res.ErrorClass == brain.ErrAuth, res.ErrorClass == brain.ErrRateLimited, res.ErrorClass == brain.ErrProxyUnavailable:
		// 独立概要故障已由 FinishDigestGate 隔离写回 brain_provider_states[B]，不阻断主聊天 A（Shared=""）；
		// 同驱动概要按 04 §4.7.6 返回 Shared 故障，阻断注定失败的主请求。
		if in.Independent || in.Background {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", "", prov, res.RetryAt, invoked)
		}
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", res.ErrorClass, prov, res.RetryAt, invoked)
	case res.ErrorClass == brain.ErrConfig, res.ErrorClass == brain.ErrSpawnFailed, res.ErrorClass == brain.ErrMCPUnavailable:
		// 概要自己的配置问题（例如模型名无效）：按 (provider, model) 停用，其他驱动不受影响
		if s.disable(prov, key) && s.OnDisabled != nil {
			s.OnDisabled(context.WithoutCancel(ctx), string(res.ErrorClass))
		}
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_DISABLED", "", prov, time.Time{}, invoked)
	case res.ErrorClass == brain.ErrTimeout:
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_TIMEOUT", "", prov, time.Time{}, invoked)
	}
	return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", "", prov, time.Time{}, invoked)
}
