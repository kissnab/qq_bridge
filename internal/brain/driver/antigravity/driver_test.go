package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

func writeFakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-agy.sh")
	if err := os.WriteFile(p, []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInvokeSuccessAndIsolation(t *testing.T) {
	dump := filepath.Join(t.TempDir(), "dump.txt")
	bin := writeFakeAgy(t, `
echo "ARGS:$*" > "`+dump+`"
IFS= read -r line || true
echo "IN:$line" >> "`+dump+`"
echo '{"event":"init","conversation_id":"conv-123","init":{"cwd":"'$PWD'","tools":["mcp__bridge__history_search"],"permission_mode":"request-review","agent":"qq"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"你"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"好"}}'
echo '{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS","response":"你好","duration_seconds":1.2,"num_turns":1,"usage":{"input_tokens":100,"output_tokens":20,"thinking_tokens":5,"cache_read_tokens":40,"total_tokens":120}}}'
`)
	attDir := t.TempDir()
	authHome := filepath.Join(t.TempDir(), "auth")
	drv := New(Config{
		Bin:        bin,
		AuthHome:   authHome,
		ProxyCheck: func(context.Context) error { return nil },
	})
	defer drv.Close()
	if err := drv.ReadyCheck(); err != nil {
		t.Fatalf("ReadyCheck: %v", err)
	}

	delivered := false
	res := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir:     attDir,
		RunNo:          0,
		Kind:           "main",
		Model:          "gemini-4-neon-low",
		SystemPrompt:   []byte("你是A小姐"),
		Prompt:         []byte("打个招呼"),
		Deadline:       time.Now().Add(10 * time.Second),
		NoPersist:      true,
		MCPServerURL:   "http://127.0.0.1:9999/mcp",
		MCPBearerToken: "secret-tok",
		MCPTimeout:     30 * time.Second,
		AllowedTools:   []string{"history_search"},
		BeforeDeliver: func(context.Context, int) error {
			delivered = true
			return nil
		},
	}, nil)

	if !delivered || !res.Delivered {
		t.Fatalf("expected delivered=true, got %v/%v", delivered, res.Delivered)
	}
	if res.ErrorClass != brain.ErrNone {
		t.Fatalf("unexpected error: %v (%s)", res.ErrorClass, res.LocalStop)
	}
	if res.ExternalSessionID != "conv-123" || res.Text != "你好" || res.NumTurns != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !res.UsageKnown || res.Usage.Input != 100 || res.Usage.Output != 20 || res.Usage.CacheRead != 40 {
		t.Fatalf("unexpected usage: known=%v %+v", res.UsageKnown, res.Usage)
	}
	// 确认 --agent qq 对应的 agent.md 已写入（tools: []），临时 settings 和 mcp_config 已清理
	agentPath := filepath.Join(attDir, ".agents", "agents", "qq", "agent.md")
	b, err := os.ReadFile(agentPath)
	if err != nil || !strings.Contains(string(b), "tools: []") || !strings.Contains(string(b), "你是A小姐") {
		t.Fatalf("agent.md mismatch: %q %v", string(b), err)
	}
	if _, err := os.Stat(filepath.Join(attDir, ".agents", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("mcp_config.json should be removed after invoke")
	}
	if _, err := os.Stat(filepath.Join(attDir, "r0.agy-settings.json")); !os.IsNotExist(err) {
		t.Fatalf("agy-settings.json should be removed after invoke")
	}
	dumpBytes, _ := os.ReadFile(dump)
	if !strings.Contains(string(dumpBytes), "--agent qq") ||
		!strings.Contains(string(dumpBytes), "--model gemini-4-neon-low") ||
		!strings.Contains(string(dumpBytes), "打个招呼") {
		t.Fatalf("unexpected dump: %s", string(dumpBytes))
	}
}

func TestInvokeErrorClassificationAndMissingUsage(t *testing.T) {
	cases := []struct {
		name      string
		stdout    string
		stderr    string
		wantClass brain.ErrorClass
		wantKnown bool
	}{
		{
			name:      "auth_required_stderr",
			stderr:    "Error: authentication required. Please sign in.",
			wantClass: brain.ErrAuth,
		},
		{
			name:      "rate_limited",
			stdout:    `{"event":"result","result":{"status":"ERROR","error":"429 RESOURCE_EXHAUSTED quota exceeded"}}`,
			wantClass: brain.ErrRateLimited,
		},
		{
			name:      "invalid_model",
			stdout:    `{"event":"result","result":{"status":"ERROR","error":"invalid model selection: foo is not recognized as a known model"}}`,
			wantClass: brain.ErrConfig,
		},
		{
			name:      "missing_usage_stays_unknown",
			stdout:    `{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"ok","num_turns":1}}`,
			wantClass: brain.ErrNone,
			wantKnown: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var script strings.Builder
			script.WriteString("IFS= read -r _ || true\n")
			if tc.stdout != "" {
				script.WriteString("printf '%s\\n' '" + tc.stdout + "'\n")
			}
			if tc.stderr != "" {
				script.WriteString("printf '%s\\n' '" + tc.stderr + "' >&2\nexit 1\n")
			}
			bin := writeFakeAgy(t, script.String())
			drv := New(Config{Bin: bin, ProxyCheck: func(context.Context) error { return nil }})
			defer drv.Close()
			res := drv.Invoke(context.Background(), brain.InvokeRequest{
				AttemptDir: t.TempDir(),
				RunNo:      0,
				Kind:       "main",
				NoPersist:  true,
				Prompt:     []byte("hi"),
				Deadline:   time.Now().Add(5 * time.Second),
			}, nil)
			if res.ErrorClass != tc.wantClass {
				t.Fatalf("got class %v, want %v (stop=%q)", res.ErrorClass, tc.wantClass, res.LocalStop)
			}
			if res.UsageKnown != tc.wantKnown {
				t.Fatalf("got UsageKnown=%v, want %v", res.UsageKnown, tc.wantKnown)
			}
		})
	}
}

func TestWriteSettingsPermissions(t *testing.T) {
	drv := New(Config{Bin: "agy"})
	defer drv.Close()
	p := filepath.Join(t.TempDir(), "s.json")
	if err := drv.writeSettings(p, "", brain.InvokeRequest{AllowedTools: []string{"history_search", "web_search"}}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	b, _ := os.ReadFile(p)
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	perms := got["permissions"].(map[string]any)
	allow := perms["allow"].([]any)
	if len(allow) != 2 || allow[0] != "mcp(bridge/history_search)" || allow[1] != "mcp(bridge/web_search)" {
		t.Fatalf("unexpected allow: %v", allow)
	}
	deny := perms["deny"].([]any)
	if len(deny) < 6 {
		t.Fatalf("expected all builtin tools denied, got %v", deny)
	}
}

// TestAntigravityResumedStepUsageMapping 验收 API-01 / R1：
// 回放 §8.1 真实热轮双步样本（Step 4 5076/9660/427 + Step 6 2281/13147/306 + 累计 result.usage），
// 断言当轮增量精准等于 Tokens{Input:7357, CacheRead:22807, Output:733}，不被累计值放大、也不二次扣减 CacheRead；
// 并验证续接轮缺失任意步 usage 时严禁回退使用累计 result.usage。
func TestAntigravityResumedStepUsageMapping(t *testing.T) {
	t.Run("complete_resumed_steps", func(t *testing.T) {
		bin := writeFakeAgy(t, `
IFS= read -r _ || true
echo '{"event":"init","conversation_id":"conv-hot","init":{"model":"gemini-4-neon-medium"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":2,"state":"DONE","step_type":"user_input"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":4,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":5076,"output_tokens":427,"thinking_tokens":280,"cache_read_tokens":9660,"total_tokens":5503}}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":5,"state":"DONE","step_type":"tool","tool_name":"mcp__bridge__history_search"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":6,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":2281,"output_tokens":306,"thinking_tokens":286,"cache_read_tokens":13147,"total_tokens":2587}}}'
echo '{"event":"result","result":{"conversation_id":"conv-hot","status":"SUCCESS","response":"ok","num_turns":2,"usage":{"input_tokens":19556,"output_tokens":1436,"thinking_tokens":1242,"cache_read_tokens":22807,"total_tokens":20992}}}'
`)
		drv := New(Config{Bin: bin, ProxyCheck: func(context.Context) error { return nil }})
		defer drv.Close()
		res := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir:        t.TempDir(),
			RunNo:             0,
			Kind:              "main",
			ExternalSessionID: "conv-hot",
			NoPersist:         true,
			Prompt:            []byte("turn 2"),
			Deadline:          time.Now().Add(5 * time.Second),
		}, nil)
		if res.ErrorClass != brain.ErrNone || !res.UsageKnown {
			t.Fatalf("expected success with UsageKnown=true, got err=%v known=%v", res.ErrorClass, res.UsageKnown)
		}
		want := brain.Tokens{Input: 7357, CacheWrite: 0, CacheRead: 22807, Output: 733}
		if res.Usage != want {
			t.Fatalf("usage mismatch: got %+v, want %+v", res.Usage, want)
		}
	})

	t.Run("missing_step_usage_forbids_cumulative_fallback", func(t *testing.T) {
		bin := writeFakeAgy(t, `
IFS= read -r _ || true
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":4,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":5076,"output_tokens":427,"cache_read_tokens":9660,"total_tokens":5503}}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-hot","step_index":6,"state":"DONE","step_type":"agent_response"}}'
echo '{"event":"result","result":{"conversation_id":"conv-hot","status":"SUCCESS","response":"ok","num_turns":2,"usage":{"input_tokens":19556,"output_tokens":1436,"cache_read_tokens":22807,"total_tokens":20992}}}'
`)
		drv := New(Config{Bin: bin, ProxyCheck: func(context.Context) error { return nil }})
		defer drv.Close()
		res := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir:        t.TempDir(),
			RunNo:             0,
			Kind:              "main",
			ExternalSessionID: "conv-hot",
			NoPersist:         true,
			Prompt:            []byte("turn 2"),
			Deadline:          time.Now().Add(5 * time.Second),
		}, nil)
		if res.ErrorClass != brain.ErrNone {
			t.Fatalf("unexpected err: %v", res.ErrorClass)
		}
		if res.UsageKnown {
			t.Fatalf("expected UsageKnown=false when one step lacks usage, got true (%+v)", res.Usage)
		}
		if res.Usage.Input != 5076 || res.Usage.CacheRead != 9660 || res.Usage.Output != 427 {
			t.Fatalf("expected partial observed delta without cumulative fallback, got %+v", res.Usage)
		}
	})
}

// TestAntigravityPartialStepStreamDrop 验收 API-05：
// 续接轮收到第 1 步 step_update(DONE).usage 后中途断流无终态 result，
// 断言 Delivered=true、UsageKnown=false，并经 Engine + Ledger 核对 reservation_runs 与保守结算。
func TestAntigravityPartialStepStreamDrop(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	bin := writeFakeAgy(t, `
IFS= read -r _ || true
echo '{"event":"init","conversation_id":"conv-drop","init":{"model":"gemini-4-neon-low"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-drop","step_index":4,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":5076,"output_tokens":427,"cache_read_tokens":9660,"total_tokens":5503}}}'
exit 1
`)
	drv := New(Config{Bin: bin, ProxyCheck: func(context.Context) error { return nil }})
	defer drv.Close()

	ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
	tr, err := ledger.BeginFor(ctx, "antigravity", "att_drop_1", usage.ScopeMention, 2000, false)
	if err != nil {
		t.Fatalf("ledger.BeginFor: %v", err)
	}
	var resv store.Reservation
	var ok bool
	if err := db.Write(ctx, func(tx *store.Tx) error {
		var rerr error
		resv, ok, rerr = tx.GetReservation(ctx, "att_drop_1")
		return rerr
	}); err != nil || !ok {
		t.Fatalf("GetReservation: ok=%v err=%v", ok, err)
	}

	eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
	res := eng.Run(ctx, brain.RunSpec{
		Provider:     "antigravity",
		Wak:          "wak_drop",
		Att:          "att_drop_1",
		Model:        "gemini-4-neon-low",
		ResumeID:     "conv-drop",
		SystemPrompt: []byte("你是A小姐"),
		Prompt:       []byte("hello"),
		Deadline:     time.Now().Add(5 * time.Second),
		MaxTurns:     2,
		Usage:        tr,
		Raw:          true,
	})

	if !res.Delivered() {
		t.Fatalf("expected Delivered=true")
	}
	if !res.UsageUnknown() {
		t.Fatalf("expected UsageUnknown=true on partial step stream drop, runs=%+v", res.Runs)
	}
	if res.ErrorClass != brain.ErrCrash {
		t.Fatalf("expected ErrCrash, got %v", res.ErrorClass)
	}
	if len(res.Runs) != 1 || res.Runs[0].UsageKnown || res.Runs[0].Usage.Input != 5076 {
		t.Fatalf("unexpected run record: %+v", res.Runs)
	}

	var runs []store.ReservationRun
	if err := db.Write(ctx, func(tx *store.Tx) error {
		var rerr error
		runs, rerr = tx.ReservationRuns(ctx, "att_drop_1")
		return rerr
	}); err != nil {
		t.Fatalf("ReservationRuns: %v", err)
	}
	if len(runs) != 1 || !runs[0].Delivered || runs[0].UsageKnown {
		t.Fatalf("expected reservation_runs delivered=true usage_known=false, got %+v", runs)
	}

	if err := tr.Settle(ctx); err != nil {
		t.Fatalf("tr.Settle: %v", err)
	}
	s, ok, err := db.GetSettlement(ctx, "att_drop_1")
	if err != nil || !ok {
		t.Fatalf("GetSettlement: ok=%v err=%v", ok, err)
	}
	if !s.Unknown || s.Weighted != resv.Total {
		t.Fatalf("expected conservative settlement unknown=true weighted=%d, got %+v", resv.Total, s)
	}
}

// TestPersistentWorkerPoolReuseInvalidationAndLRU 验证常驻进程池的复用、提示词/工具变更淘汰、LRU 与空闲回收。
func TestPersistentWorkerPoolReuseInvalidationAndLRU(t *testing.T) {
	// 模拟真实 agy --input-format stream-json --output-format stream-json：
	// 循环逐行读取 stdin，每行输出一个携带 $$（PID）与轮次计数的 result，直到 stdin 关闭。
	bin := writeFakeAgy(t, `
conv=""
for ((i=1; i<=$#; i++)); do
  arg="${!i}"
  if [ "$arg" = "--conversation" ]; then
    j=$((i+1))
    conv="${!j}"
  fi
done
if [ -z "$conv" ]; then
  conv="conv-$$"
fi
turn=0
while IFS= read -r line; do
  turn=$((turn+1))
  if [ "$turn" -eq 1 ]; then
    echo "{\"event\":\"init\",\"conversation_id\":\"$conv\",\"init\":{\"agent\":\"qq\"}}"
  fi
  echo "{\"event\":\"step_update\",\"step_update\":{\"conversation_id\":\"$conv\",\"step_index\":$((turn*2)),\"state\":\"DONE\",\"step_type\":\"agent_response\",\"usage\":{\"input_tokens\":100,\"output_tokens\":20,\"cache_read_tokens\":$((turn*50)),\"total_tokens\":120}}}"
  echo "{\"event\":\"result\",\"result\":{\"conversation_id\":\"$conv\",\"status\":\"SUCCESS\",\"response\":\"pid=$$ turn=$turn\",\"num_turns\":$turn,\"usage\":{\"input_tokens\":$((turn*100)),\"output_tokens\":$((turn*20)),\"cache_read_tokens\":$((turn*50)),\"total_tokens\":$((turn*120))}}}"
done
`)

	drv := New(Config{
		Bin:        bin,
		MaxWorkers: 2,
		IdleTTL:    250 * time.Millisecond,
		ProxyCheck: func(context.Context) error { return nil },
	})
	defer drv.Close()

	invoke := func(sess, model, sys string, tools []string) brain.InvokeResult {
		t.Helper()
		res := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir:        t.TempDir(),
			RunNo:             0,
			Kind:              "main",
			Model:             model,
			ExternalSessionID: sess,
			SystemPrompt:      []byte(sys),
			Prompt:            []byte("ping"),
			Deadline:          time.Now().Add(5 * time.Second),
			MCPServerURL:      "http://127.0.0.1:1/mcp",
			MCPBearerToken:    "tok",
			AllowedTools:      tools,
		}, nil)
		if res.ErrorClass != brain.ErrNone {
			t.Fatalf("invoke failed: %v (%s)", res.ErrorClass, res.LocalStop)
		}
		return res
	}

	// 1. 首轮冷启
	r1 := invoke("", "m1", "sys-v1", []string{"history_search"})
	if !strings.Contains(r1.Text, "turn=1") || r1.ExternalSessionID == "" {
		t.Fatalf("unexpected r1: %+v", r1)
	}
	pid1 := strings.Fields(r1.Text)[0]

	// 2. 同会话、同模型、同 SystemPrompt、工具子集 → 复用同一常驻进程（同一 PID，turn=2）
	r2 := invoke(r1.ExternalSessionID, "m1", "sys-v1", nil)
	if !strings.HasPrefix(r2.Text, pid1+" turn=2") {
		t.Fatalf("expected warm reuse on %s turn=2, got %q", pid1, r2.Text)
	}
	// 确认热轮仅计本轮 step_update 增量（100/20），不是累计 result.usage（200/40）
	if !r2.UsageKnown || r2.Usage.Input != 100 || r2.Usage.Output != 20 {
		t.Fatalf("expected per-turn step delta 100/20, got known=%v %+v", r2.UsageKnown, r2.Usage)
	}

	// 3. SystemPrompt 变更 → 自动淘汰旧常驻进程并拉起新进程续接同会话
	r3 := invoke(r1.ExternalSessionID, "m1", "sys-v2", []string{"history_search"})
	pid3 := strings.Fields(r3.Text)[0]
	if pid3 == pid1 || !strings.Contains(r3.Text, "turn=1") || r3.ExternalSessionID != r1.ExternalSessionID {
		t.Fatalf("expected fresh worker on prompt change, old=%s got=%q sess=%s", pid1, r3.Text, r3.ExternalSessionID)
	}

	// 4. 请求工具超出常驻进程工具集 → 淘汰旧进程重建
	r4 := invoke(r1.ExternalSessionID, "m1", "sys-v2", []string{"history_search", "web_search"})
	pid4 := strings.Fields(r4.Text)[0]
	if pid4 == pid3 || !strings.Contains(r4.Text, "turn=1") {
		t.Fatalf("expected fresh worker on tool expansion, old=%s got=%q", pid3, r4.Text)
	}

	// 5. LRU 容量上限（MaxWorkers=2）：再启动 2 个新会话，空闲数应始终 <= 2
	rA := invoke("", "m1", "sys-a", nil)
	rB := invoke("", "m1", "sys-b", nil)
	if rA.ExternalSessionID == rB.ExternalSessionID {
		t.Fatalf("expected distinct sessions")
	}
	idle, active := drv.pool.stats()
	if idle != 2 || active != 0 {
		t.Fatalf("expected idle=2 active=0 after LRU eviction, got idle=%d active=%d", idle, active)
	}

	// 6. 空闲超时回收（IdleTTL=250ms）
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		idle, _ = drv.pool.stats()
		if idle == 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if idle != 0 {
		t.Fatalf("expected idle workers reaped after IdleTTL, still have %d", idle)
	}
}

// TestPersistentMCPProxyTokenRotationAndFormatFix 验证本地 MCP 代理的按轮次令牌轮换、轮末清空与 format_fix 禁工具隔离。
func TestPersistentMCPProxyTokenRotationAndFormatFix(t *testing.T) {
	var mu sync.Mutex
	var gotAuths []string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer gw.Close()

	// 模拟 agy 读取 .agents/mcp_config.json 中的本地代理地址与 workerSecret，并在每轮向其发一次 HTTP 请求。
	bin := writeFakeAgy(t, `
cfg=".agents/mcp_config.json"
url=$(sed -n 's/.*"serverUrl":"\([^"]*\)".*/\1/p' "$cfg")
auth=$(sed -n 's/.*"Authorization":"\([^"]*\)".*/\1/p' "$cfg")
conv="conv-mcp-$$"
turn=0
while IFS= read -r line; do
  turn=$((turn+1))
  if [ "$turn" -eq 1 ]; then
    echo "{\"event\":\"init\",\"conversation_id\":\"$conv\",\"init\":{\"agent\":\"qq\"}}"
  fi
  code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: $auth" -X POST "$url" -d '{}' || echo "000")
  if [[ "$line" == *"TRIGGER_TOOL_EVENT"* ]]; then
    echo "{\"event\":\"step_update\",\"step_update\":{\"conversation_id\":\"$conv\",\"step_index\":10,\"state\":\"ACTIVE\",\"step_type\":\"tool\",\"tool_name\":\"mcp__bridge__history_search\"}}"
  fi
  echo "{\"event\":\"step_update\",\"step_update\":{\"conversation_id\":\"$conv\",\"step_index\":$((turn*2)),\"state\":\"DONE\",\"step_type\":\"agent_response\",\"usage\":{\"input_tokens\":50,\"output_tokens\":10,\"cache_read_tokens\":0,\"total_tokens\":60}}}"
  echo "{\"event\":\"result\",\"result\":{\"conversation_id\":\"$conv\",\"status\":\"SUCCESS\",\"response\":\"pid=$$ http=$code\",\"num_turns\":$turn}}"
done
`)

	drv := New(Config{
		Bin:        bin,
		ProxyCheck: func(context.Context) error { return nil },
	})
	defer drv.Close()

	// Turn 1: tok-1
	r1 := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir:     t.TempDir(),
		RunNo:          0,
		Kind:           "main",
		Model:          "m1",
		SystemPrompt:   []byte("sys"),
		Prompt:         []byte("turn1"),
		Deadline:       time.Now().Add(5 * time.Second),
		MCPServerURL:   gw.URL + "/mcp",
		MCPBearerToken: "tok-1",
		MCPTimeout:     5 * time.Second,
		AllowedTools:   []string{"history_search"},
	}, nil)
	if r1.ErrorClass != brain.ErrNone || !strings.Contains(r1.Text, "http=200") {
		t.Fatalf("turn1 failed: %+v", r1)
	}
	pid1 := strings.Fields(r1.Text)[0]

	// Turn 2: 同常驻进程，令牌轮换为 tok-2
	r2 := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir:        t.TempDir(),
		RunNo:             0,
		Kind:              "main",
		Model:             "m1",
		ExternalSessionID: r1.ExternalSessionID,
		SystemPrompt:      []byte("sys"),
		Prompt:            []byte("turn2"),
		Deadline:          time.Now().Add(5 * time.Second),
		MCPServerURL:      gw.URL + "/mcp",
		MCPBearerToken:    "tok-2",
		MCPTimeout:        5 * time.Second,
		AllowedTools:      []string{"history_search"},
	}, nil)
	if r2.ErrorClass != brain.ErrNone || !strings.HasPrefix(r2.Text, pid1+" http=200") {
		t.Fatalf("turn2 expected same worker %s with http=200, got %+v", pid1, r2)
	}

	// 验证轮间空闲时 proxy 已 Clear()（发请求直接 403；错误密钥直接 401）
	drv.pool.mu.Lock()
	var idleProxy *mcpProxy
	if len(drv.pool.idle) == 1 {
		idleProxy = drv.pool.idle[0].proxy
	}
	drv.pool.mu.Unlock()
	if idleProxy == nil {
		t.Fatalf("expected 1 idle worker with mcpProxy")
	}
	req401, _ := http.NewRequest(http.MethodPost, idleProxy.URL(), nil)
	req401.Header.Set("Authorization", "Bearer wrong-secret")
	resp401, err := http.DefaultClient.Do(req401)
	if err != nil {
		t.Fatal(err)
	}
	resp401.Body.Close()
	if resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong secret, got %d", resp401.StatusCode)
	}
	req403, _ := http.NewRequest(http.MethodPost, idleProxy.URL(), nil)
	req403.Header.Set("Authorization", "Bearer "+idleProxy.Secret())
	resp403, err := http.DefaultClient.Do(req403)
	if err != nil {
		t.Fatal(err)
	}
	resp403.Body.Close()
	if resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 while idle, got %d", resp403.StatusCode)
	}

	// Turn 3: format_fix 复用同常驻进程，但 mcpProxy 置 allowMCP=false 返回 403，且工具事件触发停止并销毁常驻进程
	r3 := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir:        t.TempDir(),
		RunNo:             1,
		Kind:              "format_fix",
		Model:             "m1",
		ExternalSessionID: r1.ExternalSessionID,
		SystemPrompt:      []byte("sys"),
		Prompt:            []byte("TRIGGER_TOOL_EVENT"),
		Deadline:          time.Now().Add(5 * time.Second),
		MCPServerURL:      gw.URL + "/mcp",
		MCPBearerToken:    "tok-3",
		MCPTimeout:        5 * time.Second,
		AllowedTools:      []string{"history_search"},
	}, nil)
	if r3.ErrorClass != brain.ErrInvalidOutput || r3.LocalStop != "tool_in_format_fix" {
		t.Fatalf("expected tool_in_format_fix ErrInvalidOutput, got class=%v stop=%q", r3.ErrorClass, r3.LocalStop)
	}
	if idle, active := drv.pool.stats(); idle != 0 || active != 0 {
		t.Fatalf("expected dirty worker destroyed after stop, got idle=%d active=%d", idle, active)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotAuths) != 2 || gotAuths[0] != "Bearer tok-1" || gotAuths[1] != "Bearer tok-2" {
		t.Fatalf("expected exactly [Bearer tok-1, Bearer tok-2] forwarded to gateway, got %v", gotAuths)
	}
}

// TestProxyBlipDoesNotMisclassifyAsAuth 验证代理瞬断/超时校验失败不会误打成 ErrAuth。
func TestProxyBlipDoesNotMisclassifyAsAuth(t *testing.T) {
	cases := []struct {
		name      string
		stderr    string
		proxyErr  error
		wantClass brain.ErrorClass
	}{
		{
			name:      "auth_timeout_with_proxy_down",
			stderr:    "Error: authentication required. Run 'agy' to log in, then retry.\nerror: authentication failed or timed out",
			proxyErr:  errors.New("proxy connect EOF"),
			wantClass: brain.ErrProxyUnavailable,
		},
		{
			name:      "auth_timeout_transient_blip_recovered",
			stderr:    "Error: authentication required. Run 'agy' to log in, then retry.\nerror: authentication failed or timed out",
			proxyErr:  nil,
			wantClass: brain.ErrTimeout,
		},
		{
			name:      "eof_eligibility_with_proxy_down",
			stderr:    "eligibility check failed: Post https://www.googleapis.com/: EOF",
			proxyErr:  errors.New("dial tcp: connection refused"),
			wantClass: brain.ErrProxyUnavailable,
		},
		{
			name:      "real_auth_error_with_proxy_up",
			stderr:    "Error: authentication required. Please sign in.",
			proxyErr:  nil,
			wantClass: brain.ErrAuth,
		},
		{
			name:      "auth_error_when_proxy_actually_down",
			stderr:    "Error: authentication required. Please sign in.",
			proxyErr:  errors.New("proxy unreachable"),
			wantClass: brain.ErrProxyUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := writeFakeAgy(t, fmt.Sprintf("IFS= read -r _ || true\nprintf '%%s\\n' %q >&2\nexit 1\n", tc.stderr))
			calls := 0
			drv := New(Config{
				Bin: bin,
				ProxyCheck: func(context.Context) error {
					calls++
					// 第 1 次在 Invoke 入口预检放行，模拟请求发出后代理才抖动；第 2 次在 classify 复核时返回 tc.proxyErr
					if calls == 1 {
						return nil
					}
					return tc.proxyErr
				},
			})
			defer drv.Close()
			res := drv.Invoke(context.Background(), brain.InvokeRequest{
				AttemptDir: t.TempDir(),
				RunNo:      0,
				Kind:       "main",
				NoPersist:  true,
				Prompt:     []byte("hi"),
				Deadline:   time.Now().Add(5 * time.Second),
			}, nil)
			if res.ErrorClass != tc.wantClass {
				t.Fatalf("got %v, want %v (calls=%d)", res.ErrorClass, tc.wantClass, calls)
			}
		})
	}
}

// TestAntigravityReplayIsolationAndAuthSeed 回归 C02：
// 回放使用隔离 ConfigDir/WorkDir 与 NoPersist：
// 1) 子进程 HOME=ConfigDir、PWD=WorkDir；
// 2) 自动从正式 AuthHome 同步最小 OAuth 凭证文件（0600），不复制正式会话历史，不写回正式 AuthHome；
// 3) 生产驱动常驻池计数不变。
func TestAntigravityReplayIsolationAndAuthSeed(t *testing.T) {
	prodHome := t.TempDir()
	// 放置正式凭证文件与正式会话文件
	tokenRel := filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token")
	prodConvRel := filepath.Join(".gemini", "antigravity-cli", "conversations", "prod.json")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(prodHome, tokenRel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodHome, tokenRel), []byte("oauth-token-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(prodHome, prodConvRel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodHome, prodConvRel), []byte(`{"prod":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	probeOut := filepath.Join(t.TempDir(), "probe.txt")
	bin := writeFakeAgy(t, `
while IFS= read -r line; do
  if [ ! -f "$HOME/.gemini/antigravity-cli/antigravity-oauth-token" ]; then
    echo "missing auth token in $HOME" >&2
    exit 1
  fi
  mkdir -p "$HOME/.gemini/antigravity-cli/conversations"
  case "$line" in
    *replay*) echo '{"replay":true}' > "$HOME/.gemini/antigravity-cli/conversations/replay.json" ;;
    *) echo '{"prod":true}' > "$HOME/.gemini/antigravity-cli/conversations/prod-run.json" ;;
  esac
  printf 'HOME=%s\nPWD=%s\nTOKEN=%s\n' "$HOME" "$PWD" "$(cat "$HOME/.gemini/antigravity-cli/antigravity-oauth-token")" > "`+probeOut+`"
  echo '{"event":"init","conversation_id":"conv-iso","init":{"agent":"qq"}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"conv-iso","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"ok","usage":{"input_tokens":10,"output_tokens":5}}}'
  echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"conv-iso","response":"ok","num_turns":1}}'
done
`)
	// 生产驱动先预热 1 个常驻 worker
	prodDrv := New(Config{Bin: bin, AuthHome: prodHome})
	defer prodDrv.Close()
	rProd := prodDrv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m1",
		SystemPrompt: []byte("sys"), Prompt: []byte("prod"), Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if rProd.ErrorClass != brain.ErrNone {
		t.Fatalf("prod warmup failed: %+v", rProd)
	}
	if prodDrv.PoolSize() != 1 {
		t.Fatalf("expected prod pool size 1, got %d", prodDrv.PoolSize())
	}

	// 回放驱动（独立实例 DisablePool=true，隔离 ConfigDir/WorkDir + NoPersist=true）
	replayConfigDir := filepath.Join(t.TempDir(), "replay-home")
	replayWorkDir := filepath.Join(t.TempDir(), "replay-ws")
	replayDrv := New(Config{Bin: bin, AuthHome: prodHome, DisablePool: true})
	defer replayDrv.Close()

	rRep := replayDrv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m1",
		NoPersist: true, ConfigDir: replayConfigDir, WorkDir: replayWorkDir,
		SystemPrompt: []byte("replay-sys"), Prompt: []byte("replay"), Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if rRep.ErrorClass != brain.ErrNone {
		t.Fatalf("replay invoke failed: %+v", rRep)
	}
	if prodDrv.PoolSize() != 1 || replayDrv.PoolSize() != 0 {
		t.Fatalf("pool sizes changed: prod=%d replay=%d", prodDrv.PoolSize(), replayDrv.PoolSize())
	}
	gotProbe, err := os.ReadFile(probeOut)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotProbe), "HOME="+replayConfigDir) ||
		!strings.Contains(string(gotProbe), "PWD="+replayWorkDir) ||
		!strings.Contains(string(gotProbe), "TOKEN=oauth-token-secret") {
		t.Fatalf("unexpected isolated probe:\n%s", string(gotProbe))
	}
	// 正式会话文件不得拷贝到回放目录；回放会话文件不得写入正式 AuthHome
	if _, err := os.Stat(filepath.Join(replayConfigDir, prodConvRel)); !os.IsNotExist(err) {
		t.Fatalf("prod conversation leaked into replayConfigDir")
	}
	if _, err := os.Stat(filepath.Join(prodHome, ".gemini", "antigravity-cli", "conversations", "replay.json")); !os.IsNotExist(err) {
		t.Fatalf("replay conversation leaked into prodHome")
	}
	if fi, err := os.Stat(filepath.Join(replayConfigDir, tokenRel)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("synced token missing or bad perms: err=%v mode=%v", err, fi)
	}
}

// TestPersistentStdinBlockedHonorsDeadline 回归 C03：
// 假 agy 永不读取 stdin，传入超出内核管道缓冲的大输入；
// 断言在截止时间到期后立刻退出返回 ErrTimeout、子进程组被回收且账本正常结算。
func TestPersistentStdinBlockedHonorsDeadline(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "blocked.pid")
	bin := writeFakeAgy(t, `
echo $$ > "`+pidFile+`"
exec sleep 30
`)
	drv := New(Config{Bin: bin, AuthHome: t.TempDir(), InitTimeout: 5 * time.Second, KillGrace: 100 * time.Millisecond})
	defer drv.Close()

	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
	resv, err := ledger.BeginFor(context.Background(), "antigravity", "att_c03", usage.ScopeMention, 2000, false)
	if err != nil {
		t.Fatal(err)
	}

	eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
	bigPrompt := []byte(strings.Repeat("A", 512<<10)) // 512KB > Linux pipe buffer (64KB)
	start := time.Now()
	res := eng.Run(context.Background(), brain.RunSpec{
		Provider:     "antigravity",
		Wak:          "wak_c03",
		Att:          "att_c03",
		Model:        "m1",
		SystemPrompt: []byte("sys"),
		Prompt:       bigPrompt,
		Deadline:     time.Now().Add(400 * time.Millisecond),
		MaxTurns:     2,
		Raw:          true,
		Usage:        resv,
	})
	elapsed := time.Since(start)
	if res.ErrorClass != brain.ErrTimeout {
		t.Fatalf("expected ErrTimeout, got %v (runs=%+v)", res.ErrorClass, res.Runs)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("blocked stdin took too long to abort: %v", elapsed)
	}
	if err := resv.Settle(context.Background()); err != nil {
		t.Fatalf("ledger settle failed: %v", err)
	}
	if drv.PoolSize() != 0 {
		t.Fatalf("failed worker should not stay in pool, got %d", drv.PoolSize())
	}
	// 验证子进程已退出回收
	if b, err := os.ReadFile(pidFile); err == nil {
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
			deadline := time.Now().Add(1 * time.Second)
			for time.Now().Before(deadline) {
				if syscall.Kill(pid, 0) != nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if syscall.Kill(pid, 0) == nil {
				t.Fatalf("blocked child pid %d still alive after timeout", pid)
			}
		}
	}
}

// TestAntigravityMaxTurnsOneShotAndPersistent 回归 C06：
// 1) 单次进程 MaxTurns=1 遇到工具调用时立即中止返回 ErrMaxTurns；
// 2) 常驻热复用第 1 轮 MaxTurns=3（1 次工具 + 1 次回复）成功入池，
//    第 2 轮复用同一常驻进程且收紧 MaxTurns=1，遇到工具调用时立即中止返回 ErrMaxTurns 且销毁不回池。
func TestAntigravityMaxTurnsOneShotAndPersistent(t *testing.T) {
	t.Run("one_shot_max_turns_1_with_tool", func(t *testing.T) {
		bin := writeFakeAgy(t, `
IFS= read -r _ || true
echo '{"event":"init","conversation_id":"conv-mt1","init":{"agent":"qq"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-mt1","step_index":1,"state":"DONE","step_type":"tool"}}'
sleep 5
echo '{"event":"step_update","step_update":{"conversation_id":"conv-mt1","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"should-not-reach"}}'
echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"conv-mt1","response":"should-not-reach","num_turns":2}}'
`)
		drv := New(Config{Bin: bin, AuthHome: t.TempDir(), KillGrace: 100 * time.Millisecond})
		defer drv.Close()
		res := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m1",
			NoPersist: true, MaxTurns: 1, Prompt: []byte("hi"), Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		if res.ErrorClass != brain.ErrMaxTurns {
			t.Fatalf("expected ErrMaxTurns, got %+v", res)
		}
	})

	t.Run("persistent_second_turn_smaller_max_turns", func(t *testing.T) {
		counterFile := filepath.Join(t.TempDir(), "turn.cnt")
		bin := writeFakeAgy(t, `
n=0
while IFS= read -r line; do
  n=$((n+1))
  echo "$n" >> "`+counterFile+`"
  if [ "$n" -eq 1 ]; then
    echo '{"event":"init","conversation_id":"conv-pmt","init":{"agent":"qq"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"conv-pmt","step_index":1,"state":"DONE","step_type":"tool"}}'
    echo '{"event":"step_update","step_update":{"conversation_id":"conv-pmt","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"first-ok","usage":{"input_tokens":50,"output_tokens":10}}}'
    echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"conv-pmt","response":"first-ok","num_turns":2}}'
  else
    echo '{"event":"step_update","step_update":{"conversation_id":"conv-pmt","step_index":3,"state":"DONE","step_type":"tool"}}'
    sleep 5
    echo '{"event":"step_update","step_update":{"conversation_id":"conv-pmt","step_index":4,"state":"DONE","step_type":"agent_response","text_delta":"second-should-stop"}}'
    echo '{"event":"result","result":{"status":"SUCCESS","conversation_id":"conv-pmt","response":"second-should-stop","num_turns":4}}'
  fi
done
`)
		drv := New(Config{Bin: bin, AuthHome: t.TempDir(), KillGrace: 100 * time.Millisecond})
		defer drv.Close()

		// 第 1 轮：MaxTurns=3，1 次工具 + 1 次回复允许成功并入池
		r1 := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m1",
			SystemPrompt: []byte("sys"), Prompt: []byte("turn1"),
			MaxTurns: 3, Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		if r1.ErrorClass != brain.ErrNone || r1.Text != "first-ok" {
			t.Fatalf("turn 1 failed: %+v", r1)
		}
		if drv.PoolSize() != 1 {
			t.Fatalf("expected worker pooled after turn 1, got %d", drv.PoolSize())
		}

		// 第 2 轮：复用同一个常驻进程，但收紧 MaxTurns=1，遇到工具调用立即 ErrMaxTurns
		r2 := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m1",
			ExternalSessionID: r1.ExternalSessionID,
			SystemPrompt:      []byte("sys"), Prompt: []byte("turn2"),
			MaxTurns: 1, Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		if r2.ErrorClass != brain.ErrMaxTurns {
			t.Fatalf("turn 2 expected ErrMaxTurns, got %+v", r2)
		}
		if drv.PoolSize() != 0 {
			t.Fatalf("expected stopped worker evicted from pool, got %d", drv.PoolSize())
		}
		cntBytes, _ := os.ReadFile(counterFile)
		if strings.TrimSpace(string(cntBytes)) != "1\n2" {
			t.Fatalf("expected persistent worker reused for turn 2 (turns 1,2), got:\n%s", string(cntBytes))
		}
	})
}
