// Package webui 提供独立运行的轻量级 Web 管理端（仅用简单令牌鉴权，支持局域网访问）。
// 它运行在独立的 webui 容器（或宿主机进程）中，读写 runtime/bridge 下的配置、凭证与身份关系文档，
// 并通过本机 Unix 套接字 ctl.sock 与运行中的 bridge 通信，不破坏 bridge 容器本身的只读挂载隔离。
package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed static/*
var staticFS embed.FS

const (
	sessionCookieName = "qq_bridge_webui_session"
	sessionTTL        = 24 * time.Hour
	maxBodyBytes      = 2 << 20 // 2 MiB
)

// Options 是 Web 管理端的启动参数。
type Options struct {
	Listen    string       // 监听地址，如 0.0.0.0:18080 或 127.0.0.1:18080
	RootDir   string       // bridge 运行目录（含 config.toml / .env / identity / relations / data）
	TokenFile string       // 自动生成或读取管理令牌的文件路径（权限 0600）
	Token     string       // 可选：显式指定令牌（优先级高于 TokenFile）
	Log       *slog.Logger // 可选日志器
}

// Server 是 Web 管理端核心服务。
type Server struct {
	opts      Options
	log       *slog.Logger
	token     string
	tokenPath string

	mu       sync.Mutex
	sessions map[string]time.Time
	fails    map[string][]time.Time // 按客户端 IP 记录近 1 分钟登录失败次数

	fileMu sync.Mutex // 串行化 config.toml / .env / docs 写入，防止并发写覆盖

	mux *http.ServeMux
}

// New 创建并初始化 WebUI 服务。
func New(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.Listen) == "" {
		opts.Listen = "0.0.0.0:18080"
	}
	if strings.TrimSpace(opts.RootDir) == "" {
		opts.RootDir = "/srv/bridge"
	}
	absRoot, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return nil, fmt.Errorf("解析 root 目录失败：%w", err)
	}
	opts.RootDir = absRoot
	if opts.Log == nil {
		opts.Log = slog.Default()
	}

	tok, tokPath, generated, err := resolveToken(opts)
	if err != nil {
		return nil, err
	}
	if generated {
		opts.Log.Info("已自动生成 WebUI 管理令牌", "token_file", tokPath)
	}

	s := &Server{
		opts:      opts,
		log:       opts.Log.With("module", "webui"),
		token:     tok,
		tokenPath: tokPath,
		sessions:  make(map[string]time.Time),
		fails:     make(map[string][]time.Time),
		mux:       http.NewServeMux(),
	}
	lock, err := s.pair().Lock()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := s.pair().RecoverLocked(); err != nil {
		return nil, err
	}
	s.registerRoutes()
	return s, nil
}

// Token 返回当前生效的管理令牌（仅用于测试或显式展示）。
func (s *Server) Token() string { return s.token }

// Handler 返回可直接挂载到 http.Server 或 httptest.Server 的处理器。
func (s *Server) Handler() http.Handler {
	return s.mux
}

// Run 启动 HTTP 服务并阻塞直到 ctx 取消。
func Run(ctx context.Context, opts Options) error {
	s, err := New(opts)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              opts.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ln, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return fmt.Errorf("监听 %s 失败：%w", opts.Listen, err)
	}
	s.log.Info("WebUI 已启动", "listen", opts.Listen, "root", opts.RootDir, "token_file", s.tokenPath)

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// HealthCheck 请求本机 WebUI 健康端点（供容器 HEALTHCHECK 使用）。
func HealthCheck(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("无效监听地址 %q：%w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort(host, port) + "/api/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health 返回状态码 %d", resp.StatusCode)
	}
	return nil
}

func resolveToken(opts Options) (token string, path string, generated bool, err error) {
	if v := strings.TrimSpace(opts.Token); v != "" {
		return v, "", false, nil
	}
	if v := strings.TrimSpace(os.Getenv("WEBUI_TOKEN")); v != "" {
		return v, "", false, nil
	}
	path = strings.TrimSpace(opts.TokenFile)
	if path == "" {
		path = filepath.Join(opts.RootDir, "webui.token")
	}
	if b, rerr := os.ReadFile(path); rerr == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			_ = os.Chmod(path, 0o600)
			return v, path, false, nil
		}
	}
	raw := make([]byte, 24)
	if _, rerr := rand.Read(raw); rerr != nil {
		return "", path, false, fmt.Errorf("生成随机令牌失败：%w", rerr)
	}
	tok := hex.EncodeToString(raw)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", path, false, fmt.Errorf("创建令牌目录失败：%w", err)
	}
	if err := atomicWriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", path, false, fmt.Errorf("写入令牌文件失败：%w", err)
	}
	return tok, path, true, nil
}

func (s *Server) registerRoutes() {
	// 公开路由：健康检查与登录态查询
	s.mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	s.mux.HandleFunc("GET /api/auth/me", s.handleAuthMe)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)

	// 受保护的 API 路由
	for _, route := range []string{"GET /api/stickers", "POST /api/stickers", "GET /api/stickers/{id}/image", "PATCH /api/stickers/{id}", "DELETE /api/stickers/{id}"} {
		s.mux.Handle(route, s.requireAuth(http.HandlerFunc(s.handleStickers)))
	}
	s.mux.Handle("GET /api/status", s.requireAuth(http.HandlerFunc(s.handleGetStatus)))
	s.mux.Handle("POST /api/ctl", s.requireAuth(http.HandlerFunc(s.handleCtl)))
	s.mux.Handle("POST /api/bridge/restart", s.requireAuth(http.HandlerFunc(s.handleRestartBridge)))

	s.mux.Handle("GET /api/publication", s.requireAuth(http.HandlerFunc(s.handlePublication)))
	s.mux.Handle("GET /api/config", s.requireAuth(http.HandlerFunc(s.handleGetConfig)))
	s.mux.Handle("POST /api/config/validate", s.requireAuth(http.HandlerFunc(s.handleValidateConfig)))
	s.mux.Handle("PUT /api/config", s.requireAuth(http.HandlerFunc(s.handleSaveConfig)))

	s.mux.Handle("GET /api/models", s.requireAuth(http.HandlerFunc(s.handleGetModels)))
	s.mux.Handle("POST /api/models/fetch", s.requireAuth(http.HandlerFunc(s.handleFetchModels)))

	s.mux.Handle("GET /api/secrets", s.requireAuth(http.HandlerFunc(s.handleGetSecrets)))
	s.mux.Handle("PUT /api/secrets", s.requireAuth(http.HandlerFunc(s.handleSaveSecrets)))

	s.mux.Handle("GET /api/docs", s.requireAuth(http.HandlerFunc(s.handleListDocs)))
	s.mux.Handle("GET /api/docs/file", s.requireAuth(http.HandlerFunc(s.handleGetDocFile)))
	s.mux.Handle("PUT /api/docs/file", s.requireAuth(http.HandlerFunc(s.handleSaveDocFile)))
	s.mux.Handle("DELETE /api/docs/file", s.requireAuth(http.HandlerFunc(s.handleDeleteDocFile)))

	// 前端静态资源
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeError(w, http.StatusNotFound, "接口不存在")
			return
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		fileServer.ServeHTTP(w, r)
	})
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	ok, _ := s.isAuthenticated(r)
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": ok})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if s.isRateLimited(ip) {
		writeError(w, http.StatusTooManyRequests, "失败次数过多，请 1 分钟后再试")
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	got := strings.TrimSpace(req.Token)
	if !constantTimeEqual(got, s.token) {
		s.recordFail(ip)
		writeError(w, http.StatusUnauthorized, "令牌不正确")
		return
	}
	sid, err := randomHex(24)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "创建会话失败")
		return
	}
	s.mu.Lock()
	s.pruneSessionsLocked(time.Now())
	s.sessions[sid] = time.Now().Add(sessionTTL)
	delete(s.fails, ip)
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, viaCookie := s.isAuthenticated(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "未登录或会话已过期")
			return
		}
		// 对通过 Cookie 鉴权的写请求校验自定义头，防止局域网 HTTP 场景下的跨站表单伪造
		if viaCookie && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if r.Header.Get("X-Requested-With") != "webui" {
				writeError(w, http.StatusForbidden, "缺少请求校验头")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) isAuthenticated(r *http.Request) (ok bool, viaCookie bool) {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if constantTimeEqual(tok, s.token) {
			return true, false
		}
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false, false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, exists := s.sessions[c.Value]
	if !exists || now.After(exp) {
		delete(s.sessions, c.Value)
		return false, false
	}
	// 滑动续期
	s.sessions[c.Value] = now.Add(sessionTTL)
	return true, true
}

func (s *Server) pruneSessionsLocked(now time.Time) {
	for k, exp := range s.sessions {
		if now.After(exp) {
			delete(s.sessions, k)
		}
	}
}

func (s *Server) isRateLimited(ip string) bool {
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	recent := s.fails[ip][:0]
	for _, t := range s.fails[ip] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(s.fails, ip)
		return false
	}
	s.fails[ip] = recent
	return len(recent) >= 10
}

func (s *Server) recordFail(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails[ip] = append(s.fails[ip], time.Now())
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func constantTimeEqual(a, b string) bool {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("JSON 解析失败：%w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func (s *Server) configPath() string { return filepath.Join(s.opts.RootDir, "config.toml") }
func (s *Server) envPath() string    { return filepath.Join(s.opts.RootDir, ".env") }
func (s *Server) sockPath() string   { return filepath.Join(s.opts.RootDir, "data", "run", "ctl.sock") }
func (s *Server) statusPath() string { return filepath.Join(s.opts.RootDir, "data", "status.json") }

// writePreservingInode 更新已存在文件时保留原 inode，避免 Docker/WSL2 单文件 bind mount
// 在 rename 替换 inode 后容器重启报 no such file or directory；文件不存在时退回原子新建。
// 调用方须在写入前完成完整校验并持有 fileMu。
func writePreservingInode(path string, data []byte, perm os.FileMode) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return atomicWriteFile(path, data, perm)
		}
		return err
	}
	if !fi.Mode().IsRegular() {
		return atomicWriteFile(path, data, perm)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// atomicWriteFile 以指定权限在同一目录写临时文件并原子替换目标文件。
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
