package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

const (
	defaultMaxWorkers = 4
	defaultIdleTTL    = 10 * time.Minute
	agentName         = "qq"
)

// mcpTarget 是当前轮次允许代理转发到的网关目标与令牌。
type mcpTarget struct {
	url     string
	token   string
	allowed bool
	timeout time.Duration
}

// mcpProxy 是每个常驻 agy 进程独占的本地回环反向代理。
// agy 仅在启动时读取一次 .agents/mcp_config.json；通过固定指向 mcpProxy，
// 每轮 Invoke 前原子切换 (url, token, allowed)，轮次结束立即清空，保持按尝试隔离与禁工具不变量。
type mcpProxy struct {
	secret string
	url    string
	srv    *http.Server
	client *http.Client

	mu     sync.RWMutex
	target mcpTarget

	closeOnce sync.Once
}

func startMCPProxy() (*mcpProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &mcpProxy{
		secret: brain.NewToken(),
		url:    "http://" + ln.Addr().String() + "/mcp",
		client: &http.Client{
			Transport: &http.Transport{
				Proxy: nil, // 本地回环直连，绝不走外部代理
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     60 * time.Second,
			},
		},
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", p)
	p.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

func (p *mcpProxy) URL() string    { return p.url }
func (p *mcpProxy) Secret() string { return p.secret }

func (p *mcpProxy) Set(url, token string, allowed bool, timeout time.Duration) {
	p.mu.Lock()
	p.target = mcpTarget{url: url, token: token, allowed: allowed, timeout: timeout}
	p.mu.Unlock()
}

func (p *mcpProxy) Clear() {
	p.mu.Lock()
	p.target = mcpTarget{}
	p.mu.Unlock()
}

func (p *mcpProxy) Close() {
	p.closeOnce.Do(func() {
		p.Clear()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.srv.Shutdown(ctx)
		if tr, ok := p.client.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	})
}

func (p *mcpProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(tok), []byte(p.secret)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	p.mu.RLock()
	t := p.target
	p.mu.RUnlock()
	if !t.allowed || t.url == "" {
		http.Error(w, "mcp disabled for this turn", http.StatusForbidden)
		return
	}

	reqCtx := r.Context()
	var cancel context.CancelFunc
	if t.timeout > 0 {
		reqCtx, cancel = context.WithTimeout(reqCtx, t.timeout)
		defer cancel()
	}
	outReq, err := http.NewRequestWithContext(reqCtx, r.Method, t.url, r.Body)
	if err != nil {
		http.Error(w, "bad gateway target", http.StatusBadGateway)
		return
	}
	for k, vs := range r.Header {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Host") {
			continue
		}
		for _, v := range vs {
			outReq.Header.Add(k, v)
		}
	}
	if t.token != "" {
		outReq.Header.Set("Authorization", "Bearer "+t.token)
	}

	resp, err := p.client.Do(outReq)
	if err != nil {
		http.Error(w, "mcp upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if fl, ok := w.(http.Flusher); ok {
		buf := make([]byte, 16<<10)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				fl.Flush()
			}
			if rerr != nil {
				break
			}
		}
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

type workerLine struct {
	data []byte
	err  error
}

// agyWorker 是一个常驻的 agy stream-json 子进程。
type agyWorker struct {
	sessionID  string
	model      string
	authHome   string
	promptHash [32]byte
	tools      []string // 启动时写入 settings/mcp 的工具白名单（已排序去重）

	dir        string
	stderrPath string
	proxy      *mcpProxy

	cmd       *exec.Cmd
	stdin     io.WriteCloser
	killGrace time.Duration

	lines     chan workerLine
	done      chan struct{}
	abandoned chan struct{}

	turns    int
	lastUsed time.Time

	exitMu  sync.Mutex
	exitErr error

	killOnce  sync.Once
	closeOnce sync.Once
}

func (d *Driver) spawnWorker(req brain.InvokeRequest, authHome string, promptHash [32]byte) (*agyWorker, error) {
	dir, err := os.MkdirTemp("", "agy-worker-*")
	if err != nil {
		return nil, err
	}
	cleanupDir := true
	defer func() {
		if cleanupDir {
			_ = os.RemoveAll(dir)
		}
	}()

	tools := normalizeTools(req.AllowedTools)
	allowVisionRead := req.Kind != "format_fix" && hasViewImageTool(tools)
	if err := writeAgentFile(dir, req.SystemPrompt, allowVisionRead); err != nil {
		return nil, fmt.Errorf("agent_file: %w", err)
	}

	settingsPath := filepath.Join(dir, "agy-settings.json")
	if err := d.writeSettingsForTools(settingsPath, authHome, tools); err != nil {
		return nil, fmt.Errorf("agy_settings: %w", err)
	}

	var proxy *mcpProxy
	if len(tools) > 0 && req.MCPServerURL != "" {
		proxy, err = startMCPProxy()
		if err != nil {
			return nil, fmt.Errorf("mcp_proxy: %w", err)
		}
		agentsDir := filepath.Join(dir, ".agents")
		if err := os.MkdirAll(agentsDir, 0o700); err != nil {
			proxy.Close()
			return nil, fmt.Errorf("mcp_dir: %w", err)
		}
		mcpPath := filepath.Join(agentsDir, "mcp_config.json")
		if err := writeMCPConfig(mcpPath, proxy.URL(), proxy.Secret(), req.MCPTimeout); err != nil {
			proxy.Close()
			return nil, fmt.Errorf("mcp_config: %w", err)
		}
	}
	cleanupProxy := func() {
		if proxy != nil {
			proxy.Close()
		}
	}

	stderrPath := filepath.Join(dir, "stderr.log")
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		cleanupProxy()
		return nil, fmt.Errorf("stderr_open: %w", err)
	}

	cmd := exec.Command(d.cfg.Bin, d.args(req, authHome, settingsPath)...)
	cmd.Dir = dir
	cmd.Env = d.env(authHome)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stderr = stderrFile

	stdin, err := cmd.StdinPipe()
	if err != nil {
		stderrFile.Close()
		cleanupProxy()
		return nil, fmt.Errorf("stdin_pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		stderrFile.Close()
		cleanupProxy()
		return nil, fmt.Errorf("stdout_pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		stderrFile.Close()
		cleanupProxy()
		return nil, fmt.Errorf("spawn: %w", err)
	}
	// 子进程已继承 fd，父进程关闭写端即可，之后按偏移只读该文件。
	_ = stderrFile.Close()

	cleanupDir = false
	w := &agyWorker{
		sessionID:  req.ExternalSessionID,
		model:      req.Model,
		authHome:   authHome,
		promptHash: promptHash,
		tools:      tools,
		dir:        dir,
		stderrPath: stderrPath,
		proxy:      proxy,
		cmd:        cmd,
		stdin:      stdin,
		killGrace:  d.cfg.KillGrace,
		lines:      make(chan workerLine, 64),
		done:       make(chan struct{}),
		abandoned:  make(chan struct{}),
		lastUsed:   time.Now(),
	}
	go w.readLoop(stdout)
	return w, nil
}

func (w *agyWorker) readLoop(stdout io.ReadCloser) {
	defer close(w.done)
	br := bufio.NewReaderSize(stdout, 64<<10)
	const maxLine = 32 << 20
loop:
	for {
		line, rerr := readLine(br, maxLine)
		if len(line) > 0 {
			cp := make([]byte, len(line))
			copy(cp, line)
			select {
			case w.lines <- workerLine{data: cp}:
			case <-w.abandoned:
				_, _ = io.Copy(io.Discard, br)
				break loop
			}
		}
		if errors.Is(rerr, errLineTooLong) {
			select {
			case w.lines <- workerLine{err: errLineTooLong}:
			case <-w.abandoned:
			}
			_, _ = io.Copy(io.Discard, br)
			break
		}
		if rerr != nil {
			break
		}
	}
	close(w.lines)
	err := w.cmd.Wait()
	w.exitMu.Lock()
	w.exitErr = err
	w.exitMu.Unlock()
}

func (w *agyWorker) isAlive() bool {
	select {
	case <-w.done:
		return false
	default:
		return true
	}
}

func (w *agyWorker) exitString() string {
	select {
	case <-w.done:
		w.exitMu.Lock()
		err := w.exitErr
		w.exitMu.Unlock()
		if err != nil {
			return err.Error()
		}
		return "0"
	default:
		return "0"
	}
}

func (w *agyWorker) matches(req brain.InvokeRequest, authHome string, promptHash [32]byte) bool {
	if w.model != req.Model || w.authHome != authHome || w.promptHash != promptHash {
		return false
	}
	// format_fix 复用上一轮主运行常驻进程（通过 mcpProxy 关闭 MCP），不受工具列表变化影响。
	if req.Kind == "format_fix" {
		return true
	}
	reqTools := normalizeTools(req.AllowedTools)
	if len(reqTools) > 0 && w.proxy == nil {
		return false
	}
	return isToolSubset(reqTools, w.tools)
}

func (w *agyWorker) stderrSize() int64 {
	fi, err := os.Stat(w.stderrPath)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func (w *agyWorker) readStderrFrom(offset int64) string {
	f, err := os.Open(w.stderrPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return ""
		}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return string(b)
}

func (w *agyWorker) killProcess() {
	w.killOnce.Do(func() {
		// 必须先向进程组发信号再关闭 stdin：若写端正阻塞在满管道上，
		// Go 的 os.File.Close 会等待 Write 释放 fdMutex，先 Close 会导致死锁。
		if w.cmd.Process != nil {
			pid := w.cmd.Process.Pid
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			time.AfterFunc(w.killGrace, func() {
				select {
				case <-w.done:
				default:
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			})
		}
		go func() {
			_ = w.stdin.Close()
		}()
	})
}

func (w *agyWorker) close() {
	w.closeOnce.Do(func() {
		close(w.abandoned)
		w.killProcess()
		<-w.done
		if w.proxy != nil {
			w.proxy.Close()
		}
		_ = os.RemoveAll(w.dir)
	})
}

// workerPool 管理按会话复用的常驻 agy 进程。
type workerPool struct {
	maxWorkers int
	idleTTL    time.Duration

	mu        sync.Mutex
	closed    bool
	idle      []*agyWorker
	active    map[*agyWorker]struct{}
	reapTimer *time.Timer
}

func newWorkerPool(maxWorkers int, idleTTL time.Duration) *workerPool {
	if maxWorkers <= 0 {
		maxWorkers = defaultMaxWorkers
	}
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	return &workerPool{
		maxWorkers: maxWorkers,
		idleTTL:    idleTTL,
		active:     map[*agyWorker]struct{}{},
	}
}

// acquire 查找并借出匹配的空闲常驻进程；若找到同会话但已失效/不匹配的旧进程则淘汰关闭。
func (p *workerPool) acquire(req brain.InvokeRequest, authHome string, promptHash [32]byte) *agyWorker {
	if req.ExternalSessionID == "" {
		return nil
	}
	now := time.Now()
	var obsolete []*agyWorker
	var chosen *agyWorker

	p.mu.Lock()
	if !p.closed {
		kept := p.idle[:0]
		for _, w := range p.idle {
			if !w.isAlive() || now.Sub(w.lastUsed) >= p.idleTTL {
				obsolete = append(obsolete, w)
				continue
			}
			if w.sessionID == req.ExternalSessionID {
				if chosen == nil && w.matches(req, authHome, promptHash) {
					chosen = w
					p.active[w] = struct{}{}
				} else {
					obsolete = append(obsolete, w)
				}
				continue
			}
			kept = append(kept, w)
		}
		p.idle = kept
		p.rescheduleReaperLocked(now)
	}
	p.mu.Unlock()

	for _, w := range obsolete {
		w.close()
	}
	return chosen
}

// registerActive 登记新启动的在途常驻进程，以便 Driver.Close() 回收。
func (p *workerPool) registerActive(w *agyWorker) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.active[w] = struct{}{}
	return true
}

// release 归还或销毁常驻进程；超出容量上限时按 LRU 淘汰最久未用空闲进程。
func (p *workerPool) release(w *agyWorker, reusable bool) {
	if w == nil {
		return
	}
	now := time.Now()
	var toClose []*agyWorker

	p.mu.Lock()
	delete(p.active, w)
	if !reusable || p.closed || w.sessionID == "" || !w.isAlive() {
		toClose = append(toClose, w)
	} else {
		// 清理同会话残留项（防御性）
		kept := p.idle[:0]
		for _, old := range p.idle {
			if old.sessionID == w.sessionID || !old.isAlive() {
				toClose = append(toClose, old)
				continue
			}
			kept = append(kept, old)
		}
		w.lastUsed = now
		p.idle = append(kept, w)
		for len(p.idle) > p.maxWorkers {
			lruIdx := 0
			for i := 1; i < len(p.idle); i++ {
				if p.idle[i].lastUsed.Before(p.idle[lruIdx].lastUsed) {
					lruIdx = i
				}
			}
			toClose = append(toClose, p.idle[lruIdx])
			p.idle = append(p.idle[:lruIdx], p.idle[lruIdx+1:]...)
		}
		p.rescheduleReaperLocked(now)
	}
	p.mu.Unlock()

	for _, c := range toClose {
		c.close()
	}
}

func (p *workerPool) rescheduleReaperLocked(now time.Time) {
	if p.reapTimer != nil {
		p.reapTimer.Stop()
		p.reapTimer = nil
	}
	if p.closed || len(p.idle) == 0 {
		return
	}
	earliest := p.idle[0].lastUsed
	for _, w := range p.idle[1:] {
		if w.lastUsed.Before(earliest) {
			earliest = w.lastUsed
		}
	}
	wait := p.idleTTL - now.Sub(earliest)
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}
	p.reapTimer = time.AfterFunc(wait, p.reapExpired)
}

func (p *workerPool) reapExpired() {
	now := time.Now()
	var expired []*agyWorker

	p.mu.Lock()
	if !p.closed {
		kept := p.idle[:0]
		for _, w := range p.idle {
			if !w.isAlive() || now.Sub(w.lastUsed) >= p.idleTTL {
				expired = append(expired, w)
				continue
			}
			kept = append(kept, w)
		}
		p.idle = kept
		p.rescheduleReaperLocked(now)
	}
	p.mu.Unlock()

	for _, w := range expired {
		w.close()
	}
}

func (p *workerPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	if p.reapTimer != nil {
		p.reapTimer.Stop()
		p.reapTimer = nil
	}
	all := make([]*agyWorker, 0, len(p.idle)+len(p.active))
	all = append(all, p.idle...)
	p.idle = nil
	for w := range p.active {
		all = append(all, w)
	}
	clear(p.active)
	p.mu.Unlock()

	for _, w := range all {
		w.close()
	}
}

func (p *workerPool) stats() (idleCount, activeCount int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle), len(p.active)
}

func (p *workerPool) size() int {
	idle, active := p.stats()
	return idle + active
}

// agyAuthSeedFiles 是 agy 在隔离 HOME 中保持 OAuth 鉴权所需的最小只读种子文件清单，
// 严格排除 conversations/、brain/、conversation_summaries.db、log/ 等会话与运行态数据。
var agyAuthSeedFiles = []string{
	".config/antigravity/credential-user-scope",
	".gemini/antigravity-cli/antigravity-oauth-token",
	".gemini/antigravity-cli/installation_id",
	".gemini/antigravity-cli/jetski_state.pbtxt",
	".gemini/antigravity-cli/settings.json",
	".gemini/config/config.json",
	".gemini/config/.migrated",
}

// PrepareIsolatedAuthHome 把 srcHome 中的最小认证与基础配置文件以 0600 同步到隔离的 dstHome，
// 使回放等隔离运行在不写入、不污染正式 AuthHome 的前提下仍能完成鉴权。
func PrepareIsolatedAuthHome(srcHome, dstHome string) error {
	if srcHome == "" || dstHome == "" || filepath.Clean(srcHome) == filepath.Clean(dstHome) {
		return nil
	}
	if err := os.MkdirAll(dstHome, 0o700); err != nil {
		return err
	}
	for _, rel := range agyAuthSeedFiles {
		src := filepath.Join(srcHome, rel)
		fi, err := os.Stat(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(dstHome, rel)
		if dfi, err := os.Stat(dst); err == nil && !fi.ModTime().After(dfi.ModTime()) && dfi.Size() == fi.Size() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

const agyOffloadVisionHint = "\n\n（看图补充：若 `<system_notice>` 已列出本轮预加载的本地图片路径，请直接调用 `view_file` 查看（多图可同时并行调用），无需再调用 `view_image`；若需查看更早的图片，再调用 `view_image`，其返回 `[Resource offloaded to file:///...]` 路径时再用 `view_file` 查看；严禁使用 `view_file` 读取上述以外的任何本地文件。）\n"

func writeAgentFile(workDir string, systemPrompt []byte, allowOffloadImageRead bool) error {
	return writeAgent(workDir, systemPrompt, allowOffloadImageRead, allowOffloadImageRead)
}

func writeAgent(workDir string, systemPrompt []byte, allowOffloadImageRead, includeImageHint bool) error {
	dir := filepath.Join(workDir, ".agents", "agents", agentName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("---\nname: ")
	buf.WriteString(agentName)
	buf.WriteString("\ndescription: QQ bridge chat persona\n")
	if allowOffloadImageRead {
		buf.WriteString("tools: [view_file]\n")
	} else {
		buf.WriteString("tools: []\n")
	}
	buf.WriteString("mainAgent: true\nsubagent: false\n---\n\n")
	buf.Write(systemPrompt)
	if len(systemPrompt) > 0 && systemPrompt[len(systemPrompt)-1] != '\n' {
		buf.WriteByte('\n')
	}
	if includeImageHint {
		buf.WriteString(agyOffloadVisionHint)
	}
	return os.WriteFile(filepath.Join(dir, "agent.md"), buf.Bytes(), 0o600)
}

func writeMCPConfig(path, serverURL, bearerToken string, timeout time.Duration) error {
	sec := int(timeout.Seconds())
	if sec < 1 {
		sec = 60
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"bridge": map[string]any{
				"serverUrl":      serverURL,
				"headers":        map[string]string{"Authorization": "Bearer " + bearerToken},
				"timeoutSeconds": sec,
			},
		},
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func normalizeTools(tools []string) []string {
	if len(tools) == 0 {
		return nil
	}
	cp := make([]string, 0, len(tools))
	for _, t := range tools {
		if t = strings.TrimSpace(t); t != "" {
			cp = append(cp, t)
		}
	}
	slices.Sort(cp)
	return slices.Compact(cp)
}

func isToolSubset(sub, sup []string) bool {
	for _, s := range sub {
		if !slices.Contains(sup, s) {
			return false
		}
	}
	return true
}

func hashBytes(b []byte) [32]byte {
	return sha256.Sum256(b)
}
