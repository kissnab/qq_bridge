// Package digest 运行积压概要（04 §4.7.5、05 §6.5）：调用运行器、用账本预留和结算、收尾，并把失败分成三类。
// 选来源、渲染输入、缓存和清单在 ctxbuild 中；这里只负责“给一段输入，得到一段概要”。
package digest

import (
	"context"
	"errors"
	"log/slog"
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
func DefaultConfig() Config { return Config{Timeout: 20 * time.Second, OutCap: 800, ProBrake: 0.75} }

// Service 实现 ctxbuild.Digester。
type Service struct {
	db     *store.DB
	runner Runner
	ledger *usage.Ledger
	cfg    Config
	clock  core.Clock
	log    *slog.Logger
	// OnDisabled 在概要因为自己的配置错误被停用时调用一次（告警）
	OnDisabled func(class string)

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

func fail(reason string, shared brain.ErrorClass, invoked bool) error {
	return &ctxbuild.DigestError{Reason: reason, Shared: shared, Invoked: invoked}
}

// ClearDisabled 清除指定驱动（和模型）的概要停用标记（热修改模型时调用）。
func (s *Service) ClearDisabled(provider, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.disabled, provider+"|"+model)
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
	if s.isDisabled(prov, in.Model) {
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_DISABLED", "", false)
	}
	supportsRateLimit := true
	if cs, ok := s.runner.(CapabilitySource); ok {
		if drv, ok := cs.Registry().Get(prov); ok {
			caps := drv.Capabilities()
			if !caps.SupportsHardOutCap {
				return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_SKIPPED", "", false)
			}
			supportsRateLimit = caps.SupportsRateLimitWindow
		}
	}
	if supportsRateLimit {
		if p, err := s.ledger.Pro(ctx, prov); err != nil || p.Rejected || p.Utilization >= s.cfg.ProBrake {
			return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_PRO_BRAKE", "", false)
		}
	}
	runID := core.NewID("dig")
	est := int64((len(in.System)+len(in.Prompt))/2 + 200)
	// 预留带上这次运行的输出上限：之后的暂记和追加都按它算，不影响聊天的预留
	tracker, err := s.ledger.BeginCappedFor(ctx, prov, runID, usage.Scope(in.Scope), est, int64(s.cfg.OutCap))
	if err != nil {
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_BUDGET", "", false)
	}
	res := s.runner.Run(ctx, brain.RunSpec{Provider: prov, Wak: "digest", Att: runID, Model: in.Model, SystemPrompt: in.System, Prompt: in.Prompt,
		Deadline: s.clock.Now().Add(s.cfg.Timeout), MaxTurns: 1, Usage: tracker, Raw: true, NoPersist: true, MaxOutputTokens: s.cfg.OutCap})
	// 同一个收尾：运行记录、结算。调用发生了就计费，不因为之后的任何失败消失
	wake.RecordRuns(ctx, s.db, runID, res)
	if err := tracker.Settle(context.WithoutCancel(ctx)); err != nil {
		s.log.Error("概要结算失败，留给启动恢复", "run", runID, "err", err)
	}
	invoked := res.Delivered()
	if res.OK {
		return ctxbuild.DigestOutput{Text: res.Text, RunID: runID}, nil
	}
	s.log.Info("积压概要没有生成", "run", runID, "for", in.ForAttempt, "class", res.ErrorClass)
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", "", invoked)
	case res.ErrorClass == brain.ErrAuth, res.ErrorClass == brain.ErrRateLimited, res.ErrorClass == brain.ErrProxyUnavailable:
		// 共享故障：和聊天用同一个令牌、代理和窗口，主运行不应再发（04 §4.7.6）
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", res.ErrorClass, invoked)
	case res.ErrorClass == brain.ErrConfig, res.ErrorClass == brain.ErrSpawnFailed, res.ErrorClass == brain.ErrMCPUnavailable:
		// 概要自己的配置问题（例如模型名无效）：按 (provider, model) 停用，其他驱动不受影响
		if s.disable(prov, in.Model) && s.OnDisabled != nil {
			s.OnDisabled(string(res.ErrorClass))
		}
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_DISABLED", "", invoked)
	case res.ErrorClass == brain.ErrTimeout:
		return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_TIMEOUT", "", invoked)
	}
	return ctxbuild.DigestOutput{}, fail("CTX_DIGEST_FAILED", "", invoked)
}
