// Package claude 实现 Claude Code CLI 的模型驱动（05 §3–§4、§6）。
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

// Config 是 Claude Code CLI 驱动的固定配置。
type Config struct {
	ClaudeBin       string
	WorkDir         string // 每个空间一个固定的空目录（05 §3.1）
	ConfigDir       string // CLAUDE_CONFIG_DIR
	OAuthToken      string
	HTTPSProxy      string
	NoProxy         string
	MaxOutputTokens int
	InitTimeout     time.Duration
	KillGrace       time.Duration
	ExtraEnv        []string // 只用于测试（假 claude 的脚本路径）
	ProxyCheck      func(ctx context.Context) error
	Log             *slog.Logger
}

// Driver 运行 claude 子进程并解析其 stream-json 输出。
type Driver struct {
	cfg Config

	proxyMu sync.Mutex
	proxyAt time.Time
	proxyOK bool
}

var _ brain.Driver = (*Driver)(nil)

// New 创建 Claude 驱动。
func New(cfg Config) *Driver {
	if cfg.InitTimeout == 0 {
		cfg.InitTimeout = 30 * time.Second
	}
	if cfg.KillGrace == 0 {
		cfg.KillGrace = 5 * time.Second
	}
	if cfg.MaxOutputTokens == 0 {
		cfg.MaxOutputTokens = 4000
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Driver{cfg: cfg}
}

func (d *Driver) Name() string { return "claude" }

func (d *Driver) Capabilities() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          true,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: true,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: true,
	}
}

func (d *Driver) ReadyCheck() error {
	if d.cfg.ClaudeBin == "" {
		return errors.New("claude_bin 未配置")
	}
	if _, err := exec.LookPath(d.cfg.ClaudeBin); err != nil {
		return fmt.Errorf("找不到 claude 可执行文件 %q：%w", d.cfg.ClaudeBin, err)
	}
	if d.cfg.OAuthToken == "" {
		return errors.New("缺少 CLAUDE_CODE_OAUTH_TOKEN")
	}
	return nil
}

// CheckHealth 经代理请求 api.anthropic.com，5 秒内收到任何 HTTP 响应就算可达（05 §4.4）。不发送令牌。
func (d *Driver) CheckHealth(ctx context.Context) error {
	if d.cfg.ProxyCheck != nil {
		return d.cfg.ProxyCheck(ctx)
	}
	if d.cfg.HTTPSProxy == "" {
		return nil
	}
	u, err := url.Parse(d.cfg.HTTPSProxy)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/", nil)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// checkProxy 每次启动子进程之前检查代理，结果缓存 30 秒（05 §4.4）。
func (d *Driver) checkProxy(ctx context.Context, force bool) bool {
	if d.cfg.ProxyCheck == nil && d.cfg.HTTPSProxy == "" {
		return true
	}
	d.proxyMu.Lock()
	defer d.proxyMu.Unlock()
	if !force && !d.proxyAt.IsZero() && time.Since(d.proxyAt) < 30*time.Second {
		return d.proxyOK
	}
	d.proxyOK = d.CheckHealth(ctx) == nil
	d.proxyAt = time.Now()
	return d.proxyOK
}

type runState struct {
	mu        sync.Mutex
	init      *event
	result    *event
	stop      string           // 本地终止原因
	stopClass brain.ErrorClass // 本地终止对应的错误类别
	synthetic bool
	rejected  bool
	authHint  bool
}

func (s *runState) setStop(reason string, class brain.ErrorClass) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != "" {
		return false
	}
	s.stop, s.stopClass = reason, class
	return true
}

func (d *Driver) Invoke(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
	logPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stream.jsonl", req.RunNo))
	out := brain.InvokeResult{LogPath: logPath}
	fail := func(c brain.ErrorClass, stop string) brain.InvokeResult {
		out.ErrorClass, out.LocalStop = c, stop
		return out
	}

	if len(req.AllowedTools) > 0 {
		mcpPath := filepath.Join(req.AttemptDir, "mcp.json")
		if err := d.writeMCP(mcpPath, req); err != nil {
			return fail(brain.ErrConfig, "mcp_config: "+err.Error())
		}
		defer os.Remove(mcpPath)
	}

	// 代理检查在交付之前：代理不可达时，输入肯定没有交出
	if !d.checkProxy(ctx, false) {
		return fail(brain.ErrProxyUnavailable, "proxy_unavailable")
	}
	if req.BeforeDeliver != nil {
		if err := req.BeforeDeliver(ctx, req.RunNo); err != nil {
			return fail(brain.ErrDeliveryRecordFailed, "before_deliver: "+err.Error())
		}
	}
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(brain.ErrConfig, "log_open: "+err.Error())
	}
	defer logf.Close()

	workDir := req.WorkDir
	if workDir == "" {
		workDir = d.cfg.WorkDir
	}
	cfgDir := req.ConfigDir
	if cfgDir == "" {
		cfgDir = d.cfg.ConfigDir
	}

	cmd := exec.Command(d.cfg.ClaudeBin, d.args(req)...)
	cmd.Dir = workDir
	cmd.Env = d.env(cfgDir, req.MaxOutputTokens)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, _ := os.OpenFile(filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stderr", req.RunNo)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if stderr != nil {
		defer stderr.Close()
		cmd.Stderr = stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(brain.ErrSpawnFailed, "stdin_pipe: "+err.Error())
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(brain.ErrSpawnFailed, "stdout_pipe: "+err.Error())
	}
	if err := cmd.Start(); err != nil {
		return fail(brain.ErrSpawnFailed, "spawn: "+err.Error())
	}
	out.Delivered = true

	st := &runState{}
	kill := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		time.AfterFunc(d.cfg.KillGrace, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	}
	stopWith := func(reason string, class brain.ErrorClass) {
		if st.setStop(reason, class) {
			kill()
		}
	}

	// 提示词经 stdin 传入；写到一半出错时进程已经启动，按会话失效处理（03 §6.3）
	go func() {
		_, err := stdin.Write(req.Prompt)
		stdin.Close()
		if err != nil {
			stopWith("stdin: "+err.Error(), brain.ErrCrash)
		}
	}()

	deadline := time.Until(req.Deadline)
	if deadline <= 0 {
		deadline = time.Millisecond
	}
	dl := time.AfterFunc(deadline, func() { stopWith("deadline", brain.ErrTimeout) })
	defer dl.Stop()

	initTimer := time.AfterFunc(d.cfg.InitTimeout, func() {
		st.mu.Lock()
		got := st.init != nil || st.result != nil
		st.mu.Unlock()
		if got {
			return
		}
		if !d.checkProxy(context.Background(), true) {
			stopWith("init_timeout_proxy", brain.ErrProxyUnavailable)
		} else {
			stopWith("init_timeout", brain.ErrTimeout)
		}
	})
	defer initTimer.Stop()

	ctxDone := make(chan struct{})
	defer close(ctxDone)
	go func() {
		select {
		case <-ctx.Done():
			stopWith("cancelled", brain.ErrCrash)
		case <-ctxDone:
		}
	}()

	br := bufio.NewReaderSize(stdout, 64<<10)
	const maxLine = 32 << 20
	for {
		line, err := readLine(br, maxLine)
		if len(line) > 0 {
			fmt.Fprintf(logf, "{\"at\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), brain.SanitizeStreamEvent(line))
			d.handle(ctx, req, line, st, sink, stopWith)
		}
		if errors.Is(err, errLineTooLong) {
			stopWith("line_too_long", brain.ErrCrash)
			_, _ = io.Copy(io.Discard, br)
			break
		}
		if err != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		out.Exit = waitErr.Error()
	} else {
		out.Exit = "0"
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	out.LocalStop = st.stop
	if st.init != nil {
		ok := st.stopClass != brain.ErrConfig && st.stopClass != brain.ErrMCPUnavailable
		out.InitOK = &ok
		out.ExternalSessionID = st.init.SessionID
	}
	if st.result != nil {
		out.HasResult = true
		out.ResultJSON, _ = json.Marshal(map[string]any{
			"subtype": st.result.Subtype, "is_error": st.result.IsError, "terminal_reason": st.result.TerminalReason,
			"api_error_status": st.result.APIErrorStatus, "api_error": st.result.APIError, "errors": st.result.Errors,
			"num_turns": st.result.NumTurns, "session_id": st.result.SessionID,
		})
		out.NumTurns = st.result.NumTurns
		if out.ExternalSessionID == "" {
			out.ExternalSessionID = st.result.SessionID
		}
		if st.result.Result != nil {
			out.Text = *st.result.Result
		}
		if st.result.Usage != nil {
			out.Usage = st.result.Usage.tokens()
			// 只有收到真实 result.usage 且未中途被终止时，用量才完整可用（R2）
			out.UsageKnown = st.stop == ""
		}
		out.ModelUsageEnd = st.result.modelUsage()
	}
	out.ErrorClass = d.classify(st, out.ExternalSessionID)
	return out
}

func (d *Driver) writeMCP(path string, req brain.InvokeRequest) error {
	cfg := map[string]any{"mcpServers": map[string]any{"bridge": map[string]any{
		"type":    "http",
		"url":     req.MCPServerURL,
		"headers": map[string]string{"Authorization": "Bearer " + req.MCPBearerToken},
		"timeout": req.MCPTimeout.Milliseconds(),
	}}}
	b, _ := json.Marshal(cfg)
	return os.WriteFile(path, b, 0o600)
}

func (d *Driver) env(cfgDir string, maxOut int) []string {
	if maxOut == 0 {
		maxOut = d.cfg.MaxOutputTokens
	}
	e := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "TZ=Asia/Shanghai",
		"CLAUDE_CODE_OAUTH_TOKEN=" + d.cfg.OAuthToken,
		"CLAUDE_CONFIG_DIR=" + cfgDir,
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS=" + strconv.Itoa(maxOut),
	}
	if d.cfg.HTTPSProxy != "" {
		e = append(e, "HTTPS_PROXY="+d.cfg.HTTPSProxy, "NO_PROXY="+d.cfg.NoProxy)
	}
	return append(e, d.cfg.ExtraEnv...)
}

func (d *Driver) args(req brain.InvokeRequest) []string {
	a := []string{"-p", "--output-format", "stream-json", "--verbose",
		"--model", req.Model,
		"--system-prompt-file", filepath.Join(req.AttemptDir, "system.md"),
		"--tools", "",
		"--setting-sources", "project",
		"--permission-mode", "dontAsk",
		"--max-turns", strconv.Itoa(req.MaxTurns)}
	if len(req.AllowedTools) > 0 {
		a = append(a, "--strict-mcp-config", "--mcp-config", filepath.Join(req.AttemptDir, "mcp.json"), "--allowedTools", "mcp__bridge__*")
	} else {
		a = append(a, "--strict-mcp-config")
	}
	if req.ExternalSessionID != "" {
		a = append(a, "--resume", req.ExternalSessionID)
	}
	if req.NoPersist {
		a = append(a, "--no-session-persistence")
	}
	return a
}

func (d *Driver) handle(ctx context.Context, req brain.InvokeRequest, line []byte, st *runState, sink brain.InvokeSink, stop func(string, brain.ErrorClass)) {
	var e event
	if json.Unmarshal(line, &e) != nil {
		d.cfg.Log.Warn("无法解析的输出行", "module", "05", "run", req.RunNo)
		return
	}
	switch {
	case e.Type == "system" && e.Subtype == "init":
		st.mu.Lock()
		st.init = &e
		st.mu.Unlock()
		if c, why := d.initCheck(e, req.AllowedTools); c != brain.ErrNone {
			d.cfg.Log.Error("启动检查不通过", "module", "05", "reason", why)
			stop("init_check: "+why, c)
			return
		}
		if sink != nil {
			sink.OnSessionInit(e.SessionID)
		}
	case e.Type == "assistant" && e.Message != nil:
		if e.Message.Model == "<synthetic>" {
			st.mu.Lock()
			st.synthetic = true
			st.mu.Unlock()
			return
		}
		if e.hasToolUse() && sink != nil {
			sink.OnToolUse()
			if req.Kind == "format_fix" {
				stop("tool_in_format_fix", brain.ErrInvalidOutput)
				return
			}
		}
		if sink != nil {
			if err := sink.OnRequestUsage(e.Message.Model, e.Message.ID, e.Message.Usage.tokens()); err != nil {
				stop("over_budget", brain.ErrOverBudget)
			}
		}
	case e.Type == "system" && e.Subtype == "api_retry":
		if (e.ErrorStatus != nil && *e.ErrorStatus == 401) || e.Error == "authentication_failed" {
			st.mu.Lock()
			st.authHint = true
			st.mu.Unlock()
		}
		if sink != nil {
			if err := sink.OnRetry(); err != nil {
				stop("retry_reserve_failed", brain.ErrOverBudget)
				return
			}
		}
		if e.ErrorStatus == nil && !d.checkProxy(ctx, true) {
			stop("proxy_unavailable", brain.ErrProxyUnavailable)
		}
	case e.Type == "rate_limit_event":
		if e.RateLimitInfo != nil && e.RateLimitInfo.Status == "rejected" {
			st.mu.Lock()
			st.rejected = true
			st.mu.Unlock()
		}
		if sink != nil {
			sink.OnRateLimit(e.rateLimitReport(line))
		}
	case e.Type == "result":
		st.mu.Lock()
		st.result = &e
		st.mu.Unlock()
	}
}

func (d *Driver) initCheck(e event, tools []string) (brain.ErrorClass, string) {
	if e.APIKeySource != "none" {
		return brain.ErrConfig, "apiKeySource=" + e.APIKeySource
	}
	if len(tools) > 0 {
		ok := false
		for _, s := range e.MCPServers {
			if s.Name == "bridge" && s.Status == "connected" {
				ok = true
			}
		}
		if !ok {
			return brain.ErrMCPUnavailable, "bridge 未连接"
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
		return brain.ErrConfig, "工具列表不符：" + strings.Join(got, ",")
	}
	if !e.memoryEmpty() || e.AnalyticsDisabled == nil || !*e.AnalyticsDisabled {
		return brain.ErrConfig, "自动记忆或统计上报没有关闭（T-35）"
	}
	return brain.ErrNone, ""
}

func (d *Driver) classify(st *runState, sessionID string) brain.ErrorClass {
	if st.stop != "" {
		return st.stopClass
	}
	res := st.result
	if res == nil {
		return brain.ErrCrash
	}
	failed := res.IsError == nil || *res.IsError || res.TerminalReason != "completed" || st.synthetic || res.Result == nil
	if st.init == nil {
		failed = true
	}
	if res.SessionID == "" || (sessionID != "" && res.SessionID != sessionID) {
		failed = true
	}
	if !failed {
		return brain.ErrNone
	}
	switch {
	case (res.APIErrorStatus != nil && *res.APIErrorStatus == 401) || st.authHint:
		return brain.ErrAuth
	case st.rejected || (res.APIErrorStatus != nil && *res.APIErrorStatus == 429):
		return brain.ErrRateLimited
	case containsAny(res.Errors, "No conversation found"):
		return brain.ErrSessionLost
	case res.APIError == "max_output_tokens":
		return brain.ErrOutputCap
	case strings.Contains(res.TerminalReason, "max_turns") || res.Subtype == "error_max_turns":
		return brain.ErrMaxTurns
	}
	return brain.ErrServer
}

func containsAny(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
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
