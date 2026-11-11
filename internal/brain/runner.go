package brain

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	ErrServer               ErrorClass = "server"
	ErrCrash                ErrorClass = "crash"
	ErrSpawnFailed          ErrorClass = "spawn_failed"
	ErrDeliveryRecordFailed ErrorClass = "delivery_record_failed"
	ErrGated                ErrorClass = "gated" // 校正运行前闸门不通过（03 §5.1）：不计次数，唤醒延期
)

// ErrOverBudgetSignal 由 UsageSink 返回，表示已用量超过预留总额，要立即结束进程（00 §6.4）。
var ErrOverBudgetSignal = errors.New("超过预留总额")

// UsageSink 接收运行中的用量（00 §6.5）。每次尝试一个。
type UsageSink interface {
	// Request 在每收到一次新的模型请求时调用（按 message.id 去重之后）。返回错误时结束进程。
	Request(ctx context.Context, run int, model, msgID string, u Tokens) error
	// Retry 在出现 api_retry 时为重试预留一次请求上界；返回错误时结束进程（00 §6.4）。
	Retry(ctx context.Context, run int) error
	// RateLimit 保存 Pro 使用率事件（00 §6.2）。
	RateLimit(ctx context.Context, run int, raw json.RawMessage)
	// Correction 在校正运行开始前为它的第一次请求追加预留（00 §6.4、05 §3.5）；返回错误时不启动校正。
	Correction(ctx context.Context, promptTokens int64) error
	// RunEnd 用这一段的 result.usage 和 modelUsage 差值校正（00 §6.5）。
	RunEnd(ctx context.Context, run int, resultUsage Tokens, modelDelta ModelUsage)
}

// Config 是运行器的固定配置。
type Config struct {
	ClaudeBin       string
	WorkDir         string // 每个空间一个固定的空目录（05 §3.1）
	AttemptRoot     string // data/wakes
	ConfigDir       string // CLAUDE_CONFIG_DIR
	OAuthToken      string
	HTTPSProxy      string
	NoProxy         string
	MaxOutputTokens int
	InitTimeout     time.Duration
	KillGrace       time.Duration
	MinFixTime      time.Duration // 校正运行需要的最少剩余时间（00 §6.1：20 秒）
	ExtraEnv        []string      // 只用于测试（假 claude 的脚本路径）
	GatewayURL      string
	ToolTimeout     time.Duration
	ProxyCheck      func(ctx context.Context) error
	Rules           Rules
	Log             *slog.Logger
}

// RunSpec 是一次尝试的输入（05 §2.1）。
type RunSpec struct {
	Wak, Att       string
	Model          string
	ResumeID       string     // 为空表示新建会话
	Baseline       ModelUsage // 恢复会话时上一段结束时的 modelUsage
	SystemPrompt   []byte
	Prompt         []byte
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
	NoPersist      bool                            // 不保留会话（--no-session-persistence）
	// MaxOutputTokens 是这次运行自己的输出上限；0 表示用运行器的配置。不修改共享配置（05 §6.5）
	MaxOutputTokens int
}

// RunRecord 是一段运行的记录（05 §8.2）。
type RunRecord struct {
	RunNo       int
	Kind        string // main、format_fix
	SessionID   string
	Resumed     bool
	StartedAt   time.Time
	EndedAt     time.Time
	Exit        string
	LocalStop   string
	InitOK      *bool
	ErrorClass  ErrorClass
	NumTurns    int
	Usage       Tokens
	ModelBase   ModelUsage
	ModelEnd    ModelUsage
	LogPath     string
	ResultJSON  json.RawMessage
	InvalidRule string
	Delivered   bool // 这一段启动了子进程
}

// Result 是一次尝试的结果。
type Result struct {
	OK              bool
	ErrorClass      ErrorClass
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

// UsageUnknown 表示用量缺失：交付过，但最后一段没有 result 事件，结算时按预留计入（00 §6.6）。
// 运行器在启动子进程之前就返回时 Runs 为空，这时没有交付，不是缺失（评审 C-02）。
func (r Result) UsageUnknown() bool {
	return len(r.Runs) > 0 && r.Delivered() && r.Runs[len(r.Runs)-1].ResultJSON == nil
}

// Runner 运行 claude 子进程。
type Runner struct {
	cfg Config

	proxyMu sync.Mutex
	proxyAt time.Time
	proxyOK bool
}

// NewRunner 创建运行器。
func NewRunner(cfg Config) *Runner {
	if cfg.InitTimeout == 0 {
		cfg.InitTimeout = 30 * time.Second
	}
	if cfg.KillGrace == 0 {
		cfg.KillGrace = 5 * time.Second
	}
	if cfg.MinFixTime == 0 {
		cfg.MinFixTime = 20 * time.Second
	}
	if cfg.MaxOutputTokens == 0 {
		cfg.MaxOutputTokens = 4000
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Rules.MaxMessages == 0 {
		cfg.Rules = DefaultRules()
	}
	return &Runner{cfg: cfg}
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

// checkProxy 每次启动子进程之前检查代理，结果缓存 30 秒（05 §4.4）。
func (r *Runner) checkProxy(ctx context.Context, force bool) bool {
	if r.cfg.ProxyCheck == nil {
		return true
	}
	r.proxyMu.Lock()
	defer r.proxyMu.Unlock()
	if !force && !r.proxyAt.IsZero() && time.Since(r.proxyAt) < 30*time.Second {
		return r.proxyOK
	}
	r.proxyOK = r.cfg.ProxyCheck(ctx) == nil
	r.proxyAt = time.Now()
	return r.proxyOK
}

// Run 执行主运行；结果无效时在同一次尝试内做一次格式校正（05 §3.5、§5.4）。
func (r *Runner) Run(ctx context.Context, spec RunSpec) Result {
	if spec.Token == "" {
		spec.Token = NewToken()
	}
	res := Result{TokenHash: TokenHash(spec.Token)}
	dir := filepath.Join(r.cfg.AttemptRoot, spec.Wak, spec.Att)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		res.ErrorClass = ErrConfig
		return res
	}
	if err := os.WriteFile(filepath.Join(dir, "system.md"), spec.SystemPrompt, 0o600); err != nil {
		res.ErrorClass = ErrConfig
		return res
	}
	defer os.Remove(filepath.Join(dir, "mcp.json")) // 尝试结束后删除（05 §3.1）
	if len(spec.Tools) > 0 {
		if err := r.writeMCP(dir, spec); err != nil {
			res.ErrorClass = ErrConfig
			return res
		}
	}
	turns := spec.MaxTurns
	rec0, ev0 := r.runOnce(ctx, spec, dir, 0, "main", spec.ResumeID, spec.Baseline, spec.Prompt, turns)
	res.Runs = append(res.Runs, rec0)
	res.ClaudeSessionID = rec0.SessionID
	res.ModelUsageEnd = rec0.ModelEnd
	if rec0.ErrorClass != ErrNone {
		res.ErrorClass, res.FailedRun = rec0.ErrorClass, 0
		return res
	}
	if spec.Raw {
		res.OK = true
		if ev0 != nil && ev0.Result != nil {
			res.Text = *ev0.Result
		}
		return res
	}
	reply, err := Parse(*ev0.Result, ParseOptions{Refs: spec.Refs, AllowAttention: spec.AllowAttention, ChineseContext: spec.ChineseContext}, r.cfg.Rules)
	if err == nil {
		res.OK, res.Reply = true, reply
		return res
	}
	// 格式校正（05 §5.4）：检查剩余的轮数和时间
	var inv *Invalid
	errors.As(err, &inv)
	res.Runs[0].InvalidRule = inv.Rule
	left := turns - rec0.NumTurns
	if left <= 0 || time.Until(spec.Deadline) < r.cfg.MinFixTime {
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
	rec1, ev1 := r.runOnce(ctx, spec, dir, 1, "format_fix", rec0.SessionID, rec0.ModelEnd, []byte(prompt), left)
	res.Runs = append(res.Runs, rec1)
	if rec1.ModelEnd != nil {
		res.ModelUsageEnd = rec1.ModelEnd
	}
	if rec1.ErrorClass != ErrNone {
		res.ErrorClass, res.FailedRun = rec1.ErrorClass, 1
		return res
	}
	reply, err = Parse(*ev1.Result, ParseOptions{Refs: spec.Refs, AllowAttention: spec.AllowAttention, ChineseContext: spec.ChineseContext}, r.cfg.Rules)
	if err != nil {
		errors.As(err, &inv)
		res.Runs[1].InvalidRule = inv.Rule
		res.ErrorClass, res.FailedRun = ErrInvalidOutput, 1
		return res
	}
	res.OK, res.Reply = true, reply
	return res
}

func (r *Runner) writeMCP(dir string, spec RunSpec) error {
	cfg := map[string]any{"mcpServers": map[string]any{"bridge": map[string]any{
		"type": "http", "url": r.cfg.GatewayURL,
		"headers": map[string]string{"Authorization": "Bearer " + spec.Token},
		"timeout": r.cfg.ToolTimeout.Milliseconds(),
	}}}
	b, _ := json.Marshal(cfg)
	return os.WriteFile(filepath.Join(dir, "mcp.json"), b, 0o600)
}

// env 按白名单构造子进程的环境（00 §10），不继承 bridge 的其他环境变量。
func (r *Runner) env(maxOut int) []string {
	if maxOut == 0 {
		maxOut = r.cfg.MaxOutputTokens
	}
	e := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TZ=Asia/Shanghai",
		"CLAUDE_CODE_OAUTH_TOKEN=" + r.cfg.OAuthToken,
		"CLAUDE_CONFIG_DIR=" + r.cfg.ConfigDir,
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS=" + strconv.Itoa(maxOut),
	}
	if r.cfg.HTTPSProxy != "" {
		e = append(e, "HTTPS_PROXY="+r.cfg.HTTPSProxy, "NO_PROXY="+r.cfg.NoProxy)
	}
	return append(e, r.cfg.ExtraEnv...)
}

func (r *Runner) args(spec RunSpec, dir, resume string, turns int) []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--model", spec.Model,
		"--system-prompt-file", filepath.Join(dir, "system.md"),
		"--tools", "",
		"--setting-sources", "project",
		"--permission-mode", "dontAsk",
		"--max-turns", strconv.Itoa(turns)}
	if len(spec.Tools) > 0 {
		a = append(a, "--strict-mcp-config", "--mcp-config", filepath.Join(dir, "mcp.json"), "--allowedTools", "mcp__bridge__*")
	} else {
		a = append(a, "--strict-mcp-config")
	}
	if resume != "" {
		a = append(a, "--resume", resume)
	}
	if spec.NoPersist {
		a = append(a, "--no-session-persistence")
	}
	return a
}

type runState struct {
	mu        sync.Mutex
	seen      map[string]bool
	init      *event
	result    *event
	stop      string     // 本地终止原因
	stopClass ErrorClass // 本地终止对应的错误类别
	synthetic bool
	rejected  bool
	authHint  bool
	toolUse   bool
}

func (s *runState) setStop(reason string, class ErrorClass) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != "" {
		return false
	}
	s.stop, s.stopClass = reason, class
	return true
}

// runOnce 执行一段运行。返回这一段的记录和 result 事件。
func (r *Runner) runOnce(ctx context.Context, spec RunSpec, dir string, runNo int, kind, resume string, base ModelUsage, prompt []byte, turns int) (RunRecord, *event) {
	rec := RunRecord{RunNo: runNo, Kind: kind, Resumed: resume != "", StartedAt: time.Now(), ModelBase: base,
		LogPath: filepath.Join(dir, fmt.Sprintf("r%d.stream.jsonl", runNo))}
	finish := func(c ErrorClass) (RunRecord, *event) {
		rec.ErrorClass, rec.EndedAt = c, time.Now()
		return rec, nil
	}
	// 代理检查在交付之前：代理不可达时，输入肯定没有交出
	if !r.checkProxy(ctx, false) {
		rec.LocalStop = "proxy_unavailable"
		return finish(ErrProxyUnavailable)
	}
	if spec.BeforeDeliver != nil {
		if err := spec.BeforeDeliver(ctx, runNo); err != nil {
			rec.LocalStop = "before_deliver: " + err.Error()
			return finish(ErrDeliveryRecordFailed)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("r%d.prompt.txt", runNo)), prompt, 0o600); err != nil {
		return finish(ErrConfig)
	}
	logf, err := os.OpenFile(rec.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return finish(ErrConfig)
	}
	defer logf.Close()

	cmd := exec.Command(r.cfg.ClaudeBin, r.args(spec, dir, resume, turns)...)
	cmd.Dir = r.cfg.WorkDir
	cmd.Env = r.env(spec.MaxOutputTokens)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, _ := os.OpenFile(filepath.Join(dir, fmt.Sprintf("r%d.stderr", runNo)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if stderr != nil {
		defer stderr.Close()
		cmd.Stderr = stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return finish(ErrSpawnFailed)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return finish(ErrSpawnFailed)
	}
	if err := cmd.Start(); err != nil {
		rec.LocalStop = "spawn: " + err.Error()
		return finish(ErrSpawnFailed)
	}
	rec.Delivered = true
	st := &runState{seen: map[string]bool{}}
	kill := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		time.AfterFunc(r.cfg.KillGrace, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	}
	stopWith := func(reason string, class ErrorClass) {
		if st.setStop(reason, class) {
			kill()
		}
	}
	// 提示词经 stdin 传入；写到一半出错时进程已经启动，按会话失效处理（03 §6.3）
	go func() {
		_, err := stdin.Write(prompt)
		stdin.Close()
		if err != nil {
			stopWith("stdin: "+err.Error(), ErrCrash)
		}
	}()
	deadline := time.Until(spec.Deadline)
	if deadline <= 0 {
		deadline = time.Millisecond
	}
	dl := time.AfterFunc(deadline, func() { stopWith("deadline", ErrTimeout) })
	defer dl.Stop()
	initTimer := time.AfterFunc(r.cfg.InitTimeout, func() {
		st.mu.Lock()
		got := st.init != nil || st.result != nil
		st.mu.Unlock()
		if got {
			return
		}
		if !r.checkProxy(context.Background(), true) {
			stopWith("init_timeout_proxy", ErrProxyUnavailable)
		} else {
			stopWith("init_timeout", ErrTimeout)
		}
	})
	defer initTimer.Stop()
	ctxDone := make(chan struct{})
	defer close(ctxDone)
	go func() {
		select {
		case <-ctx.Done():
			stopWith("cancelled", ErrCrash)
		case <-ctxDone:
		}
	}()

	br := bufio.NewReaderSize(stdout, 64<<10)
	const maxLine = 32 << 20
	for {
		line, err := readLine(br, maxLine)
		if len(line) > 0 {
			fmt.Fprintf(logf, "{\"at\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), jsonOrString(line))
			r.handle(ctx, spec, runNo, kind, line, st, stopWith)
		}
		if errors.Is(err, errLineTooLong) {
			stopWith("line_too_long", ErrCrash)
			_, _ = io.Copy(io.Discard, br)
			break
		}
		if err != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	rec.EndedAt = time.Now()
	if waitErr != nil {
		rec.Exit = waitErr.Error()
	} else {
		rec.Exit = "0"
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	rec.LocalStop = st.stop
	if st.init != nil {
		ok := st.stopClass != ErrConfig && st.stopClass != ErrMCPUnavailable
		rec.InitOK = &ok
		rec.SessionID = st.init.SessionID
	}
	if st.result != nil {
		rec.ResultJSON, _ = json.Marshal(map[string]any{"subtype": st.result.Subtype, "is_error": st.result.IsError, "terminal_reason": st.result.TerminalReason,
			"api_error_status": st.result.APIErrorStatus, "api_error": st.result.APIError, "errors": st.result.Errors, "num_turns": st.result.NumTurns,
			"session_id": st.result.SessionID})
		rec.NumTurns = st.result.NumTurns
		if rec.SessionID == "" {
			rec.SessionID = st.result.SessionID
		}
		if st.result.Usage != nil {
			rec.Usage = st.result.Usage.tokens()
		}
		mu := st.result.modelUsage()
		rec.ModelEnd = mu
		if spec.Usage != nil {
			spec.Usage.RunEnd(ctx, runNo, rec.Usage, diffUsage(mu, base))
		}
	}
	rec.ErrorClass = r.classify(st, rec.SessionID)
	return rec, st.result
}

// handle 处理一个事件（05 §4.2）。
func (r *Runner) handle(ctx context.Context, spec RunSpec, runNo int, kind string, line []byte, st *runState, stop func(string, ErrorClass)) {
	var e event
	if json.Unmarshal(line, &e) != nil {
		r.cfg.Log.Warn("无法解析的输出行", "module", "05", "att", spec.Att, "run", runNo)
		return
	}
	switch {
	case e.Type == "system" && e.Subtype == "init":
		st.mu.Lock()
		st.init = &e
		st.mu.Unlock()
		if c, why := r.initCheck(e, spec.Tools); c != ErrNone {
			r.cfg.Log.Error("启动检查不通过", "module", "05", "att", spec.Att, "reason", why)
			stop("init_check: "+why, c)
		}
	case e.Type == "assistant" && e.Message != nil:
		if e.Message.Model == "<synthetic>" {
			st.mu.Lock()
			st.synthetic = true
			st.mu.Unlock()
			return
		}
		if e.hasToolUse() {
			st.mu.Lock()
			st.toolUse = true
			st.mu.Unlock()
			if kind == "format_fix" {
				stop("tool_in_format_fix", ErrInvalidOutput) // 05 §5.4 第 3 步
			}
		}
		st.mu.Lock()
		dup := st.seen[e.Message.ID]
		st.seen[e.Message.ID] = true
		st.mu.Unlock()
		if dup || spec.Usage == nil {
			return
		}
		if err := spec.Usage.Request(ctx, runNo, e.Message.Model, e.Message.ID, e.Message.Usage.tokens()); err != nil {
			stop("over_budget", ErrOverBudget)
		}
	case e.Type == "system" && e.Subtype == "api_retry":
		if e.ErrorStatus != nil && *e.ErrorStatus == 401 || e.Error == "authentication_failed" {
			st.mu.Lock()
			st.authHint = true
			st.mu.Unlock()
		}
		if spec.Usage != nil {
			if err := spec.Usage.Retry(ctx, runNo); err != nil {
				stop("retry_reserve_failed", ErrOverBudget)
				return
			}
		}
		if e.ErrorStatus == nil && !r.checkProxy(ctx, true) {
			stop("proxy_unavailable", ErrProxyUnavailable)
		}
	case e.Type == "rate_limit_event":
		if e.RateLimitInfo != nil && e.RateLimitInfo.Status == "rejected" {
			st.mu.Lock()
			st.rejected = true
			st.mu.Unlock()
		}
		if spec.Usage != nil {
			spec.Usage.RateLimit(ctx, runNo, append(json.RawMessage(nil), line...))
		}
	case e.Type == "result":
		st.mu.Lock()
		st.result = &e
		st.mu.Unlock()
	}
}

// initCheck 是启动检查（05 §4.3）。
func (r *Runner) initCheck(e event, tools []string) (ErrorClass, string) {
	if e.APIKeySource != "none" {
		return ErrConfig, "apiKeySource=" + e.APIKeySource
	}
	if len(tools) > 0 {
		ok := false
		for _, s := range e.MCPServers {
			if s.Name == "bridge" && s.Status == "connected" {
				ok = true
			}
		}
		if !ok {
			return ErrMCPUnavailable, "bridge 未连接"
		}
	}
	want := make([]string, len(tools))
	for i, t := range tools {
		want[i] = "mcp__bridge__" + t
	}
	got := append([]string(nil), e.Tools...)
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(want, ",") != strings.Join(got, ",") {
		return ErrConfig, "工具列表不符：" + strings.Join(got, ",")
	}
	if !e.memoryEmpty() || e.AnalyticsDisabled == nil || !*e.AnalyticsDisabled {
		return ErrConfig, "自动记忆或统计上报没有关闭（T-35）"
	}
	return ErrNone, ""
}

// classify 判断一段运行是否成功，失败时给出类别（05 §6.1、§6.2）。成功时返回 ErrNone，result 文本待调用方校验。
func (r *Runner) classify(st *runState, sessionID string) ErrorClass {
	if st.stop != "" {
		return st.stopClass
	}
	res := st.result
	if res == nil {
		return ErrCrash
	}
	failed := res.IsError == nil || *res.IsError || res.TerminalReason != "completed" || st.synthetic || res.Result == nil
	if st.init == nil {
		failed = true
	}
	if res.SessionID == "" || (sessionID != "" && res.SessionID != sessionID) {
		failed = true
	}
	if !failed {
		return ErrNone
	}
	switch {
	case (res.APIErrorStatus != nil && *res.APIErrorStatus == 401) || st.authHint:
		return ErrAuth
	case st.rejected || (res.APIErrorStatus != nil && *res.APIErrorStatus == 429):
		return ErrRateLimited
	case containsAny(res.Errors, "No conversation found"):
		return ErrSessionLost
	case res.APIError == "max_output_tokens":
		return ErrOutputCap
	case strings.Contains(res.TerminalReason, "max_turns") || res.Subtype == "error_max_turns":
		return ErrMaxTurns
	}
	return ErrServer
}

func containsAny(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func diffUsage(end, base ModelUsage) ModelUsage {
	out := ModelUsage{}
	for m, t := range end {
		out[m] = t.Sub(base[m])
	}
	return out
}

var errLineTooLong = errors.New("输出行超过上限")

func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		buf = append(buf, chunk...)
		if len(buf) > max {
			return nil, errLineTooLong
		}
		if err != nil || !isPrefix {
			return buf, err
		}
	}
}

func jsonOrString(b []byte) string {
	if json.Valid(b) {
		return string(b)
	}
	q, _ := json.Marshal(string(b))
	return string(q)
}
