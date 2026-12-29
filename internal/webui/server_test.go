package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func setupTestWebUI(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	root := t.TempDir()
	for _, sub := range []string{"identity", "relations/people", "relations/groups", "data/run"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfgText := `[identity]
self_qq = 10001
maintainer_qq = 10002
names = ["A小姐"]
timezone = "Asia/Shanghai"

[paths]
data = "/srv/data"
identity = "/srv/identity/base.md"
relations = "/srv/relations"

[brain]
provider = "antigravity"

[brain.antigravity]
bin = "agy"
allow_prod = true
auth_mode = "oauth"
model_chat = "gemini-4-neon-low"

[onebot]
url = "ws://llbot:3001"
`
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	envText := "# keep comment\nONEBOT_TOKEN=secret-onebot-val\nCLAUDE_TOKEN_ISSUED_AT=2026-12-01\n"
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(envText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "identity", "base.md"), []byte("# A小姐\n初始人设"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "relations", "README.md"), []byte("# 关系说明"), 0o644); err != nil {
		t.Fatal(err)
	}

	tokFile := filepath.Join(t.TempDir(), "admin.token")
	srv, err := New(Options{
		Listen:    "127.0.0.1:0",
		RootDir:   root,
		TokenFile: tokFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(tokFile)
	if err != nil {
		t.Fatalf("token file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected token file mode 0600, got %04o", fi.Mode().Perm())
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, root
}

func doReq(t *testing.T, method, url string, body any, headers map[string]string, cookies []*http.Cookie) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestAuthCookieBearerCSRFAndRateLimit(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)

	// 健康检查无需鉴权
	resp, _ := doReq(t, http.MethodGet, ts.URL+"/api/health", nil, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/health, got %d", resp.StatusCode)
	}

	// 未登录访问受保护接口返回 401
	resp, _ = doReq(t, http.MethodGet, ts.URL+"/api/config", nil, nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", resp.StatusCode)
	}

	// 错误令牌登录返回 401
	resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/auth/login", map[string]string{"token": "wrong"}, nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 wrong token, got %d", resp.StatusCode)
	}

	// 正确令牌登录获取 Cookie
	resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/auth/login", map[string]string{"token": srv.Token()}, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 login, got %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}

	// 带 Cookie 读接口放行
	resp, _ = doReq(t, http.MethodGet, ts.URL+"/api/config", nil, nil, cookies)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", resp.StatusCode)
	}

	// 带 Cookie 写接口缺少 X-Requested-With 被拦（403）
	resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/config/validate", map[string]any{"mode": "raw", "raw": ""}, nil, cookies)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 missing CSRF header, got %d", resp.StatusCode)
	}

	// 带 Bearer 令牌直接访问放行
	resp, _ = doReq(t, http.MethodGet, ts.URL+"/api/config", nil, map[string]string{
		"Authorization": "Bearer " + srv.Token(),
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with bearer token, got %d", resp.StatusCode)
	}

	// 连续失败触发限流（429）
	for i := 0; i < 10; i++ {
		resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/auth/login", map[string]string{"token": "bad"}, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i, resp.StatusCode)
		}
	}
	resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/auth/login", map[string]string{"token": srv.Token()}, nil, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 10 failures, got %d", resp.StatusCode)
	}
}

func TestConfigRoundTripAndValidation(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/config", nil, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config failed: %d %s", resp.StatusCode, body)
	}
	var got struct {
		OK     bool          `json:"ok"`
		Valid  bool          `json:"valid"`
		Config config.Config `json:"config"`
	}
	if err := json.Unmarshal(body, &got); err != nil || !got.OK || !got.Valid {
		t.Fatalf("unexpected GET /api/config response: %s", body)
	}

	// 添加一个合法的 API 端点并保存
	allow := true
	got.Config.Brain.API = map[string]config.APIBrainConfig{
		"deepseek": {
			Dialect:         "deepseek",
			BaseURL:         "https://api.deepseek.com/v1",
			APIKeyEnv:       "DEEPSEEK_API_KEY",
			AllowProd:       &allow,
			Proxy:           "direct",
			MaxOutputTokens: 2048,
			ModelChat:       "deepseek-chat",
			Compat: config.APICompatConfig{
				ExtraBody: map[string]any{"temperature": 0.7},
			},
		},
	}
	got.Config.Brain.DigestProvider = "api:deepseek"
	got.Config.Search.FetchEnabled = false
	got.Config.Search.FetchDailyLimit = 27
	got.Config.Search.FetchTimeout.Duration = 9 * time.Second
	got.Config.Search.FetchProxy = "  direct  "

	cfgPath := filepath.Join(root, "config.toml")
	fiBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	resp, body = doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"mode":   "structured",
		"config": got.Config,
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/config failed: %d %s", resp.StatusCode, body)
	}
	fiAfter, err := os.Stat(cfgPath)
	if err != nil || !os.SameFile(fiBefore, fiAfter) {
		t.Fatalf("expected config.toml inode preserved for single-file bind mounts, err=%v", err)
	}
	// 确认 .bak 备份存在且新文件可通过真实 config.Load
	if _, err := os.Stat(filepath.Join(root, "config.toml.bak")); err != nil {
		t.Fatalf("expected config.toml.bak: %v", err)
	}
	reloaded, err := config.Load(cfgPath)
	if err == nil && (reloaded.Search.FetchEnabled || reloaded.Search.FetchDailyLimit != 27 || reloaded.Search.FetchTimeout.Duration != 9*time.Second || reloaded.Search.FetchProxy != "direct") {
		t.Fatalf("fetch round trip: %+v", reloaded.Search)
	}
	if err != nil {
		t.Fatalf("config.Load after save failed: %v", err)
	}
	if reloaded.Brain.DigestProvider != "api:deepseek" || reloaded.Brain.API["deepseek"].MaxOutputTokens != 2048 {
		t.Fatalf("reloaded config mismatch: %+v", reloaded.Brain)
	}

	// 拒绝受保护 extra_body 字段
	got.Config.Brain.API["deepseek"] = config.APIBrainConfig{
		Dialect: "deepseek",
		BaseURL: "https://api.deepseek.com/v1",
		Compat:  config.APICompatConfig{ExtraBody: map[string]any{"max_tokens": 9999}},
	}
	resp, body = doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"mode":   "structured",
		"config": got.Config,
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on protected extra_body, got %d %s", resp.StatusCode, body)
	}

	// 拒绝含未知字段的 raw TOML
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"mode": "raw",
		"raw":  "[identity]\nself_qq = 10001\nmaintainer_qq = 10002\nunknown_key = 1\n",
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on undecoded key, got %d", resp.StatusCode)
	}
}

func TestSecretsNeverLeakAndEnforce0600(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/secrets", nil, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/secrets failed: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "secret-onebot-val") {
		t.Fatalf("secret plaintext leaked in GET /api/secrets: %s", body)
	}
	if !strings.Contains(string(body), "2026-12-01") {
		t.Fatalf("expected non-secret CLAUDE_TOKEN_ISSUED_AT date in response: %s", body)
	}

	// 禁止设置 ANTHROPIC_API_KEY
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/secrets", map[string]any{
		"updates": []map[string]string{{"key": "ANTHROPIC_API_KEY", "action": "set", "value": "sk-bad"}},
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting ANTHROPIC_API_KEY, got %d", resp.StatusCode)
	}

	// 拒绝含换行符的值
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/secrets", map[string]any{
		"updates": []map[string]string{{"key": "DEEPSEEK_API_KEY", "action": "set", "value": "sk-1\nINJECT=1"}},
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting newline injection, got %d", resp.StatusCode)
	}

	// 正常新增密钥并保留注释、0600 权限及原 inode
	envPath := filepath.Join(root, ".env")
	envBefore, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	resp, body = doReq(t, http.MethodPut, ts.URL+"/api/secrets", map[string]any{
		"updates": []map[string]string{{"key": "DEEPSEEK_API_KEY", "action": "set", "value": "sk-ds-12345"}},
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/secrets failed: %d %s", resp.StatusCode, body)
	}
	fi, err := os.Stat(envPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected .env perm 0600, got %v err=%v", fi.Mode().Perm(), err)
	}
	if !os.SameFile(envBefore, fi) {
		t.Fatal("expected .env inode preserved for single-file bind mounts")
	}
	rawEnv, _ := os.ReadFile(envPath)
	if !strings.Contains(string(rawEnv), "# keep comment") {
		t.Fatalf("expected comment preserved in .env: %s", rawEnv)
	}
	sec, err := config.LoadEnv(envPath)
	if err != nil || sec.APIKey("DEEPSEEK_API_KEY").Value() != "sk-ds-12345" || sec.OneBotToken.Value() != "secret-onebot-val" {
		t.Fatalf("LoadEnv mismatch after save: err=%v", err)
	}
}

func TestDocsConfinementAndCRUD(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	// 拒绝路径穿越
	for _, bad := range []string{"../.env", "config.toml", "relations/people/../README.md", "relations/people/.hidden.md", "relations/people/bad.txt"} {
		resp, _ := doReq(t, http.MethodGet, ts.URL+"/api/docs/file?path="+bad, nil, auth, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("path %q expected 400, got %d", bad, resp.StatusCode)
		}
	}

	// 拒绝指向外部的符号链接
	outside := filepath.Join(t.TempDir(), "leak.md")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	_ = os.Symlink(outside, filepath.Join(root, "relations", "people", "999.md"))
	resp, _ := doReq(t, http.MethodGet, ts.URL+"/api/docs/file?path=relations/people/999.md", nil, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected symlink escape rejected with 400, got %d", resp.StatusCode)
	}

	// 不能把 identity/base.md 保存为空，也不能删除它
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/docs/file", map[string]string{
		"path": "identity/base.md", "content": "   \n",
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 saving empty base.md, got %d", resp.StatusCode)
	}
	resp, _ = doReq(t, http.MethodDelete, ts.URL+"/api/docs/file?path=identity/base.md", nil, auth, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 deleting base.md, got %d", resp.StatusCode)
	}

	// 更新 identity/base.md 并生成备份
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/docs/file", map[string]string{
		"path": "identity/base.md", "content": "# A小姐\n新版人设",
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 updating base.md, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(root, "identity", "base.md.bak")); err != nil {
		t.Fatalf("expected base.md.bak created: %v", err)
	}

	// 新建、读取、删除 relations/people/123456.md
	resp, _ = doReq(t, http.MethodPut, ts.URL+"/api/docs/file", map[string]string{
		"path": "relations/people/123456.md", "content": "# 好友甲",
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 creating relation doc, got %d", resp.StatusCode)
	}
	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/docs/file?path=relations/people/123456.md", nil, auth, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "好友甲") {
		t.Fatalf("expected created doc content, got %d %s", resp.StatusCode, body)
	}
	resp, _ = doReq(t, http.MethodDelete, ts.URL+"/api/docs/file?path=relations/people/123456.md", nil, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting relation doc, got %d", resp.StatusCode)
	}
}

type fakeStatusSource struct{}

func (fakeStatusSource) Snapshot(context.Context) ops.Status {
	var s ops.Status
	s.UpdatedAt = time.Now()
	s.Channel.State = "online"
	s.Brain.Provider = "antigravity"
	s.Brain.State = "healthy"
	return s
}

func TestLiveCtlAndRestartPreflight(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = 10001, 10002
	o := ops.New(db, nil, nil, nil, fakeStatusSource{}, core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}, cfg, nil, nil)

	var restarted atomic.Bool
	o.RegisterRestart(func() { restarted.Store(true) })

	// 验证 QQ 入口严禁调用 restart
	if out := o.Exec(ctx, ops.EntryQQ, []string{"restart"}, "qq-test"); !strings.Contains(out, "不能在这里使用") {
		t.Fatalf("expected QQ entry denied for restart, got %q", out)
	}

	sockPath := filepath.Join(root, "data", "run", "ctl.sock")
	go func() { _ = o.ServeCtl(ctx, sockPath, fakeStatusSource{}) }()
	// 等待套接字就绪
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ctl.sock did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// GET /api/status 在线模式
	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/status?detail=1", nil, auth, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"bridge_online":true`) {
		t.Fatalf("expected bridge_online=true, got %d %s", resp.StatusCode, body)
	}

	// 破坏 config.toml 时，预检应阻止重启
	_ = os.WriteFile(filepath.Join(root, "config.toml"), []byte("[identity]\nself_qq = 0\n"), 0o644)
	resp, _ = doReq(t, http.MethodPost, ts.URL+"/api/bridge/restart", map[string]any{}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest || restarted.Load() {
		t.Fatalf("expected restart blocked on invalid config, status=%d restarted=%v", resp.StatusCode, restarted.Load())
	}

	// 恢复合法 config.toml 后允许优雅重启
	validCfg := "[identity]\nself_qq = 10001\nmaintainer_qq = 10002\ntimezone = \"Asia/Shanghai\"\n[onebot]\nurl = \"ws://llbot:3001\"\n"
	_ = os.WriteFile(filepath.Join(root, "config.toml"), []byte(validCfg), 0o644)
	resp, body = doReq(t, http.MethodPost, ts.URL+"/api/bridge/restart", map[string]any{}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected restart ok, got %d %s", resp.StatusCode, body)
	}
	time.Sleep(300 * time.Millisecond)
	if !restarted.Load() {
		t.Fatal("expected restart trigger invoked")
	}
}

func TestModelCatalogAndFetchAPI(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	// 1) GET /api/models 返回内置预设目录
	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/models", nil, auth, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "gemini-4-neon-low") || !strings.Contains(string(body), "deepseek-chat") {
		t.Fatalf("unexpected GET /api/models: %d %s", resp.StatusCode, body)
	}

	resp, body = doReq(t, http.MethodPost, ts.URL+"/api/models/fetch", map[string]string{"provider": "antigravity"}, auth, nil)
	if resp.StatusCode != 503 || !strings.Contains(string(body), "bridge 离线") {
		t.Fatal("expected offline response", string(body))
	}
	ctx, cancel := context.WithCancel(context.Background())
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "discovery.db"))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	defer db.Close()
	defer cancel()
	rt := wake.NewRuntimeStore(db, config.Defaults(), nil, nil, nil, nil)
	if err := rt.Init(ctx); err != nil {
		t.Fatal(err)
	}
	o := &ops.Ops{Discover: ops.NewDiscovery(rt, t.TempDir())}
	go func() { _ = o.ServeCtl(ctx, srv.sockPath(), fakeStatusSource{}) }()
	for deadline := time.Now().Add(2*time.Second); ; {
		if _, err := os.Stat(srv.sockPath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ctl unavailable")
		}
		time.Sleep(10*time.Millisecond)
	}

	// 3) POST /api/models/fetch (api) 调用上游 /models 并校验 Bearer
	var gotAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"model-b"},{"id":"model-a","name":"Model A"}]}`)
	}))
	defer upstream.Close()

	resp, body = doReq(t, http.MethodPost, ts.URL+"/api/models/fetch", map[string]any{
		"provider": "api",
		"base_url": upstream.URL + "/v1",
		"proxy":    "direct",
		"allow_lan": true,
		"api_key":  "sk-live-test",
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/models/fetch failed: %d %s", resp.StatusCode, body)
	}
	if gotAuth.Load() != "Bearer sk-live-test" {
		t.Fatalf("expected Bearer sk-live-test, got %v", gotAuth.Load())
	}
	var fetchRes struct {
		OK     bool          `json:"ok"`
		Models []ModelOption `json:"models"`
	}
	if err := json.Unmarshal(body, &fetchRes); err != nil || len(fetchRes.Models) != 2 || fetchRes.Models[0].ID != "model-a" {
		t.Fatalf("unexpected fetched models: %s", body)
	}

	// 4) POST /api/models/fetch (dialect=gemini-native) 使用 x-goog-api-key 并解析 models[] 列表
	var gotGemKey atomic.Value
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models" {
			http.NotFound(w, r)
			return
		}
		gotGemKey.Store(r.Header.Get("x-goog-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"name":"models/gemini-2.5-pro","displayName":"Gemini 2.5 Pro","supportedGenerationMethods":["generateContent"]},{"name":"models/text-embedding-004","displayName":"Embedding","supportedGenerationMethods":["embedContent"]}]}`)
	}))
	defer gemSrv.Close()

	resp, body = doReq(t, http.MethodPost, ts.URL+"/api/models/fetch", map[string]any{
		"provider": "api",
		"dialect":  "gemini-native",
		"base_url": gemSrv.URL + "/v1beta",
		"proxy":    "direct",
		"allow_lan": true,
		"api_key":  "AIza-gem-test",
	}, auth, nil)
	if resp.StatusCode != http.StatusOK || gotGemKey.Load() != "AIza-gem-test" {
		t.Fatalf("gemini-native models fetch failed: status=%d key=%v body=%s", resp.StatusCode, gotGemKey.Load(), body)
	}
	var gemRes struct {
		OK     bool          `json:"ok"`
		Models []ModelOption `json:"models"`
	}
	if err := json.Unmarshal(body, &gemRes); err != nil || len(gemRes.Models) != 1 || gemRes.Models[0].ID != "gemini-2.5-pro" {
		t.Fatalf("expected only gemini-2.5-pro (skipping embedding), got %s", body)
	}
}

func TestAutonomyConfigRoundTrip(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	path := filepath.Join(root, "config.toml")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Autonomy.Enabled = false
	cfg.Autonomy.AttentionEnabled = true
	cfg.Autonomy.CheckPerChatDaily = 7
	cfg.Autonomy.AttentionAllowChats = []string{"qq:g:12345"}
	cfg.Schedule.Enabled = true
	cfg.Schedule.QuietHours = "22:00-06:30"
	raw, err := encodeConfigTOML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}
	_, body := doReq(t, http.MethodGet, ts.URL+"/api/config", nil, auth, nil)
	var view struct { Config config.Config `json:"config"` }
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	resp, body := doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{"mode":"structured","config": view.Config}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatal(string(body))
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := validateRawTOML(raw)
	if err != nil || !got.Autonomy.AttentionEnabled || got.Autonomy.CheckPerChatDaily != 7 ||
		len(got.Autonomy.AttentionAllowChats) != 1 || !got.Schedule.Enabled || got.Schedule.QuietHours != cfg.Schedule.QuietHours {
			t.Fatal(got.Autonomy, got.Schedule, err)
		}
}

func TestAutonomyAllowChatsNormalizeAndReject(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}

	resp, body := doReq(t, http.MethodGet, ts.URL+"/api/config", nil, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config failed: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), `"plan_allow_chats":null`) || strings.Contains(string(body), `"attention_allow_chats":null`) {
		t.Fatalf("expected non-nil allow_chats slices in JSON: %s", body)
	}

	var view struct {
		Config config.Config `json:"config"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	view.Config.Autonomy.Enabled = true
	view.Config.Autonomy.PlansEnabled = true
	view.Config.Autonomy.AttentionAllowChats = []string{" qq:g:1001 ", "qq:g:1001", ""}
	view.Config.Autonomy.PlanAllowChats = []string{"qq:p:10002", " qq:g:1001 ", "qq:p:10002"}
	view.Config.Autonomy.ActiveSendAllowChats = []string{"qq:g:1001"}
	view.Config.Usage.Limits["check"] = 1_200_000
	view.Config.Reflect.DailyBriefToMaintainer = true

	resp, body = doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"mode":   "structured",
		"config": view.Config,
	}, auth, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/config failed: %d %s", resp.StatusCode, body)
	}

	reloaded, err := config.Load(filepath.Join(root, "config.toml"))
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if len(reloaded.Autonomy.AttentionAllowChats) != 1 || reloaded.Autonomy.AttentionAllowChats[0] != "qq:g:1001" {
		t.Fatalf("unexpected attention_allow_chats: %v", reloaded.Autonomy.AttentionAllowChats)
	}
	if len(reloaded.Autonomy.PlanAllowChats) != 2 || reloaded.Autonomy.PlanAllowChats[0] != "qq:p:10002" || reloaded.Autonomy.PlanAllowChats[1] != "qq:g:1001" {
		t.Fatalf("unexpected plan_allow_chats: %v", reloaded.Autonomy.PlanAllowChats)
	}
	if reloaded.Usage.Limits["check"] != 1_200_000 || !reloaded.Reflect.DailyBriefToMaintainer {
		t.Fatalf("unexpected limits/reflect: limits=%v brief=%v", reloaded.Usage.Limits, reloaded.Reflect.DailyBriefToMaintainer)
	}

	// 非法会话键必须拦截
	view.Config.Autonomy.PlanAllowChats = []string{"not-a-chat-key"}
	resp, body = doReq(t, http.MethodPut, ts.URL+"/api/config", map[string]any{
		"mode":   "structured",
		"config": view.Config,
	}, auth, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid chat key, got %d %s", resp.StatusCode, body)
	}
}

func TestRolesLibraryMigrationAndDelete(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}
	url := ts.URL + "/api/config"
	get := func() config.Config {
		t.Helper()
		resp, raw := doReq(t, http.MethodGet, url, nil, auth, nil)
		var data struct {
			Config  config.Config                 `json:"config"`
			Models  map[string][]string           `json:"model_library"`
			Roles   config.ResolvedRoles          `json:"resolved_roles"`
			Preview *config.RolesMigrationPreview `json:"roles_migration_preview"`
		}
		if err := json.Unmarshal(raw, &data); err != nil || resp.StatusCode != 200 || len(data.Roles) != 10 || (data.Roles["media_analysis"].Source == "disabled") != (data.Config.Brain.Roles.MediaAnalysis == (config.RoleTarget{})) ||
			data.Models == nil || (data.Preview == nil) != data.Config.Brain.Roles.IsExplicit() {
			t.Fatal(err, string(raw))
		}
		if !data.Config.Brain.Roles.IsExplicit() && len(data.Roles["digest"].Warnings) == 0 {
			t.Fatal("missing antigravity warning")
		}
		return data.Config
	}
	c := get()
	save := func(want int) {
		t.Helper()
		resp, raw := doReq(t, http.MethodPut, url, map[string]any{"mode": "structured", "config": c}, auth, nil)
		if resp.StatusCode != want {
			t.Fatal(resp.StatusCode, string(raw))
		}
	}
	yes := true
	c.Brain.API = map[string]config.APIBrainConfig{"one": {
		BaseURL: "https://example.com/v1", APIKeyEnv: "ONE_KEY", AllowProd: &yes,
		Models: []string{" manual ", "manual"}, Compat: config.APICompatConfig{ReasoningEffort: "none"},
	}}
	c.Brain.Roles.Chat = config.RoleTarget{Provider: "api:one", Model: "manual"}
	save(200)
	c.Brain.Roles.MediaAnalysis = config.RoleTarget{Provider: "api:one", Model: "video"}
	save(200)
	if get().Brain.Roles.MediaAnalysis != c.Brain.Roles.MediaAnalysis {
		t.Fatal("media role not saved")
	}
	c.Brain.Roles.MediaAnalysis = config.RoleTarget{}
	save(200)
	if get().Brain.Roles.MediaAnalysis != (config.RoleTarget{}) {
		t.Fatal("media role not cleared")
	}
	resp, _ := doReq(t, http.MethodPost, ts.URL+"/api/models/fetch", map[string]string{"provider": "api", "base_url": "://invalid"}, auth, nil)
	if resp.StatusCode < 400 {
		t.Fatal("expected fetch failure")
	}
	c = get()
	if ac := c.Brain.API["one"]; len(ac.Models) != 1 || ac.Models[0] != "manual" || ac.Compat.ReasoningEffort != "none" {
		t.Fatal(ac)
	}
	delete(c.Brain.API, "one")
	save(400)
	if len(get().Brain.API) != 1 {
		t.Fatal("invalid save changed disk")
	}
	c.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "manual"}
	save(200)
	if len(get().Brain.API) != 0 {
		t.Fatal("rebind and delete failed")
	}
}

func TestLegacyRuntimePreviewAndDeletionGuard(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}
	url := ts.URL + "/api/config"
	raw, err := os.ReadFile(srv.configPath())
	if err != nil {
		t.Fatal(err)
	}
	withAPI := string(raw) + `
[brain.api.live]
base_url = "https://example.com/v1"
api_key_env = "LIVE_KEY"
allow_prod = true
models = ["main", "low", "probe"]
`
	if err := os.WriteFile(srv.configPath(), []byte(withAPI), 0o600); err != nil {
		t.Fatal(err)
	}
	var st ops.Status
	st.Brain.Runtime = &config.LegacyRuntimeOverride{Provider: "api:live", ModelChat: "main", ModelChatLow: "low", ModelDigest: "low", ModelCheck: "probe"}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srv.statusPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, data = doReq(t, http.MethodGet, url, nil, auth, nil)
	var view struct {
		Preview config.RolesMigrationPreview `json:"roles_migration_preview"`
	}
	if err := json.Unmarshal(data, &view); err != nil || view.Preview.Disk["chat"].Provider != "antigravity" ||
		view.Preview.Suggested.Healthcheck.Model != "probe" || view.Preview.Suggested.ChatCheck.Model != "main" {
		t.Fatal(err, string(data))
	}
	resp, data := doReq(t, http.MethodPut, url, map[string]string{"mode": "raw", "raw": string(raw)}, auth, nil)
	if resp.StatusCode != 400 || !strings.Contains(string(data), "brain_runtime") {
		t.Fatal(resp.StatusCode, string(data))
	}
}

func TestPairedSaveAndCtlQuery(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}
	var calls atomic.Int32
	o := &ops.Ops{Publication: func(_ context.Context, id string, query bool) wake.PublishResult {
		if !query {
			calls.Add(1)
		}
		cfg, sec, saved, err := srv.pair().Load(id)
		ok := err == nil && saved == id && cfg.Brain.API["new"].APIKeyEnv == "NEW_KEY" && sec.APIKey("NEW_KEY").Value() == "new-secret-value"
		return wake.PublishResult{OpID: id, SavedID: saved, Gen: 17, Applied: ok, RestartNeeded: !ok}
	}}
	go func() { _ = o.ServeCtl(ctx, srv.sockPath(), fakeStatusSource{}) }()
	for deadline := time.Now().Add(2*time.Second); ; {
		if _, err := os.Stat(srv.sockPath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ctl unavailable")
		}
		time.Sleep(10*time.Millisecond)
	}
	raw, err := os.ReadFile(srv.configPath())
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{
		"mode": "raw", "raw": string(raw)+"\n[brain.api.new]\nbase_url='https://example.com/v1'\napi_key_env='NEW_KEY'\n",
		"updates": []secretUpdate{{Key: "NEW_KEY", Action: "set", Value: "new-secret-value"}},
	}
	resp, body := doReq(t, http.MethodPut, ts.URL+"/api/config", req, auth, nil)
	var saved wake.PublishResult
	if resp.StatusCode != 200 || json.Unmarshal(body, &saved) != nil || saved.OpID == "" || saved.Gen != 17 || saved.RestartNeeded || bytes.Contains(body, []byte("new-secret-value")) {
		t.Fatal("paired save failed or secret exposed")
	}
	resp, body = doReq(t, http.MethodGet, ts.URL+"/api/publication?op_id="+saved.OpID, nil, auth, nil)
	if resp.StatusCode != 200 || calls.Load() != 1 || !bytes.Contains(body, []byte(`"applied":true`)) {
		t.Fatal("query failed or replayed save")
	}
}

func TestPatrolRolloutFormRoundTrip(t *testing.T) {
	c := config.Defaults()
	c.Identity.SelfQQ, c.Identity.MaintainerQQ = 10001, 10002
	c.Brain.ChatCheckIsolatedChats = nil
	ensureNonNilConfigFields(&c)
	if c.Brain.ChatCheckIsolatedChats == nil {
		t.Fatal("群聊列表应编码为空数组")
	}
	c.Brain.ChatCheckIsolatedChats = []string{" qq:g:12345 ", "qq:g:12345", ""}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	got, toml, err := parseAndValidateConfigReq(configMutationReq{Mode: "structured", Config: raw})
	if err != nil || !bytes.Contains(toml, []byte("chat_check_isolated_chats")) ||
		len(got.Brain.ChatCheckIsolatedChats) != 1 || got.Brain.ChatCheckIsolatedChats[0] != "qq:g:12345" {
		t.Fatal(got.Brain.ChatCheckIsolatedChats, err)
	}
}

func TestMemoryDisclosureConfigRoundTrip(t *testing.T) {
	srv, ts, _ := setupTestWebUI(t)
	auth := map[string]string{"Authorization": "Bearer " + srv.Token()}
	boot, sec, _, err := srv.pair().Load("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := &ops.Ops{Publication: func(_ context.Context, id string, query bool) wake.PublishResult {
		cfg, next, saved, err := srv.pair().Load(id)
		cold := config.ColdFields(boot, cfg, sec, next)
		return wake.PublishResult{OpID: id, SavedID: saved, Applied: err == nil && saved == id,
			ColdFields: cold, RestartNeeded: len(cold) != 0}
	}}
	go func() { _ = o.ServeCtl(ctx, srv.sockPath(), fakeStatusSource{}) }()
	for deadline := time.Now().Add(2 * time.Second); ; {
		if _, err := os.Stat(srv.sockPath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ctl unavailable")
		}
		time.Sleep(10 * time.Millisecond)
	}
	url := ts.URL + "/api/config"
	resp, body := doReq(t, http.MethodGet, url, nil, auth, nil)
	var view struct {
		Config config.Config `json:"config"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &view) != nil {
		t.Fatal(string(body))
	}
	d := &view.Config.MemoryDisclosure
	if d.AutoEvolveEnabled || d.EvolveMinDaysL2 != 3 || d.EvolveMinDaysL3 != 7 || len(d.LockedPeople) != 0 {
		t.Fatal(d)
	}
	d.LockedPeople = []string{}
	empty := boot
	empty.MemoryDisclosure = *d
	if cold := config.ColdFields(boot, empty, sec, sec); len(cold) != 0 {
		t.Fatal(cold)
	}
	if d.FamiliarityHintsEnabled || d.CrossChatSharedEnabled || d.PersonFamiliarity == nil || d.ChatMaxLevel == nil {
		t.Fatal(d)
	}
	payload := map[string]any{"mode": "structured", "config": &view.Config}
	save := func() {
		t.Helper()
		resp, body := doReq(t, http.MethodPut, url, payload, auth, nil)
		var result struct {
			Applied bool     `json:"brain_reloaded"`
			Restart *bool    `json:"restart_needed"`
			Cold    []string `json:"cold_fields"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &result) != nil || !result.Applied ||
			result.Restart == nil || *result.Restart || len(result.Cold) != 0 {
			t.Fatal(string(body))
		}
	}
	save()
	if view.Config.Reflect.SummaryExtractMemories {
		t.Fatal("摘要沉淀应默认关闭")
	}
	view.Config.Reflect.SummaryExtractMemories = true
	save()
	saved, err := config.Load(srv.configPath())
	if err != nil || !saved.Reflect.SummaryExtractMemories {
		t.Fatal(saved.Reflect, err)
	}
	saved.Reflect.MinEpisodeMsgs++
	if cold := config.ColdFields(boot, saved, sec, sec); len(cold) != 1 || cold[0] != "reflect" {
		t.Fatal(cold)
	}
	view.Config.Reflect.SummaryExtractMemories = false
	save()
	d.FamiliarityHintsEnabled, d.CrossChatSharedEnabled = true, true
	d.PersonFamiliarity["qq:123"] = "L3"
	d.ChatMaxLevel["qq:g:456"] = "L2"
	d.AutoEvolveEnabled = true
	d.EvolveMinDaysL2, d.EvolveMinDaysL3 = 4, 9
	d.LockedPeople = []string{"qq:123", "qq:789"}
	save()
	cfg, err := config.Load(srv.configPath())
	got := cfg.MemoryDisclosure
	if !got.AutoEvolveEnabled || got.EvolveMinDaysL2 != 4 || got.EvolveMinDaysL3 != 9 ||
		len(got.LockedPeople) != 2 || got.LockedPeople[0] != "qq:123" || got.LockedPeople[1] != "qq:789" {
		t.Fatal(got)
	}
	if err != nil || !got.FamiliarityHintsEnabled || !got.CrossChatSharedEnabled ||
		got.PersonFamiliarity["qq:123"] != "L3" || got.ChatMaxLevel["qq:g:456"] != "L2" {
		t.Fatal(got, err)
	}
	d.EvolveMinDaysL2, d.EvolveMinDaysL3 = 0, 0
	save()
	defaulted, err := config.Load(srv.configPath())
	if err != nil || defaulted.MemoryDisclosure.EvolveMinDaysL2 != 3 || defaulted.MemoryDisclosure.EvolveMinDaysL3 != 7 {
		t.Fatal(defaulted.MemoryDisclosure, err)
	}
	for _, invalid := range []config.MemoryDisclosureConfig{
		{EvolveMinDaysL2: -1}, {EvolveMinDaysL2: 91, EvolveMinDaysL3: 100},
		{EvolveMinDaysL2: 1, EvolveMinDaysL3: 1}, {EvolveMinDaysL3: 181},
		{EvolveMinDaysL2: 8, EvolveMinDaysL3: 7},
		{LockedPeople: []string{"qq:0"}}, {LockedPeople: []string{"qq:g:456"}},
		{LockedPeople: []string{"qq:001"}}, {LockedPeople: []string{"123"}},
		{PersonFamiliarity: map[string]string{"qq:0": "L1"}},
		{PersonFamiliarity: map[string]string{"qq:123": "L4"}},
		{ChatMaxLevel: map[string]string{"qq:p:456": "L2"}},
		{ChatMaxLevel: map[string]string{"qq:g:456": "l3"}},
	} {
		*d = invalid
		resp, body = doReq(t, http.MethodPost, url+"/validate", payload, auth, nil)
		var check struct {
			Valid *bool `json:"valid"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &check) != nil || check.Valid == nil || *check.Valid {
			t.Fatal(string(body))
		}
		resp, body = doReq(t, http.MethodPut, url, payload, auth, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatal(string(body))
		}
	}
}

func TestStickerAPI(t *testing.T) {
	srv, ts, root := setupTestWebUI(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults()
	o := ops.New(db, nil, nil, nil, fakeStatusSource{}, core.Identity{}, cfg, nil, nil)
	dir := filepath.Join(root, "data", "stickers")
	o.RegisterStickers(sticker.New(db, dir, nil, cfg.Stickers, nil, nil))
	done := make(chan error, 1)
	go func() { done <- o.ServeCtl(ctx, srv.sockPath(), fakeStatusSource{}) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(srv.sockPath()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ctl.sock timeout")
		}
		time.Sleep(10*time.Millisecond)
	}
	url := ts.URL+"/api/stickers"
	auth := map[string]string{"Authorization": "Bearer "+srv.Token()}
	var img, body bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "../test.png")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(img.Bytes())
	form.WriteField("meaning", "开心")
	form.WriteField("tags", "笑")
	form.Close()
	req, err := http.NewRequest("POST", url, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", auth["Authorization"])
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result ops.StickerCtlResponse
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || !result.OK || result.Item == nil || result.Item.Source != "maintainer" {
		t.Fatal(result, err)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, ".upload-*")); len(files) != 0 {
		t.Fatal(files)
	}
	path := url+"/"+result.Item.ID
	if resp, _ := doReq(t, "GET", path+"/image", nil, nil, nil); resp.StatusCode != 401 {
		t.Fatal(resp.StatusCode)
	}
	if resp, data := doReq(t, "GET", path+"/image", nil, auth, nil); resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(data, img.Bytes()) {
		t.Fatal(resp.StatusCode, string(data))
	}
	if resp, data := doReq(t, "PATCH", path, map[string]string{"meaning":"新含义", "tags":"test", "ocr_text":"hi"}, auth, nil); resp.StatusCode != 200 {
		t.Fatal(string(data))
	}
	if resp, data := doReq(t, "PATCH", path, map[string]string{"ocr_text": "hello"}, auth, nil); resp.StatusCode != 200 || !strings.Contains(string(data), "新含义") {
		t.Fatal(string(data))
	}
	if resp, data := doReq(t, "GET", url+"?q=test", nil, auth, nil); resp.StatusCode != 200 || !strings.Contains(string(data), "新含义") || strings.Contains(string(data), "source_chat") {
		t.Fatal(string(data))
	}
	if resp, data := doReq(t, "DELETE", path, nil, auth, nil); resp.StatusCode != 200 {
		t.Fatal(string(data))
	}
	if resp, _ := doReq(t, "GET", path+"/image", nil, auth, nil); resp.StatusCode != 404 {
		t.Fatal(resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
