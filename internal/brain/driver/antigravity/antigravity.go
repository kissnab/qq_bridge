// Package antigravity 实现 Antigravity CLI（agy）的模型驱动。
package antigravity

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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

// Config 是 Antigravity CLI（agy）驱动的固定配置。
type Config struct {
	Bin         string
	AuthHome    string // 独立 HOME 目录（存放 ~/.gemini/antigravity-cli 凭证与会话）
	AuthMode    string // "oauth"（默认）| "api_key"
	APIKey      string // AuthMode == "api_key" 时传入 GEMINI_API_KEY
	ProbeURL    string // CheckHealth 探测地址，默认 https://antigravity.google/
	HTTPSProxy  string
	NoProxy     string
	InitTimeout time.Duration
	KillGrace   time.Duration
	MaxWorkers  int           // 常驻进程池上限，默认 4
	IdleTTL     time.Duration // 常驻进程空闲回收时间，默认 10m
	DisablePool bool          // 禁用常驻池（仅测试或排障用）
	ExtraEnv    []string      // 仅用于测试
	ProxyCheck  func(ctx context.Context) error
	Log         *slog.Logger
}

// Driver 运行 agy 子进程并解析其 stream-json 输出。
// 常规持久聊天默认复用按会话常驻进程池，/check、回放与显式 NoPersist 走单次拉起。
type Driver struct {
	cfg  Config
	pool *workerPool

	proxyMu sync.Mutex
	proxyAt time.Time
	proxyOK bool
}

var (
	_ brain.Driver = (*Driver)(nil)
	_ io.Closer    = (*Driver)(nil)
)

// New 创建 Antigravity 驱动。
func New(cfg Config) *Driver {
	if cfg.Bin == "" {
		cfg.Bin = "agy"
	}
	if cfg.AuthMode == "" {
		cfg.AuthMode = "oauth"
	}
	if cfg.ProbeURL == "" {
		cfg.ProbeURL = "https://antigravity.google/"
	}
	if cfg.InitTimeout == 0 {
		cfg.InitTimeout = 30 * time.Second
	}
	if cfg.KillGrace == 0 {
		cfg.KillGrace = 5 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Driver{
		cfg:  cfg,
		pool: newWorkerPool(cfg.MaxWorkers, cfg.IdleTTL),
	}
}

// Close 回收全部常驻 agy 子进程与本地 MCP 代理。
func (d *Driver) Close() error {
	if d.pool != nil {
		d.pool.closeAll()
	}
	return nil
}

// PoolSize 返回当前常驻进程池中的 worker 数量（含忙/空闲）。
func (d *Driver) PoolSize() int {
	if d.pool == nil {
		return 0
	}
	return d.pool.size()
}

func (d *Driver) Name() string { return "antigravity" }

func (d *Driver) Capabilities() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          true,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: false,
		SupportsHardOutCap:      false,
		SupportsRateLimitWindow: false,
	}
}

func (d *Driver) ReadyCheck() error {
	if d.cfg.Bin == "" {
		return errors.New("antigravity.bin 未配置")
	}
	if _, err := exec.LookPath(d.cfg.Bin); err != nil {
		return fmt.Errorf("找不到 agy 可执行文件 %q：%w", d.cfg.Bin, err)
	}
	if d.cfg.AuthMode == "api_key" && d.cfg.APIKey == "" {
		return errors.New("antigravity auth_mode=api_key 但缺少 GEMINI_API_KEY")
	}
	return nil
}

// CheckHealth 经代理请求 ProbeURL，5 秒内收到任何 HTTP 响应就算可达。不发送凭证。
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.cfg.ProbeURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (d *Driver) hasProxyCheck() bool {
	return d.cfg.ProxyCheck != nil || d.cfg.HTTPSProxy != ""
}

func (d *Driver) checkProxy(ctx context.Context, force bool) bool {
	if !d.hasProxyCheck() {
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
	mu             sync.Mutex
	init           *initPayload
	anyEvent       bool
	conversationID string
	result         *resultPayload
	textBuf        strings.Builder
	doneSteps      map[int]*usageBlock // 本轮已完成模型步（agent_response + DONE）按 step_index 去重
	agentSteps     map[int]bool        // 本轮出现过的模型步（agent_response）按 step_index 去重
	toolBatches    int                 // 本轮独立工具调用轮次（同一步并行工具合并计 1 次）
	lastWasTool    bool
	stop           string
	stopClass      brain.ErrorClass
}

func newRunState(convID string) *runState {
	return &runState{
		conversationID: convID,
		doneSteps:      map[int]*usageBlock{},
		agentSteps:     map[int]bool{},
	}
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

func (s *runState) hasStop() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stop != ""
}

func (s *runState) hasResult() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result != nil
}

func (s *runState) markActivity() {
	s.mu.Lock()
	s.anyEvent = true
	s.mu.Unlock()
}

func (s *runState) hasActivity() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.anyEvent || s.init != nil || s.result != nil
}

func (s *runState) sumStepsLocked() (sum brain.Tokens, doneCount, withUsage int) {
	for _, u := range s.doneSteps {
		doneCount++
		if u != nil {
			withUsage++
			t := u.tokens()
			sum.Input += t.Input
			sum.CacheWrite += t.CacheWrite
			sum.CacheRead += t.CacheRead
			sum.Output += t.Output
		}
	}
	return sum, doneCount, withUsage
}

func (d *Driver) Invoke(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
	logPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stream.jsonl", req.RunNo))
	out := brain.InvokeResult{LogPath: logPath}
	fail := func(c brain.ErrorClass, stop string) brain.InvokeResult {
		out.ErrorClass, out.LocalStop = c, stop
		return out
	}

	if !d.checkProxy(ctx, false) {
		return fail(brain.ErrProxyUnavailable, "proxy_unavailable")
	}

	authHome := req.ConfigDir
	if authHome == "" {
		authHome = d.cfg.AuthHome
	}
	if authHome != "" {
		if err := os.MkdirAll(authHome, 0o700); err != nil {
			return fail(brain.ErrConfig, "auth_home: "+err.Error())
		}
		if req.ConfigDir != "" && d.cfg.AuthHome != "" && filepath.Clean(req.ConfigDir) != filepath.Clean(d.cfg.AuthHome) {
			if err := PrepareIsolatedAuthHome(d.cfg.AuthHome, req.ConfigDir); err != nil {
				return fail(brain.ErrConfig, "isolated_auth_home: "+err.Error())
			}
		}
	}

	if req.Kind == "media_analysis" {
		req.NoPersist = true
		req.AllowedTools = nil
		req.MCPServerURL, req.MCPBearerToken, req.ExternalSessionID = "", "", ""
	}
	stagedFiles, promptBytes, inlineAllowed := stageInlineImages(authHome, req)
	if len(stagedFiles) > 0 {
		defer func() {
			for _, p := range stagedFiles {
				_ = os.Remove(p)
			}
		}()
	}
	if req.Kind == "media_analysis" && len(stagedFiles) == 0 {
		return fail(brain.ErrConfig, "media staging failed")
	}
	inputLine, err := marshalUserInput(promptBytes)
	if err != nil {
		return fail(brain.ErrConfig, "marshal_input: "+err.Error())
	}

	usePersistent := !d.cfg.DisablePool && !req.NoPersist && req.ConfigDir == "" && req.WorkDir == ""
	if usePersistent {
		return d.invokePersistent(ctx, req, sink, authHome, inputLine, inlineAllowed, logPath)
	}
	return d.invokeOneShot(ctx, req, sink, authHome, inputLine, inlineAllowed, logPath)
}

func (d *Driver) invokePersistent(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink, authHome string, inputLine []byte, inlineAllowed map[string]bool, logPath string) brain.InvokeResult {
	out := brain.InvokeResult{LogPath: logPath}
	fail := func(c brain.ErrorClass, stop string) brain.InvokeResult {
		out.ErrorClass, out.LocalStop = c, stop
		return out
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

	promptHash := hashBytes(req.SystemPrompt)
	w := d.pool.acquire(req, authHome, promptHash)
	reused := w != nil

	spawnFresh := func() (*agyWorker, error) {
		nw, err := d.spawnWorker(req, authHome, promptHash)
		if err != nil {
			return nil, err
		}
		if !d.pool.registerActive(nw) {
			nw.close()
			return nil, errors.New("driver closed")
		}
		return nw, nil
	}

	if w == nil {
		w, err = spawnFresh()
		if err != nil {
			return fail(brain.ErrSpawnFailed, err.Error())
		}
	}

	// 启动本轮前配置本地 MCP 令牌轮换代理，轮次结束立即清空。
	setupProxy := func(wk *agyWorker) {
		if wk.proxy != nil {
			allowMCP := req.Kind != "format_fix" && req.MaxTurns != 1 && len(req.AllowedTools) > 0 && req.MCPServerURL != ""
			wk.proxy.Set(req.MCPServerURL, req.MCPBearerToken, allowMCP, req.MCPTimeout)
		}
	}
	clearProxy := func(wk *agyWorker) {
		if wk != nil && wk.proxy != nil {
			wk.proxy.Clear()
		}
	}

	st := newRunState(w.sessionID)
	deadline := time.Until(req.Deadline)
	if deadline <= 0 {
		deadline = time.Millisecond
	}
	dlTimer := time.NewTimer(deadline)
	defer dlTimer.Stop()

	initTimer := time.NewTimer(d.cfg.InitTimeout)
	defer initTimer.Stop()
	initCh := initTimer.C

	makeStop := func(wk *agyWorker) func(string, brain.ErrorClass) {
		return func(reason string, class brain.ErrorClass) {
			if st.setStop(reason, class) {
				wk.killProcess()
			}
		}
	}
	writeInput := func(wk *agyWorker, stopFn func(string, brain.ErrorClass)) (error, bool) {
		doneCh := make(chan error, 1)
		go func() {
			_, err := wk.stdin.Write(inputLine)
			doneCh <- err
		}()
		select {
		case err := <-doneCh:
			return err, false
		case <-ctx.Done():
			stopFn("cancelled", brain.ErrCrash)
			return nil, true
		case <-dlTimer.C:
			stopFn("deadline", brain.ErrTimeout)
			return nil, true
		case <-initCh:
			initCh = nil
			if !d.checkProxy(context.Background(), true) {
				stopFn("init_timeout_proxy", brain.ErrProxyUnavailable)
			} else {
				stopFn("init_timeout", brain.ErrTimeout)
			}
			return nil, true
		}
	}

	stderrOff := w.stderrSize()
	setupProxy(w)
	stopWith := makeStop(w)
	werr, writeStopped := writeInput(w, stopWith)
	if werr != nil && !writeStopped && reused {
		// 空闲常驻进程在复用前刚好退出，透明重建一个新常驻进程续接会话。
		clearProxy(w)
		d.pool.release(w, false)
		reused = false
		w, err = spawnFresh()
		if err != nil {
			return fail(brain.ErrSpawnFailed, err.Error())
		}
		stderrOff = w.stderrSize()
		setupProxy(w)
		stopWith = makeStop(w)
		werr, writeStopped = writeInput(w, stopWith)
	}
	defer func() { clearProxy(w) }()

	out.Delivered = true
	isResumed := req.ExternalSessionID != "" || w.turns > 0
	alreadyInit := reused && w.turns > 0

	if werr != nil && !writeStopped {
		stopWith("stdin: "+werr.Error(), brain.ErrCrash)
	}

	if !st.hasStop() {
	turnLoop:
		for {
			select {
			case <-ctx.Done():
				stopWith("cancelled", brain.ErrCrash)
				break turnLoop
			case <-dlTimer.C:
				stopWith("deadline", brain.ErrTimeout)
				break turnLoop
			case <-initCh:
				initCh = nil
				if !st.hasActivity() {
					if !d.checkProxy(context.Background(), true) {
						stopWith("init_timeout_proxy", brain.ErrProxyUnavailable)
					} else {
						stopWith("init_timeout", brain.ErrTimeout)
					}
					break turnLoop
				}
			case ev, ok := <-w.lines:
				if !ok {
					break turnLoop
				}
				if ev.err != nil {
					stopWith("line_too_long", brain.ErrCrash)
					break turnLoop
				}
				st.markActivity()
				fmt.Fprintf(logf, "{\"at\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), brain.SanitizeStreamEvent(ev.data))
				d.handle(req, authHome, inlineAllowed, ev.data, st, sink, stopWith)
				if st.hasStop() || st.hasResult() {
					break turnLoop
				}
			}
		}
	}

	// 若未正常收到 SUCCESS 终态，立即终止进程并排干输出，杜绝脏状态复用。
	reusable := false
	st.mu.Lock()
	if st.stop == "" && st.result != nil && st.result.Status == "SUCCESS" && w.isAlive() {
		reusable = true
	}
	st.mu.Unlock()

	if !reusable {
		w.killProcess()
		for ev := range w.lines {
			if ev.err == nil && len(ev.data) > 0 {
				fmt.Fprintf(logf, "{\"at\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), brain.SanitizeStreamEvent(ev.data))
				d.handle(req, authHome, inlineAllowed, ev.data, st, sink, stopWith)
			}
		}
		<-w.done
	}

	stderrText := w.readStderrFrom(stderrOff)
	if stderrText != "" {
		stderrPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stderr", req.RunNo))
		_ = os.WriteFile(stderrPath, []byte(stderrText), 0o600)
	}
	out.Exit = w.exitString()
	d.finalizeResult(ctx, &out, st, stderrText, isResumed, alreadyInit)

	if reusable && out.ErrorClass == brain.ErrNone && out.ExternalSessionID != "" {
		w.sessionID = out.ExternalSessionID
		w.turns++
		clearProxy(w)
		d.pool.release(w, true)
	} else {
		clearProxy(w)
		d.pool.release(w, false)
	}
	return out
}

func (d *Driver) invokeOneShot(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink, authHome string, inputLine []byte, inlineAllowed map[string]bool, logPath string) brain.InvokeResult {
	out := brain.InvokeResult{LogPath: logPath}
	fail := func(c brain.ErrorClass, stop string) brain.InvokeResult {
		out.ErrorClass, out.LocalStop = c, stop
		return out
	}

	// 每个尝试目录（或回放指定的隔离 WorkDir）作为独立工作区：
	// .agents/agents/qq/agent.md 剥离内置工具并注入系统提示词，
	// .agents/mcp_config.json 注入本次网关，agy-settings.json 经 --settings 传入本次权限白名单。
	workDir := req.WorkDir
	if workDir == "" {
		workDir = req.AttemptDir
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return fail(brain.ErrConfig, "work_dir: "+err.Error())
	}
	allowVisionRead := allowInlineRead(req)
	if err := writeAgent(workDir, req.SystemPrompt, allowVisionRead, allowVisionRead && req.Kind != "media_analysis"); err != nil {
		return fail(brain.ErrConfig, "agent_file: "+err.Error())
	}

	settingsPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.agy-settings.json", req.RunNo))
	if err := d.writeSettings(settingsPath, authHome, req, inlineAllowed); err != nil {
		return fail(brain.ErrConfig, "agy_settings: "+err.Error())
	}
	defer os.Remove(settingsPath)

	if req.Kind != "format_fix" && req.MaxTurns != 1 && len(req.AllowedTools) > 0 && req.MCPServerURL != "" {
		agentsDir := filepath.Join(workDir, ".agents")
		if err := os.MkdirAll(agentsDir, 0o700); err != nil {
			return fail(brain.ErrConfig, "mcp_dir: "+err.Error())
		}
		mcpPath := filepath.Join(agentsDir, "mcp_config.json")
		if err := d.writeMCP(mcpPath, req); err != nil {
			return fail(brain.ErrConfig, "mcp_config: "+err.Error())
		}
		defer os.Remove(mcpPath)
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

	cmd := exec.Command(d.cfg.Bin, d.args(req, authHome, settingsPath)...)
	cmd.Dir = workDir
	cmd.Env = d.env(authHome)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderrPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stderr", req.RunNo))
	stderr, _ := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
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

	st := newRunState(req.ExternalSessionID)
	kill := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		time.AfterFunc(d.cfg.KillGrace, func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	}
	stopWith := func(reason string, class brain.ErrorClass) {
		if st.setStop(reason, class) {
			kill()
		}
	}

	go func() {
		_, werr := stdin.Write(inputLine)
		stdin.Close()
		if werr != nil {
			stopWith("stdin: "+werr.Error(), brain.ErrCrash)
		}
	}()

	deadline := time.Until(req.Deadline)
	if deadline <= 0 {
		deadline = time.Millisecond
	}
	dl := time.AfterFunc(deadline, func() { stopWith("deadline", brain.ErrTimeout) })
	defer dl.Stop()

	initTimer := time.AfterFunc(d.cfg.InitTimeout, func() {
		if st.hasActivity() {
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
		line, rerr := readLine(br, maxLine)
		if len(line) > 0 {
			st.markActivity()
			fmt.Fprintf(logf, "{\"at\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), brain.SanitizeStreamEvent(line))
			d.handle(req, authHome, inlineAllowed, line, st, sink, stopWith)
		}
		if errors.Is(rerr, errLineTooLong) {
			stopWith("line_too_long", brain.ErrCrash)
			_, _ = io.Copy(io.Discard, br)
			break
		}
		if rerr != nil {
			break
		}
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		out.Exit = waitErr.Error()
	} else {
		out.Exit = "0"
	}

	stderrText := ""
	if b, err := os.ReadFile(stderrPath); err == nil && len(b) > 0 {
		stderrText = string(b)
	}

	d.finalizeResult(ctx, &out, st, stderrText, req.ExternalSessionID != "", false)
	return out
}

func (d *Driver) finalizeResult(ctx context.Context, out *brain.InvokeResult, st *runState, stderrText string, isResumed, alreadyInit bool) {
	st.mu.Lock()
	defer st.mu.Unlock()

	out.LocalStop = st.stop
	if st.init != nil || alreadyInit {
		ok := st.stopClass != brain.ErrConfig && st.stopClass != brain.ErrMCPUnavailable
		out.InitOK = &ok
	}
	out.ExternalSessionID = st.conversationID
	if st.result != nil {
		out.HasResult = true
		out.ResultJSON, _ = json.Marshal(map[string]any{
			"status":          st.result.Status,
			"error":           st.result.Error,
			"num_turns":       st.result.NumTurns,
			"conversation_id": st.result.ConversationID,
		})
		out.NumTurns = st.result.NumTurns
		if st.result.ConversationID != "" {
			out.ExternalSessionID = st.result.ConversationID
		}
		out.Text = st.result.Response
		if out.Text == "" && st.textBuf.Len() > 0 {
			out.Text = st.textBuf.String()
		}
	} else {
		turns := len(st.agentSteps)
		if st.toolBatches > turns {
			turns = st.toolBatches
		}
		out.NumTurns = turns
	}
	out.ErrorClass = d.classify(ctx, st, stderrText)

	// 用量与完整度判定（R1 / API-05 / §8.1）：
	// - 仅当收到正常终态 SUCCESS 且无本地中止/错误时，用量才可能标记为 Known；
	// - 中途断流或异常退出即便收到了部分 step_update(DONE).usage，也只记录部分增量作审计，
	//   保持 UsageKnown=false 由账本按预留保守结算；
	// - 续接轮 / 常驻第 2 轮起，result.usage 为整场累计值，严禁回退使用，必须全部模型步均含 step_update.usage。
	stepSum, llmStepsDone, llmStepsWithUsage := st.sumStepsLocked()
	if llmStepsWithUsage > 0 {
		out.Usage = stepSum
	}
	hasTerminalSuccess := st.result != nil && st.result.Status == "SUCCESS" && st.stop == "" && out.ErrorClass == brain.ErrNone
	if !hasTerminalSuccess {
		if !isResumed && llmStepsWithUsage == 0 && st.result != nil && st.result.Usage != nil {
			out.Usage = st.result.Usage.tokens()
		}
		out.UsageKnown = false
		return
	}

	if isResumed {
		out.Usage = stepSum
		out.UsageKnown = llmStepsWithUsage > 0 && llmStepsWithUsage == llmStepsDone
		return
	}

	// 新会话首轮：优先使用全部完整 step_update(DONE).usage 之和；
	// 仅当未产生任何 step_update.usage 时回退取 result.usage。
	if llmStepsWithUsage > 0 {
		out.Usage = stepSum
		out.UsageKnown = llmStepsWithUsage == llmStepsDone
		return
	}
	if st.result.Usage != nil {
		out.Usage = st.result.Usage.tokens()
		out.UsageKnown = true
		return
	}
	out.UsageKnown = false
}

func hasViewImageTool(tools []string) bool {
	for _, t := range tools {
		if t == "view_image" || t == "mcp__bridge__view_image" {
			return true
		}
	}
	return false
}

func allowInlineRead(req brain.InvokeRequest) bool {
	if req.Kind == "media_analysis" {
		return len(req.InlineImages) > 0
	}
	return req.Kind != "format_fix" && hasViewImageTool(normalizeTools(req.AllowedTools))
}

func (d *Driver) writeSettings(path, authHome string, req brain.InvokeRequest, staged ...map[string]bool) error {
	if req.Kind == "media_analysis" {
		var paths []string
		for _, files := range staged {
			for p, ok := range files {
				if ok {
					paths = append(paths, p)
				}
			}
		}
		return d.writeSettingsForTools(path, authHome, nil, paths...)
	}
	var tools []string
	if req.Kind != "format_fix" {
		tools = normalizeTools(req.AllowedTools)
	}
	return d.writeSettingsForTools(path, authHome, tools)
}

func (d *Driver) writeSettingsForTools(path, authHome string, tools []string, mediaPaths ...string) error {
	deny := []string{
		"command(*)",
		"write_file(*)",
		"read_url(*)",
		"execute_url(*)",
		"download_url(*)",
	}
	// agy 1.5.25 会把 MCP view_image 返回的 ImageContent offload 到
	// <authHome>/.gemini/antigravity-cli/brain/<conv>/.system_generated/steps/<n>/media_*.jpg，
	// 仅在启用 view_image 时为该路径放行 read_file，同时用显式 deny 封死系统与业务敏感目录，
	// 并在 handle() 中做实时路径白名单校验（双重防护）。纯文本模式仍维持全局 read_file(*) 禁令。
	if hasViewImageTool(tools) || len(mediaPaths) > 0 {
		deny = append(deny, sensitiveReadDenyRules(authHome)...)
	} else {
		deny = append(deny, "read_file(*)")
	}
	perms := map[string]any{"deny": deny}
	var allow []string
	if len(tools) > 0 {
		allow = make([]string, 0, len(tools)+1)
		for _, t := range tools {
			allow = append(allow, "mcp(bridge/"+t+")")
		}
		if hasViewImageTool(tools) {
			if root := inlineMediaRoot(authHome); root != "" {
				allow = append(allow, "read_file("+root+"/*)")
			}
		}
		perms["allow"] = allow
	} else {
		perms["deny"] = append(deny, "mcp(*)")
		if len(mediaPaths) > 0 {
			for _, p := range mediaPaths {
				allow = append(allow, "read_file("+p+")")
			}
			perms["allow"] = allow
		}
	}
	cfg := map[string]any{
		"toolPermission":          "request-review",
		"enableTerminalSandbox":   false,
		"allowNonWorkspaceAccess": false,
		"disableSlashCommands":    true,
		"showTips":                false,
		"showFeedbackSurvey":      false,
		"notifications":           false,
		"permissions":             perms,
	}
	if d.cfg.AuthMode == "api_key" {
		cfg["modelProvider"] = "gemini"
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func sensitiveReadDenyRules(authHome string) []string {
	dirs := []string{
		"/etc", "/proc", "/sys", "/root", "/home", "/var", "/usr", "/opt", "/bin", "/sbin", "/lib", "/dev", "/boot", "/tmp",
		"/srv/identity", "/srv/relations", "/srv/data/wakes", "/srv/data/media", "/srv/data/claude", "/srv/data/run", "/srv/data/ws",
	}
	files := []string{
		"/srv/config.toml", "/srv/.env", "/srv/data/status.json",
		"/srv/data/agent.db", "/srv/data/agent.db-wal", "/srv/data/agent.db-shm",
	}
	home := strings.TrimSpace(authHome)
	if home == "" {
		home = strings.TrimSpace(os.Getenv("HOME"))
	}
	if home != "" {
		home = filepath.Clean(home)
		dirs = append(dirs,
			filepath.Join(home, ".config"),
			filepath.Join(home, ".cache"),
			filepath.Join(home, ".local"),
			filepath.Join(home, ".gemini", "antigravity-cli", "conversations"),
		)
		files = append(files,
			filepath.Join(home, ".gemini", "antigravity-cli", "settings.json"),
			filepath.Join(home, ".gemini", "antigravity-cli", "mcp_config.json"),
			filepath.Join(home, ".gemini", "antigravity-cli", "oauth*"),
			filepath.Join(home, ".gemini", "antigravity-cli", "credentials*"),
		)
	}
	rules := make([]string, 0, len(dirs)*2+len(files))
	for _, dir := range dirs {
		rules = append(rules, "read_file("+dir+")", "read_file("+dir+"/*)")
	}
	for _, f := range files {
		rules = append(rules, "read_file("+f+")")
	}
	return rules
}

// isAllowedOffloadMediaPath 严格校验 agy 读文件目标是否仅限于：
// 1. MCP 卸载的临时图片文件：<authHome>/.gemini/antigravity-cli/brain/<conv_id>/.system_generated/steps/<digits>/media_<name>.<img_ext>
// 2. agy 自动生成的 bridge MCP 工具 schema：<authHome>/.gemini/antigravity-cli/mcp/bridge/<tool>.json
func isAllowedOffloadMediaPath(authHome, target string) bool {
	if target == "" || !filepath.IsAbs(target) {
		return false
	}
	if filepath.Clean(target) != target {
		return false
	}
	home := strings.TrimSpace(authHome)
	if home == "" {
		home = strings.TrimSpace(os.Getenv("HOME"))
	}
	if home == "" {
		return false
	}
	cliRoot := filepath.Join(filepath.Clean(home), ".gemini", "antigravity-cli")

	// 允许读取 agy 自身生成的 bridge MCP 工具 schema（如 view_image.json / history_search.json）
	mcpBridgeRoot := filepath.Join(cliRoot, "mcp", "bridge") + string(filepath.Separator)
	if strings.HasPrefix(target, mcpBridgeRoot) {
		file := strings.TrimPrefix(target, mcpBridgeRoot)
		return file != "" && !strings.Contains(file, string(filepath.Separator)) && strings.HasSuffix(strings.ToLower(file), ".json")
	}

	brainRoot := filepath.Join(cliRoot, "brain") + string(filepath.Separator)
	if !strings.HasPrefix(target, brainRoot) {
		return false
	}
	rel := strings.TrimPrefix(target, brainRoot)
	parts := strings.Split(rel, string(filepath.Separator))
	// 精确 5 段：<conv_id> / .system_generated / steps / <step_num> / media_<name>.<ext>
	if len(parts) != 5 {
		return false
	}
	if parts[0] == "" || parts[0] == "." || parts[0] == ".." {
		return false
	}
	if parts[1] != ".system_generated" || parts[2] != "steps" {
		return false
	}
	if parts[3] == "" {
		return false
	}
	for _, r := range parts[3] {
		if r < '0' || r > '9' {
			return false
		}
	}
	file := parts[4]
	if !strings.HasPrefix(file, "media_") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(file))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif":
		return true
	default:
		return false
	}
}

func extractReadFilePath(info *toolInfoPayload) string {
	if info == nil || len(info.Parameters) == 0 {
		return ""
	}
	for _, k := range []string{"Path", "path", "AbsolutePath", "file_path"} {
		if v, ok := info.Parameters[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (d *Driver) writeMCP(path string, req brain.InvokeRequest) error {
	return writeMCPConfig(path, req.MCPServerURL, req.MCPBearerToken, req.MCPTimeout)
}

func (d *Driver) env(authHome string) []string {
	home := authHome
	if home == "" {
		home = os.Getenv("HOME")
	}
	e := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TZ=Asia/Shanghai",
	}
	if d.cfg.HTTPSProxy != "" {
		e = append(e, "HTTPS_PROXY="+d.cfg.HTTPSProxy, "HTTP_PROXY="+d.cfg.HTTPSProxy, "NO_PROXY="+d.cfg.NoProxy)
	}
	if d.cfg.AuthMode == "api_key" && d.cfg.APIKey != "" {
		e = append(e, "GEMINI_API_KEY="+d.cfg.APIKey)
	}
	return append(e, d.cfg.ExtraEnv...)
}

func inlineMediaRoot(authHome string) string {
	home := strings.TrimSpace(authHome)
	if home == "" {
		home = strings.TrimSpace(os.Getenv("HOME"))
	}
	if home == "" {
		return ""
	}
	// 放在 .gemini 之外，避免命中 agy 针对 ~/.gemini/antigravity-cli 的硬编码系统保护边界。
	return filepath.Join(filepath.Clean(home), "inline_media")
}

func inlineImageExt(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "video/mp4":
		return ".mp4"
	case "audio/mpeg":
		return ".mp3"
	case "audio/ogg":
		return ".ogg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".jpg"
	}
}

// stageInlineImages 把已通过可见性校验的本轮压缩图落盘到独立单层临时文件，供 agy 首轮直接调用 view_file，
// 省去 MCP view_image 往返与 offload 落盘，将看图从 3 跳降为 2 跳（支持多图并行查看）。
func stageInlineImages(authHome string, req brain.InvokeRequest) ([]string, []byte, map[string]bool) {
	if len(req.InlineImages) == 0 || !allowInlineRead(req) {
		return nil, req.Prompt, nil
	}
	root := inlineMediaRoot(authHome)
	if root == "" {
		return nil, req.Prompt, nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, req.Prompt, nil
	}
	allowed := make(map[string]bool, len(req.InlineImages))
	var staged []string
	var lines []string
	cleanup := func() {
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}
	for i, im := range req.InlineImages {
		if len(im.Data) == 0 {
			continue
		}
		f, err := os.CreateTemp(root, fmt.Sprintf("media_%d_*%s", i, inlineImageExt(im.MIME)))
		if err != nil {
			cleanup()
			return nil, req.Prompt, nil
		}
		p := filepath.Clean(f.Name())
		_, werr := f.Write(im.Data)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			_ = os.Remove(p)
			cleanup()
			return nil, req.Prompt, nil
		}
		staged = append(staged, p)
		allowed[p] = true
		ref := im.Ref
		if ref == "" {
			ref = fmt.Sprintf("img#%d", i)
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", ref, p))
	}
	if len(lines) == 0 {
		cleanup()
		return nil, req.Prompt, nil
	}
	note := "\n<system_notice>\n以下本轮图片已预加载到本地文件，请直接调用 view_file 查看（多张图可同时并行调用），无需再调用 view_image：\n" +
		strings.Join(lines, "\n") + "\n</system_notice>\n"
	if req.Kind == "media_analysis" {
		note = "\n<system_notice>\n以下媒体文件已预加载到本地路径，请调用 view_file 查看后按指令输出客观摘要：\n" + strings.Join(lines, "\n") + "\n</system_notice>\n"
	}
	prompt := append(append([]byte(nil), req.Prompt...), []byte(note)...)
	return staged, prompt, allowed
}

func (d *Driver) args(req brain.InvokeRequest, authHome, settingsPath string) []string {
	a := []string{
		"--agent", agentName,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--settings", settingsPath,
	}
	if allowInlineRead(req) {
		if root := inlineMediaRoot(authHome); root != "" {
			if err := os.MkdirAll(root, 0o700); err == nil {
				a = append(a, "--add-dir", root)
			}
		}
	}
	if req.Model != "" {
		a = append(a, "--model", req.Model)
	}
	if req.ExternalSessionID != "" {
		a = append(a, "--conversation", req.ExternalSessionID)
	}
	return a
}

func (d *Driver) handle(req brain.InvokeRequest, authHome string, inlineAllowed map[string]bool, line []byte, st *runState, sink brain.InvokeSink, stop func(string, brain.ErrorClass)) {
	var e agyEvent
	if json.Unmarshal(line, &e) != nil {
		d.cfg.Log.Warn("无法解析 agy 输出行", "module", "05", "run", req.RunNo)
		return
	}
	switch e.Event {
	case "init":
		st.mu.Lock()
		st.init = e.Init
		if e.ConversationID != "" {
			st.conversationID = e.ConversationID
		}
		st.mu.Unlock()
		if sink != nil && e.ConversationID != "" {
			sink.OnSessionInit(e.ConversationID)
		}
	case "step_update":
		su := e.StepUpdate
		if su == nil {
			return
		}
		exceeded := false
		st.mu.Lock()
		if su.ConversationID != "" && st.conversationID == "" {
			st.conversationID = su.ConversationID
		}
		if su.StepType == "agent_response" {
			st.agentSteps[su.StepIndex] = true
			st.lastWasTool = false
			if req.MaxTurns > 0 && len(st.agentSteps) > req.MaxTurns {
				exceeded = true
			}
			if !exceeded {
				if su.TextDelta != "" {
					st.textBuf.WriteString(su.TextDelta)
				}
				if su.State == "DONE" {
					if prev, exists := st.doneSteps[su.StepIndex]; !exists || (prev == nil && su.Usage != nil) {
						st.doneSteps[su.StepIndex] = su.Usage
					}
				}
			}
		} else if su.StepType == "tool" {
			if !st.lastWasTool {
				st.toolBatches++
				st.lastWasTool = true
			}
			turnsSoFar := len(st.agentSteps)
			if st.toolBatches > turnsSoFar {
				turnsSoFar = st.toolBatches
			}
			if req.MaxTurns > 0 && turnsSoFar >= req.MaxTurns {
				exceeded = true
			}
		}
		st.mu.Unlock()
		if su.StepType == "tool" {
			if sink != nil {
				sink.OnToolUse()
			}
			if req.Kind == "format_fix" {
				stop("tool_in_format_fix", brain.ErrInvalidOutput)
				return
			}
			if req.Kind == "media_analysis" && su.ToolName != "view_file" {
				stop("unallowed_media_tool", brain.ErrInvalidOutput)
				return
			}
			if su.ToolName == "read_file" || su.ToolName == "view_file" {
				target := extractReadFilePath(su.ToolInfo)
				cleanTarget := ""
				if filepath.IsAbs(target) {
					cleanTarget = filepath.Clean(target)
				}
				if !allowInlineRead(req) || !inlineAllowed[cleanTarget] && (req.Kind == "media_analysis" || !isAllowedOffloadMediaPath(authHome, target)) {
					stop("unallowed_read_file", brain.ErrInvalidOutput)
					return
				}
			}
		}
		if exceeded {
			stop("max_turns", brain.ErrMaxTurns)
			return
		}
	case "result":
		if e.Result != nil {
			st.mu.Lock()
			st.result = e.Result
			if e.Result.ConversationID != "" {
				st.conversationID = e.Result.ConversationID
			}
			st.mu.Unlock()
		}
	}
}

func (d *Driver) classify(ctx context.Context, st *runState, stderrText string) brain.ErrorClass {
	if st.stop != "" {
		return st.stopClass
	}
	res := st.result
	if res != nil && res.Status == "SUCCESS" {
		return brain.ErrNone
	}

	msg := stderrText
	if res != nil && res.Error != "" {
		msg = res.Error + "\n" + stderrText
	}
	c := classifyMessage(msg)

	// 代理抖动误判 ErrAuth 防护（§8.1）：
	// 当输出出现网络/资格校验超时特征或鉴权失败时，强制复核代理可达性；
	// 代理不可达则归类为可自动恢复的 ErrProxyUnavailable，避免误打成需人工 /check 解除的 ErrAuth。
	if d.hasProxyCheck() && (looksLikeNetworkBlip(msg) || c == brain.ErrAuth || c == brain.ErrTimeout || c == brain.ErrNone) {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		proxyOK := d.checkProxy(pctx, true)
		cancel()
		if !proxyOK {
			return brain.ErrProxyUnavailable
		}
	}

	if c != brain.ErrNone {
		return c
	}
	if res == nil {
		return brain.ErrCrash
	}
	switch res.Status {
	case "CANCELED", "INTERRUPTED":
		return brain.ErrCrash
	default:
		return brain.ErrServer
	}
}

func looksLikeNetworkBlip(msg string) bool {
	s := strings.ToLower(msg)
	return strings.Contains(s, "eof") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "connection refused") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "proxyconnect") ||
		strings.Contains(s, "eligibility check failed") ||
		strings.Contains(s, "authentication failed or timed out") ||
		strings.Contains(s, "i/o timeout")
}

func classifyMessage(msg string) brain.ErrorClass {
	s := strings.ToLower(msg)
	if s == "" {
		return brain.ErrNone
	}
	// agy 在代理瞬断/超时校验失败时会同时打印 "authentication required" 和 "authentication failed or timed out"；
	// 若伴随明确网络/超时特征，优先按超时/网络异常重试，不直接打成需人工介入的 ErrAuth。
	if strings.Contains(s, "authentication failed or timed out") ||
		strings.Contains(s, "eligibility check failed") {
		return brain.ErrTimeout
	}
	switch {
	case strings.Contains(s, "authentication required") ||
		strings.Contains(s, "please sign in") ||
		strings.Contains(s, "unauthorized") ||
		strings.Contains(s, "unauthenticated") ||
		strings.Contains(s, "invalid api key") ||
		strings.Contains(s, "401"):
		return brain.ErrAuth
	case strings.Contains(s, "rate limit") ||
		strings.Contains(s, "quota") ||
		strings.Contains(s, "resource_exhausted") ||
		strings.Contains(s, "resource exhausted") ||
		strings.Contains(s, "429"):
		return brain.ErrRateLimited
	case strings.Contains(s, "invalid model") ||
		strings.Contains(s, "not recognized as a known model"):
		return brain.ErrConfig
	case strings.Contains(s, "conversation") && strings.Contains(s, "not found"):
		return brain.ErrSessionLost
	case strings.Contains(s, "deadline exceeded") ||
		strings.Contains(s, "timed out") ||
		strings.Contains(s, "timeout"):
		return brain.ErrTimeout
	}
	return brain.ErrNone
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
