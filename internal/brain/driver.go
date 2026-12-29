package brain

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"
)

// ErrorClass 是错误类别（05 §6.2）。
type ErrorClass string

const (
	ErrNone                 ErrorClass = ""
	ErrConfig               ErrorClass = "config_error"
	ErrMCPUnavailable       ErrorClass = "mcp_unavailable"
	ErrProxyUnavailable     ErrorClass = "proxy_unavailable"
	ErrAuth                 ErrorClass = "auth"
	ErrRateLimited          ErrorClass = "rate_limited"
	ErrSessionLost          ErrorClass = "session_lost"
	ErrOutputCap            ErrorClass = "output_cap"
	ErrOverBudget           ErrorClass = "over_budget"
	ErrMaxTurns             ErrorClass = "max_turns"
	ErrTimeout              ErrorClass = "timeout"
	ErrInvalidOutput        ErrorClass = "invalid_output"
	ErrContentBlocked       ErrorClass = "content_blocked"
	ErrServer               ErrorClass = "server"
	ErrCrash                ErrorClass = "crash"
	ErrSpawnFailed          ErrorClass = "spawn_failed"
	ErrDeliveryRecordFailed ErrorClass = "delivery_record_failed"
	ErrGated                ErrorClass = "gated" // 校正运行前闸门不通过（03 §5.1）：不计次数，唤醒延期
)

// ErrOverBudgetSignal 由 UsageSink 返回，表示已用量超过预留总额，要立即结束进程（00 §6.4）。
var ErrOverBudgetSignal = errors.New("超过预留总额")

// Capabilities 描述一个模型驱动支持的能力边界。
type Capabilities struct {
	SupportsResume          bool // 是否支持外部会话续接
	SupportsSystemFile      bool // 是否支持独立 system prompt
	SupportsPerRequestUsage bool // 是否在流中逐请求上报增量
	SupportsHardOutCap      bool // CLI 是否硬性强制 MaxOutputTokens
	SupportsRateLimitWindow bool // 是否会上报类似 Pro 的使用率窗口
}

// RateLimitSubWindow 是同一事件附带的其他限流窗口观测。
type RateLimitSubWindow struct {
	WindowName  string
	Utilization *float64
	ResetsAt    time.Time
}

// RateLimitReport 是各驱动归一后的限流窗口事件。
type RateLimitReport struct {
	WindowName  string
	Status      string   // "allowed" | "allowed_warning" | "rejected"
	Utilization *float64 // nil 表示无使用率数值
	ResetsAt    time.Time
	SubWindows  []RateLimitSubWindow
	Raw         json.RawMessage
}

// InlineImage 是随首轮 user 提示词直接附带的已压缩图片（用于原生视觉 API 驱动减少 view_image 往返）。
type InlineImage struct {
	Ref       string // 如 m4501#0
	MsgSeq    int64
	MedID     string
	MIME      string
	Data      []byte
	EstTokens int64
}

// InvokeRequest 是 Engine 交给具体 Driver 的单段运行参数。
type InvokeRequest struct {
	AttemptDir        string
	RunNo             int
	Kind              string // "main" | "format_fix" | "media_analysis"
	Model             string
	ExternalSessionID string
	BaselineUsage     ModelUsage
	SystemPrompt      []byte
	Prompt            []byte
	InlineImages      []InlineImage // main 内联图片或 media_analysis 单轮媒体
	Deadline          time.Time
	MaxTurns          int
	MaxOutputTokens   int
	NoPersist         bool

	WorkDir        string // 非空时覆盖驱动默认工作目录（回放隔离用）
	ConfigDir      string // 非空时覆盖驱动默认配置目录（回放隔离用）
	MCPServerURL   string
	MCPBearerToken string
	MCPTimeout     time.Duration
	AllowedTools   []string // 为空时不开放任何工具

	BeforeDeliver func(ctx context.Context, runNo int) error
}

// InvokeSink 接收驱动运行过程中的流式事件。
type InvokeSink interface {
	OnSessionInit(externalSessionID string)
	OnRequestUsage(model, msgID string, u Tokens) error // 返回 ErrOverBudgetSignal 时驱动必须立即停止进程
	OnToolUse()
	OnRetry() error
	OnRateLimit(rep RateLimitReport)
}

// InvokeResult 是单段驱动运行的返回。
type InvokeResult struct {
	ExternalSessionID string
	Text              string
	HasResult         bool // 是否收到了终止 result 事件
	NumTurns          int
	Usage             Tokens     // 本段运行总增量
	UsageKnown        bool       // 只有拿到完整可用用量时才为 true
	ModelUsageEnd     ModelUsage // 支持累计对账的驱动填写
	ErrorClass        ErrorClass
	RetryAt           time.Time // 429 Retry-After / x-ratelimit-reset-* 解析出的建议恢复时刻（零值表示未给出）
	Exit              string
	LocalStop         string
	InitOK            *bool
	Delivered         bool
	ResultJSON        json.RawMessage
	LogPath           string
}

// Driver 是底层模型执行适配器接口（如 claude CLI、antigravity CLI）。
type Driver interface {
	Name() string
	Capabilities() Capabilities
	ReadyCheck() error
	CheckHealth(ctx context.Context) error
	Invoke(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult
}

// Registry 维护已注册的模型驱动。
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
	order   []string
}

// NewRegistry 创建驱动注册表。
func NewRegistry(ds ...Driver) *Registry {
	r := &Registry{drivers: map[string]Driver{}}
	for _, d := range ds {
		r.Register(d)
	}
	return r
}

// Register 登记一个驱动。
func (r *Registry) Register(d Driver) {
	if d == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	name := d.Name()
	if _, exists := r.drivers[name]; !exists {
		r.order = append(r.order, name)
	}
	r.drivers[name] = d
}

// Get 按名字取驱动。支持 "agy" 作为 "antigravity" 别名。
func (r *Registry) Get(name string) (Driver, bool) {
	if r == nil {
		return nil, false
	}
	if name == "agy" {
		name = "antigravity"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[name]
	return d, ok
}

// List 按注册顺序返回全部驱动。
func (r *Registry) List() []Driver {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Driver, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.drivers[n])
	}
	return out
}

// Names 按注册顺序返回全部驱动名。
func (r *Registry) Names() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
}

// Close 释放支持关闭的驱动资源（如常驻子进程池或连接池）。
func (r *Registry) Close() error {
	if r == nil {
		return nil
	}
	var errs []error
	for _, d := range r.List() {
		if c, ok := d.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// UsageSink 接收运行中的用量与交付状态（00 §6.5）。每次尝试一个。
type UsageSink interface {
	// MarkDelivering 在子进程启动前登记本次运行段的交付意图。返回错误时不启动子进程。
	MarkDelivering(ctx context.Context, run int) error
	// CancelDelivering 在确认子进程未启动（例如 spawn_failed）时关闭该段的交付意图。
	CancelDelivering(ctx context.Context, run int) error
	// Request 在逐请求模式收到新模型请求时调用（按 message.id 去重之后）。返回错误时结束进程。
	Request(ctx context.Context, run int, model, msgID string, u Tokens) error
	// Retry 在出现 api_retry 时为重试预留一次请求上界；返回错误时结束进程（00 §6.4）。
	Retry(ctx context.Context, run int) error
	// RateLimit 保存限流使用率事件（00 §6.2）。
	RateLimit(ctx context.Context, run int, rep RateLimitReport)
	// Correction 在校正运行开始前为它的第一次请求追加预留（00 §6.4、05 §3.5）；返回错误时不启动校正。
	Correction(ctx context.Context, promptTokens int64) error
	// RunEnd 用这一段的 result.usage 和 modelUsage 差值校正（00 §6.5）；known=true 且入账成功时标记段用量为已知。
	RunEnd(ctx context.Context, run int, resultUsage Tokens, modelDelta ModelUsage, known bool) error
	// RunEndTotal 用于不逐请求上报用量的驱动：直接入账运行段总增量；known=true 且入账成功时标记段用量为已知。
	RunEndTotal(ctx context.Context, run int, model string, delta Tokens, known bool) error
}

// NewToken 生成一个网关令牌（32 字节随机数，05 §3.2）。
func NewToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// TokenHash 返回令牌的哈希；日志里只记前 8 位。
func TokenHash(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// Replace publishes one complete view. The runtime owns driver retirement.
func (r *Registry) Replace(ds []Driver) {
	next := NewRegistry(ds...)
	r.mu.Lock()
	r.order, r.drivers = next.order, next.drivers
	r.mu.Unlock()
}
