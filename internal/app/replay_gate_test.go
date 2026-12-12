package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/replay"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func boolPtr(v bool) *bool { return &v }

func TestReplayGateHonoursPause(t *testing.T) {
	e := start(t)
	if err := e.a.Wake.Pause(e.ctx, wake.Forever, "review"); err != nil {
		t.Fatal(err)
	}
	if why := replayGate(e.ctx, e.a); why == "" {
		t.Fatal("全局暂停已经生效，但回放闸门仍然放行")
	}
}

// TestAppDisallowProdBlocksProdAllowsReplay 回归 C01 复核关闭条件：
// 完整 app.Build 启动路径下，活动端点 A 为 allow_prod=false：
// 1) 生产聊天被拦截、上游零请求，同时产生独立 brain_prod_disabled 告警但不把 A 写入 config_error；
// 2) 健康 A 在回放闸门（全局与候选级）均放行，可用于离线回放；
// 3) 切换到允许生产的健康端点 B 后 brain_prod_disabled 告警自动解决；
// 4) 若 A 出现真实认证/代理/限流故障，候选级回放闸门仍正确阻断。
func TestAppDisallowProdBlocksProdAllowsReplay(t *testing.T) {
	var callsA atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"r1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	dir, err := os.MkdirTemp("", "cb-c01")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	idPath := filepath.Join(dir, "base.md")
	if err := os.WriteFile(idPath, []byte("你是 A 小姐。"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data, cfg.Paths.Identity = dir, idPath
	cfg.OneBot.URL = f.URL()
	cfg.OneBot.ReconnectMin.Duration = 20 * time.Millisecond
	cfg.OneBot.ReconnectMax.Duration = 50 * time.Millisecond
	cfg.Brain.Provider = "api:a"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"a": {Dialect: "openai", BaseURL: srvA.URL, ProbeURL: srvA.URL, APIKeyEnv: "KEY_A", AllowProd: boolPtr(false), Proxy: "direct", ModelChat: "m-a"},
		"b": {Dialect: "openai", BaseURL: srvB.URL, ProbeURL: srvB.URL, APIKeyEnv: "KEY_B", AllowProd: boolPtr(true), Proxy: "direct", ModelChat: "m-b"},
	}

	sec := config.Secrets{
		OneBotToken: config.NewSecret("tok"),
		APIKeys: map[string]config.Secret{
			"KEY_A": config.NewSecret("sk-a"),
			"KEY_B": config.NewSecret("sk-b"),
		},
	}
	a, err := Build(ctx, cfg, sec, nil, WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done; a.Close() })
	go func() { a.Run(ctx); close(done) }()
	e := &env{t: t, ctx: ctx, fake: f, a: a}
	e.wait(func() bool { st, _, _, _ := a.DB.ChannelState(ctx); return st == "online" })

	// 1) 告警独立展示，但不污染 BrainStates
	alerts, err := a.DB.OpenAlerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundProdAlert := false
	for _, al := range alerts {
		if al.Type == "brain_prod_disabled" {
			foundProdAlert = true
		}
		if al.Type == "brain_config_error" {
			t.Fatalf("allow_prod=false must not write brain_config_error, got alerts: %+v", alerts)
		}
	}
	if !foundProdAlert {
		t.Fatalf("expected brain_prod_disabled alert on startup, got %+v", alerts)
	}
	psA, err := a.Wake.BrainStates().GetProvider(ctx, "api:a")
	if err != nil || psA.State != wake.BrainHealthy {
		t.Fatalf("expected healthy provider state for api:a, got %+v err=%v", psA, err)
	}

	// 2) 健康 A 仍可用于离线回放（全局与候选闸门均放行）
	if why := replayGate(ctx, a); why != "" {
		t.Fatalf("expected replayGate open for healthy allow_prod=false provider, got %q", why)
	}
	if why := replayCandidateGate(ctx, a, "api:a"); why != "" {
		t.Fatalf("expected replayCandidateGate open for healthy api:a, got %q", why)
	}

	// 3) 正式聊天消息进入后，api:a 收到 0 次上游请求
	f.Push(f.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	time.Sleep(400 * time.Millisecond)
	if got := callsA.Load(); got != 0 {
		t.Fatalf("expected 0 prod requests to allow_prod=false api:a, got %d", got)
	}

	// 4) 切换到健康 B 后，brain_prod_disabled 自动解除，且健康 A 依然可作回放候选
	if _, err := a.Runtime.Switch(ctx, "api:b", wake.ModelOverrides{}, true, "test"); err != nil {
		t.Fatalf("switch to api:b failed: %v", err)
	}
	e.wait(func() bool {
		as, _ := a.DB.OpenAlerts(ctx)
		for _, al := range as {
			if al.Type == "brain_prod_disabled" {
				return false
			}
		}
		return true
	})
	if why := replayCandidateGate(ctx, a, "api:a"); why != "" {
		t.Fatalf("after switching to api:b, healthy api:a should remain replayable, got %q", why)
	}

	// 5) 真实故障（按严重度升序 limited → proxy_down → auth_failed）各自生效并正确阻断回放候选
	for _, fault := range []string{wake.BrainLimited, wake.BrainProxyDown, wake.BrainAuthFailed} {
		if err := a.DB.Write(ctx, func(tx *store.Tx) error {
			return a.Wake.BrainStates().ReportProvider(ctx, tx, "api:a", fault, "real_fault", time.Now().Add(time.Minute))
		}); err != nil {
			t.Fatalf("ReportProvider(%s) failed: %v", fault, err)
		}
		ps, err := a.Wake.BrainStates().GetProvider(ctx, "api:a")
		if err != nil {
			t.Fatalf("GetProvider after %s failed: %v", fault, err)
		}
		if ps.State != fault {
			t.Fatalf("expected api:a state %s, got %s", fault, ps.State)
		}
		if why := replayCandidateGate(ctx, a, "api:a"); why == "" {
			t.Fatalf("expected replayCandidateGate to block api:a on fault %s", fault)
		}
	}
}

// TestReplayClaudeFormatFixKeepsIsolatedSession 回归 C02 复核关闭条件：
// 走完整 app.Build + Replay.StartRun 入口运行 Claude 候选：
// 1) 首段返回无效格式、未传 --no-session-persistence，把会话保存在隔离的 CLAUDE_CONFIG_DIR；
// 2) 第二段用 --resume 在同一隔离目录中校验首段会话存在并校正成功；
// 3) 生产空间 data/claude 目录未被写入。
func TestReplayClaudeFormatFixKeepsIsolatedSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	dir, err := os.MkdirTemp("", "cb-c02")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	idPath := filepath.Join(dir, "base.md")
	if err := os.WriteFile(idPath, []byte("你是 A 小姐。"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 模拟真实 claude CLI：
	// - 若收到 --no-session-persistence 则不写会话文件；
	// - 首段返回无效回复（空文本），把会话文件落到 $CLAUDE_CONFIG_DIR/session-<id>.ok；
	// - 第二段收到 --resume <id> 时要求 $CLAUDE_CONFIG_DIR/session-<id>.ok 存在，存在才返回合法回复。
	scriptPath := filepath.Join(dir, "fake-claude-resume.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
no_persist=0
resume_id=""
prev=""
for arg in "$@"; do
  if [ "$arg" = "--no-session-persistence" ]; then
    no_persist=1
  elif [ "$prev" = "--resume" ]; then
    resume_id="$arg"
  fi
  prev="$arg"
done
cat >/dev/null
if [ -z "$resume_id" ]; then
  sid="sess-replay-c02"
  if [ "$no_persist" -eq 0 ] && [ -n "${CLAUDE_CONFIG_DIR:-}" ]; then
    mkdir -p "$CLAUDE_CONFIG_DIR"
    printf 'ok' > "$CLAUDE_CONFIG_DIR/session-$sid.ok"
  fi
  echo '{"type":"system","subtype":"init","session_id":"'"$sid"'","apiKeySource":"none","memory_paths":{},"analytics_disabled":true,"model":"fake","tools":["mcp__bridge__history_search","mcp__bridge__memory_search","mcp__bridge__memory_save","mcp__bridge__memory_grant_request","mcp__bridge__memory_grant_confirm","mcp__bridge__memory_grant_revoke","mcp__bridge__note_save","mcp__bridge__view_image"],"mcp_servers":[{"name":"bridge","status":"connected","source":"dynamic"}]}'
  echo '{"type":"assistant","message":{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":10}}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$sid"'","terminal_reason":"completed","result":"[沉默]\n不应该和正文混在一起","num_turns":1,"usage":{"input_tokens":100,"output_tokens":10},"modelUsage":{"claude-sonnet-5-5":{"inputTokens":100,"outputTokens":10}}}'
else
  if [ -z "${CLAUDE_CONFIG_DIR:-}" ] || [ ! -f "$CLAUDE_CONFIG_DIR/session-$resume_id.ok" ]; then
    echo "session $resume_id not found in CLAUDE_CONFIG_DIR=${CLAUDE_CONFIG_DIR:-}" >&2
    exit 1
  fi
  echo '{"type":"system","subtype":"init","session_id":"'"$resume_id"'","apiKeySource":"none","memory_paths":{},"analytics_disabled":true,"model":"fake","tools":["mcp__bridge__history_search","mcp__bridge__memory_search","mcp__bridge__memory_save","mcp__bridge__memory_grant_request","mcp__bridge__memory_grant_confirm","mcp__bridge__memory_grant_revoke","mcp__bridge__note_save","mcp__bridge__view_image"],"mcp_servers":[{"name":"bridge","status":"connected","source":"dynamic"}]}'
  echo '{"type":"assistant","message":{"id":"m2","model":"claude-sonnet-5-5","usage":{"input_tokens":120,"output_tokens":15}}}'
  echo '{"type":"result","subtype":"success","is_error":false,"session_id":"'"$resume_id"'","terminal_reason":"completed","result":"校正后的正常回复","num_turns":2,"usage":{"input_tokens":120,"output_tokens":15},"modelUsage":{"claude-sonnet-5-5":{"inputTokens":220,"outputTokens":25}}}'
fi
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data, cfg.Paths.Identity = dir, idPath
	cfg.Brain.ClaudeBin = scriptPath
	cfg.OneBot.URL = f.URL()
	cfg.OneBot.ReconnectMin.Duration = 20 * time.Millisecond
	cfg.OneBot.ReconnectMax.Duration = 50 * time.Millisecond

	a, err := Build(ctx, cfg, config.Secrets{
		OneBotToken:    config.NewSecret("tok"),
		ClaudeToken:    config.NewSecret("x"),
		ClaudeIssuedAt: time.Now().Format("2006-01-02"),
	}, nil, WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done; a.Close() })
	go func() { a.Run(ctx); close(done) }()
	e := &env{t: t, ctx: ctx, fake: f, a: a}
	e.wait(func() bool { st, _, _, _ := a.DB.ChannelState(ctx); return st == "online" })

	// 导入一条样例并确认
	f.SetForward("fw-c02", []map[string]any{
		{"time": 1000, "sender": map[string]any{"user_id": 1, "nickname": "甲"}, "message": []any{fk.Text("在吗？")}},
		{"time": 1001, "sender": map[string]any{"user_id": 2, "nickname": "乙"}, "message": []any{fk.Text("今天吃什么？")}},
	})
	if _, err := a.Replay.Start(ctx, "c02-sample"); err != nil {
		t.Fatal(err)
	}
	a.Replay.Forward(ctx, "fw-c02")
	if _, err := a.Replay.End(ctx); err != nil {
		t.Fatal(err)
	}
	samples, err := store.List[store.Sample](ctx, a.DB, "", 0, "")
	if err != nil || len(samples) != 1 {
		t.Fatalf("expected 1 sample, got %d err=%v", len(samples), err)
	}
	smpID := samples[0].ID
	_ = a.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.SamplePoint](ctx, tx, "smp_id = ?", smpID)
		return err
	})
	if _, err := a.Replay.Point(ctx, smpID, 2, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Replay.Approve(ctx, smpID); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Replay.StartRun(ctx, []string{smpID}, []string{"claude:sonnet"}, nil, replay.RunOptions{}); err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	a.Replay.Wait()

	items, err := store.List[store.ReplayItem](ctx, a.DB, "", 0, "")
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 replay item, got %d err=%v", len(items), err)
	}
	it := items[0]
	if it.State != "done" || !it.MainInvalid || !it.Fixed || it.Reply != "校正后的正常回复" {
		b, _ := json.Marshal(it)
		t.Fatalf("expected Claude format_fix recovery in replay, got %s", string(b))
	}

	// 验证生产 claude 目录未被写入任何回放会话文件
	prodClaudeDir := filepath.Join(dir, "claude")
	if entries, err := os.ReadDir(prodClaudeDir); err == nil {
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), "session-") {
				t.Fatalf("replay session leaked into production claude dir: %s", ent.Name())
			}
		}
	}
}
