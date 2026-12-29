package brain

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// EngineConfig 是大脑引擎的公共配置（不包含特定驱动的私有字段）。
type EngineConfig struct {
	AttemptRoot string // data/wakes
	MinFixTime  time.Duration
	GatewayURL  string
	ToolTimeout time.Duration
	Rules       Rules
	Log         *slog.Logger
}

// RunSpec 是一次尝试的输入（05 §2.1）。
type RunSpec struct {
	MaxStickers int
	Driver Driver `json:"-"`
	Provider       string // 显式指定驱动名（"claude" | "antigravity"）
	Wak, Att       string
	Model          string
	ResumeID       string     // 为空表示新建会话
	Baseline       ModelUsage // 恢复会话时上一段结束时的 modelUsage
	SystemPrompt   []byte
	Prompt         []byte
	InlineImages   []InlineImage // 可选：随首轮 user 消息直接附带的已压缩图片（原生视觉 API 驱动）
	Deadline       time.Time
	MaxTurns       int
	Tools          []string // 本次允许的网关工具名（不含前缀）
	Token          string   // 网关令牌；为空时生成
	Refs           RefResolver
	ChineseContext bool
	AllowAttention bool
	BeforeDeliver  func(ctx context.Context, run int) error
	Usage          UsageSink
	BeforeFix      func(ctx context.Context) error // 启动校正运行之前的检查（03 §5.1）；返回错误时不校正，尝试以 gated 结束
	Raw            bool                            // 不按她的结果格式解析，不做格式校正：正常结束就算成功（05 §6.4 的认证检查）
	NoPersist      bool                            // 不保留会话
	// MaxOutputTokens 是这次运行自己的输出上限；0 表示用驱动配置。不修改共享配置（05 §6.5）
	MaxOutputTokens int

	// 以下可选字段用于回放空间等需要覆盖默认路径或网关地址的调用方。
	WorkDir     string
	ConfigDir   string
	AttemptRoot string
	GatewayURL  string
	ToolTimeout time.Duration
}

// RunRecord 是一段运行的记录（05 §8.2）。
type RunRecord struct {
	RunNo       int
	Kind        string // main、format_fix
	Provider    string
	SessionID   string
	Resumed     bool
	StartedAt   time.Time
	EndedAt     time.Time
	Exit        string
	LocalStop   string
	InitOK      *bool
	ErrorClass  ErrorClass
	RetryAt     time.Time
	NumTurns    int
	Usage       Tokens
	ModelBase   ModelUsage
	ModelEnd    ModelUsage
	LogPath     string
	ResultJSON  json.RawMessage
	InvalidRule string
	Delivered   bool // 这一段启动了子进程
	UsageKnown  bool // 这一段的用量完整且已写入账本
}

// Result 是一次尝试的结果。
type Result struct {
	OK              bool
	Provider        string
	ErrorClass      ErrorClass
	RetryAt         time.Time
	FailedRun       int
	ClaudeSessionID string
	Reply           ChatReply
	Text            string // Raw 运行的原始结果文字
	Runs            []RunRecord
	ModelUsageEnd   ModelUsage
	TokenHash       string
}

// Delivered 表示有一段运行启动了子进程（请求可能已经交给服务端）。
func (r Result) Delivered() bool {
	for _, x := range r.Runs {
		if x.Delivered {
			return true
		}
	}
	return false
}

// UsageUnknown 表示存在已交付但用量尚未完整入账的运行段，结算时应按预留保守计入（00 §6.6）。
func (r Result) UsageUnknown() bool {
	for _, x := range r.Runs {
		if x.Delivered && !x.UsageKnown {
			return true
		}
	}
	return false
}

// Engine 编排一次尝试的通用步骤（目录准备、交付前登记、格式解析、格式校正），底层模型调用委托给 Driver。
type Engine struct {
	cfg EngineConfig
	reg *Registry
}

// NewEngine 创建大脑引擎。
func NewEngine(cfg EngineConfig, reg *Registry) *Engine {
	if cfg.MinFixTime == 0 {
		cfg.MinFixTime = 20 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Rules.MaxMessages == 0 {
		cfg.Rules = DefaultRules()
	}
	if reg == nil {
		reg = NewRegistry()
	}
	return &Engine{cfg: cfg, reg: reg}
}

// Registry 返回引擎持有的驱动注册表。
func (e *Engine) Registry() *Registry { return e.reg }

// Run 执行主运行；结果无效且驱动支持续接时在同一次尝试内做一次格式校正（05 §3.5、§5.4）。
func (e *Engine) Run(ctx context.Context, spec RunSpec) Result {
	if spec.Token == "" {
		spec.Token = NewToken()
	}
	res := Result{Provider: spec.Provider, TokenHash: TokenHash(spec.Token)}
	drv := spec.Driver
	if drv == nil {
		drv, _ = e.reg.Get(spec.Provider)
	}
	if drv == nil {
		res.ErrorClass = ErrConfig
		return res
	}
	res.Provider = drv.Name()
	root := spec.AttemptRoot
	if root == "" {
		root = e.cfg.AttemptRoot
	}
	dir := filepath.Join(root, spec.Wak, spec.Att)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		res.ErrorClass = ErrConfig
		return res
	}
	if err := os.WriteFile(filepath.Join(dir, "system.md"), spec.SystemPrompt, 0o600); err != nil {
		res.ErrorClass = ErrConfig
		return res
	}

	turns := spec.MaxTurns
	rec0, text0 := e.runSegment(ctx, drv, spec, dir, 0, "main", spec.ResumeID, spec.Baseline, spec.Prompt, turns)
	res.Runs = append(res.Runs, rec0)
	res.ClaudeSessionID = rec0.SessionID
	res.ModelUsageEnd = rec0.ModelEnd
	if rec0.ErrorClass != ErrNone {
		res.ErrorClass, res.RetryAt, res.FailedRun = rec0.ErrorClass, rec0.RetryAt, 0
		return res
	}
	if spec.Raw {
		res.OK = true
		res.Text = text0
		return res
	}
	rules := e.cfg.Rules
	rules.MaxStickers = spec.MaxStickers
	reply, err := Parse(text0, ParseOptions{Refs: spec.Refs, AllowAttention: spec.AllowAttention, ChineseContext: spec.ChineseContext}, rules)
	if err == nil {
		res.OK, res.Reply = true, reply
		return res
	}

	// 格式校正（05 §5.4）：不支持续接的驱动首版不做增量校正
	var inv *Invalid
	errors.As(err, &inv)
	res.Runs[0].InvalidRule = inv.Rule
	if !drv.Capabilities().SupportsResume || spec.NoPersist {
		res.ErrorClass, res.FailedRun = ErrInvalidOutput, 0
		return res
	}
	left := turns - rec0.NumTurns
	if left <= 0 || time.Until(spec.Deadline) < e.cfg.MinFixTime {
		res.ErrorClass, res.FailedRun = ErrInvalidOutput, 0
		return res
	}
	if spec.BeforeFix != nil {
		if err := spec.BeforeFix(ctx); err != nil {
			res.Runs[0].LocalStop = "fix_gated: " + err.Error()
			res.ErrorClass, res.FailedRun = ErrGated, 0
			return res
		}
	}
	prompt := FormatFixPrompt
	if inv.TooLong {
		prompt = FormatFixPromptTooLong
	}
	if spec.Usage != nil { // 预留不足就不启动校正，尝试失败（05 §3.5，评审 C-03）
		if err := spec.Usage.Correction(ctx, int64((len(prompt)+1)/2)); err != nil {
			res.Runs[0].LocalStop = "fix_not_reserved: " + err.Error()
			res.ErrorClass, res.FailedRun = ErrInvalidOutput, 0
			return res
		}
	}
	rec1, text1 := e.runSegment(ctx, drv, spec, dir, 1, "format_fix", rec0.SessionID, rec0.ModelEnd, []byte(prompt), left)
	res.Runs = append(res.Runs, rec1)
	if rec1.ModelEnd != nil {
		res.ModelUsageEnd = rec1.ModelEnd
	}
	if rec1.ErrorClass != ErrNone {
		res.ErrorClass, res.RetryAt, res.FailedRun = rec1.ErrorClass, rec1.RetryAt, 1
		return res
	}
	reply, err = Parse(text1, ParseOptions{Refs: spec.Refs, AllowAttention: spec.AllowAttention, ChineseContext: spec.ChineseContext}, rules)
	if err != nil {
		errors.As(err, &inv)
		res.Runs[1].InvalidRule = inv.Rule
		res.ErrorClass, res.FailedRun = ErrInvalidOutput, 1
		return res
	}
	res.OK, res.Reply = true, reply
	return res
}

type engineSink struct {
	ctx       context.Context
	runNo     int
	kind      string
	att       string
	usage     UsageSink
	cancelFix context.CancelFunc

	mu        sync.Mutex
	seen      map[string]bool
	toolInFix bool
}

func (s *engineSink) OnSessionInit(string) {}

func (s *engineSink) OnRequestUsage(model, msgID string, u Tokens) error {
	if msgID != "" {
		s.mu.Lock()
		dup := s.seen[msgID]
		s.seen[msgID] = true
		s.mu.Unlock()
		if dup {
			return nil
		}
	}
	if s.usage == nil {
		return nil
	}
	return s.usage.Request(s.ctx, s.runNo, model, msgID, u)
}

func (s *engineSink) OnToolUse() {
	if s.kind == "format_fix" {
		s.mu.Lock()
		s.toolInFix = true
		s.mu.Unlock()
		if s.cancelFix != nil {
			s.cancelFix()
		}
	}
}

func (s *engineSink) OnRetry() error {
	if s.usage == nil {
		return nil
	}
	return s.usage.Retry(s.ctx, s.runNo)
}

func (s *engineSink) OnRateLimit(rep RateLimitReport) {
	if s.usage != nil {
		s.usage.RateLimit(s.ctx, s.runNo, rep)
	}
}

func (e *Engine) runSegment(ctx context.Context, drv Driver, spec RunSpec, dir string, runNo int, kind, resume string, base ModelUsage, prompt []byte, turns int) (RunRecord, string) {
	if err := os.WriteFile(filepath.Join(dir, runPromptName(runNo)), prompt, 0o600); err != nil {
		now := time.Now()
		return RunRecord{RunNo: runNo, Kind: kind, Provider: drv.Name(), Resumed: resume != "", StartedAt: now, EndedAt: now, ErrorClass: ErrConfig, ModelBase: base}, ""
	}
	gwURL := spec.GatewayURL
	if gwURL == "" {
		gwURL = e.cfg.GatewayURL
	}
	toolTimeout := spec.ToolTimeout
	if toolTimeout == 0 {
		toolTimeout = e.cfg.ToolTimeout
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	sink := &engineSink{ctx: ctx, runNo: runNo, kind: kind, att: spec.Att, usage: spec.Usage, cancelFix: cancelRun, seen: map[string]bool{}}

	beforeDeliver := func(bctx context.Context, rno int) error {
		if spec.BeforeDeliver != nil {
			if err := spec.BeforeDeliver(bctx, rno); err != nil {
				return err
			}
		}
		if spec.Usage != nil {
			return spec.Usage.MarkDelivering(bctx, rno)
		}
		return nil
	}

	var inlineImgs []InlineImage
	if kind == "main" {
		inlineImgs = spec.InlineImages
	}
	req := InvokeRequest{
		AttemptDir:        dir,
		RunNo:             runNo,
		Kind:              kind,
		Model:             spec.Model,
		ExternalSessionID: resume,
		BaselineUsage:     base,
		SystemPrompt:      spec.SystemPrompt,
		Prompt:            prompt,
		InlineImages:      inlineImgs,
		Deadline:          spec.Deadline,
		MaxTurns:          turns,
		MaxOutputTokens:   spec.MaxOutputTokens,
		NoPersist:         spec.NoPersist,
		WorkDir:           spec.WorkDir,
		ConfigDir:         spec.ConfigDir,
		MCPServerURL:      gwURL,
		MCPBearerToken:    spec.Token,
		MCPTimeout:        toolTimeout,
		AllowedTools:      spec.Tools,
		BeforeDeliver:     beforeDeliver,
	}
	ir := drv.Invoke(runCtx, req, sink)

	sink.mu.Lock()
	toolInFix := sink.toolInFix
	sink.mu.Unlock()
	if toolInFix && ir.ErrorClass == ErrCrash && ctx.Err() == nil {
		ir.ErrorClass = ErrInvalidOutput
		if ir.LocalStop == "" {
			ir.LocalStop = "tool_in_format_fix"
		}
	}

	rec := RunRecord{
		RunNo:       runNo,
		Kind:        kind,
		Provider:    drv.Name(),
		SessionID:   ir.ExternalSessionID,
		Resumed:     resume != "",
		StartedAt:   time.Now(),
		EndedAt:     time.Now(),
		Exit:        ir.Exit,
		LocalStop:   ir.LocalStop,
		InitOK:      ir.InitOK,
		ErrorClass:  ir.ErrorClass,
		RetryAt:     ir.RetryAt,
		NumTurns:    ir.NumTurns,
		Usage:       ir.Usage,
		ModelBase:   base,
		ModelEnd:    ir.ModelUsageEnd,
		LogPath:     ir.LogPath,
		ResultJSON:  ir.ResultJSON,
		Delivered:   ir.Delivered,
		UsageKnown:  false,
	}

	if !ir.Delivered {
		if spec.Usage != nil {
			_ = spec.Usage.CancelDelivering(context.WithoutCancel(ctx), runNo)
		}
		return rec, ""
	}

	if spec.Usage != nil {
		uctx := context.WithoutCancel(ctx)
		if drv.Capabilities().SupportsPerRequestUsage {
			// 截断等业务错误也可能带有完整的逐请求用量。
			if ir.HasResult || ir.UsageKnown {
				if err := spec.Usage.RunEnd(uctx, runNo, ir.Usage, DiffUsage(ir.ModelUsageEnd, base), ir.UsageKnown); err == nil && ir.UsageKnown {
					rec.UsageKnown = true
				}
			}
		} else {
			if err := spec.Usage.RunEndTotal(uctx, runNo, spec.Model, ir.Usage, ir.UsageKnown); err == nil && ir.UsageKnown {
				rec.UsageKnown = true
			}
		}
	} else {
		rec.UsageKnown = ir.UsageKnown
	}
	return rec, ir.Text
}

func runPromptName(runNo int) string {
	return "r" + string(rune('0'+runNo)) + ".prompt.txt"
}
