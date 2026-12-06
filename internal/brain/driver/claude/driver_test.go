package claude_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/brain/driver/claude"
)

var fakeBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fakeclaude")
	if err != nil {
		panic(err)
	}
	fakeBin = filepath.Join(dir, "claude")
	out, err := exec.Command("go", "build", "-o", fakeBin, "github.com/kissnab/claude_bridge/internal/testing/fakeclaude").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type recUsage struct {
	mu          sync.Mutex
	delivering  []int
	cancelled   []int
	requests    []string
	retries     int
	ends        []brain.Tokens
	knowns      []bool
	corrections int
	failAt      int
	failCorr    bool
}

func (u *recUsage) MarkDelivering(_ context.Context, run int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.delivering = append(u.delivering, run)
	return nil
}

func (u *recUsage) CancelDelivering(_ context.Context, run int) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cancelled = append(u.cancelled, run)
	return nil
}

func (u *recUsage) Correction(context.Context, int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.corrections++
	if u.failCorr {
		return errors.New("校正额度不足")
	}
	return nil
}

func (u *recUsage) Request(_ context.Context, _ int, _, id string, _ brain.Tokens) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.requests = append(u.requests, id)
	if u.failAt > 0 && len(u.requests) >= u.failAt {
		return brain.ErrOverBudgetSignal
	}
	return nil
}

func (u *recUsage) Retry(context.Context, int) error {
	u.mu.Lock()
	u.retries++
	u.mu.Unlock()
	return nil
}

func (u *recUsage) RateLimit(context.Context, int, brain.RateLimitReport) {}

func (u *recUsage) RunEnd(_ context.Context, _ int, t brain.Tokens, _ brain.ModelUsage, known bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.ends = append(u.ends, t)
	u.knowns = append(u.knowns, known)
	return nil
}

func (u *recUsage) RunEndTotal(context.Context, int, string, brain.Tokens, bool) error { return nil }

type env struct {
	t     *testing.T
	state string
	drv   *claude.Driver
	eng   *brain.Engine
	usage *recUsage
}

func newEnv(t *testing.T, runs ...map[string]any) *env {
	t.Helper()
	return newEnvCfg(t, nil, runs...)
}

func newEnvCfg(t *testing.T, mod func(*claude.Config), runs ...map[string]any) *env {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	os.MkdirAll(state, 0o700)
	b, _ := json.Marshal(map[string]any{"runs": runs})
	scriptPath := filepath.Join(dir, "script.json")
	os.WriteFile(scriptPath, b, 0o600)
	os.MkdirAll(filepath.Join(dir, "ws"), 0o700)
	cfg := claude.Config{
		ClaudeBin:   fakeBin,
		WorkDir:     filepath.Join(dir, "ws"),
		ConfigDir:   filepath.Join(dir, "claude"),
		OAuthToken:  "tok",
		InitTimeout: 2 * time.Second,
		KillGrace:   200 * time.Millisecond,
		ExtraEnv:    []string{"FAKE_CLAUDE_SCRIPT=" + scriptPath, "FAKE_CLAUDE_STATE=" + state},
	}
	if mod != nil {
		mod(&cfg)
	}
	drv := claude.New(cfg)
	eng := brain.NewEngine(brain.EngineConfig{
		AttemptRoot: filepath.Join(dir, "wakes"),
		MinFixTime:  100 * time.Millisecond,
		GatewayURL:  "http://127.0.0.1:1/mcp",
		ToolTimeout: time.Second,
	}, brain.NewRegistry(drv))
	return &env{t: t, state: state, drv: drv, eng: eng, usage: &recUsage{}}
}

func (e *env) spec() brain.RunSpec {
	return brain.RunSpec{
		Provider:       "claude",
		Wak:            "wak_1",
		Att:            "att_1",
		Model:          "claude-opus-5-5",
		SystemPrompt:   []byte("系统"),
		Prompt:         []byte("你好"),
		Deadline:       time.Now().Add(10 * time.Second),
		MaxTurns:       8,
		ChineseContext: true,
		Usage:          e.usage,
	}
}

func (e *env) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(e.state, name))
	return string(b)
}

func ok(text string) map[string]any {
	return map[string]any{
		"assistant": []map[string]any{{"id": "m1", "input": 10, "output": 5}, {"id": "m1", "input": 10, "output": 5}},
		"result":    map[string]any{"subtype": "success", "terminal_reason": "completed", "text": text, "num_turns": 1},
	}
}

func TestRunSuccess(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "should-not-leak")
	e := newEnv(t, ok("好呀\n[引用 m3] 对"))
	res := e.eng.Run(context.Background(), e.spec())
	if !res.OK || len(res.Reply.Messages) != 2 || res.ClaudeSessionID == "" {
		t.Fatalf("%+v", res)
	}
	if len(e.usage.requests) != 1 {
		t.Fatalf("requests %v（同一 message.id 只计一次）", e.usage.requests)
	}
	if len(e.usage.ends) != 1 || e.usage.ends[0].Output != 5 || !e.usage.knowns[0] {
		t.Fatalf("ends %v knowns %v", e.usage.ends, e.usage.knowns)
	}
	if strings.Contains(e.file("0.env"), "ANTHROPIC_API_KEY") {
		t.Fatal("ANTHROPIC_API_KEY 进入了子进程环境")
	}
	args := e.file("0.args")
	for _, want := range []string{"--tools\n\n", "--system-prompt-file", "--setting-sources\nproject", "--max-turns\n8"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args missing %q:\n%s", want, args)
		}
	}
	if e.file("0.stdin") != "你好" {
		t.Fatal("prompt not via stdin")
	}
}

func TestFormatFix(t *testing.T) {
	e := newEnv(t, ok("[沉默]\n其实想说"), ok("好"))
	res := e.eng.Run(context.Background(), e.spec())
	if !res.OK || len(res.Runs) != 2 || res.Runs[0].InvalidRule != "silent_and_messages" {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(e.file("1.args"), "--resume\n"+res.Runs[0].SessionID) || e.file("1.stdin") != brain.FormatFixPrompt {
		t.Fatalf("fix run args/stdin wrong")
	}
}

func TestFormatFixNeedsReservation(t *testing.T) {
	e := newEnv(t, ok("[沉默]\n其实想说"), ok("好"))
	e.usage.failCorr = true
	res := e.eng.Run(context.Background(), e.spec())
	if e.usage.corrections != 1 || len(res.Runs) != 1 || res.OK {
		t.Fatalf("correction=%d runs=%d ok=%v", e.usage.corrections, len(res.Runs), res.OK)
	}
}

func TestFormatFixGated(t *testing.T) {
	e := newEnv(t, ok("[沉默]\n其实想说"), ok("好"))
	spec := e.spec()
	spec.BeforeFix = func(context.Context) error { return errors.New("WAKE_PAUSED") }
	res := e.eng.Run(context.Background(), spec)
	if res.OK || res.ErrorClass != brain.ErrGated || len(res.Runs) != 1 || !strings.Contains(res.Runs[0].LocalStop, "WAKE_PAUSED") {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(filepath.Join(e.state, "1.args")); err == nil {
		t.Fatal("fix run started")
	}
}

func TestFormatFixToolUse(t *testing.T) {
	fix := ok("好")
	fix["assistant"] = []map[string]any{{"id": "m9", "tool_use": true}}
	fix["sleep_ms"] = 3000
	e := newEnv(t, ok("[沉默]\n其实想说"), fix)
	res := e.eng.Run(context.Background(), e.spec())
	if res.OK || res.ErrorClass != brain.ErrInvalidOutput || res.FailedRun != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestErrorClasses(t *testing.T) {
	s401 := 401
	cases := []struct {
		name  string
		run   map[string]any
		want  brain.ErrorClass
		tools []string
	}{
		{"auth", map[string]any{"events": []json.RawMessage{json.RawMessage(`{"type":"system","subtype":"api_retry","error_status":401,"error":"authentication_failed"}`)},
			"assistant": []map[string]any{{"model": "<synthetic>"}},
			"result":    map[string]any{"subtype": "success", "is_error": true, "terminal_reason": "api_error", "api_error_status": s401, "text": "Invalid API key"}}, brain.ErrAuth, nil},
		{"session_lost", map[string]any{"no_init": true, "result": map[string]any{"subtype": "error_during_execution", "is_error": true,
			"errors": []string{"No conversation found with session ID: x"}}}, brain.ErrSessionLost, nil},
		{"output_cap", map[string]any{"result": map[string]any{"subtype": "success", "is_error": true, "terminal_reason": "api_error", "api_error": "max_output_tokens", "text": "x"}}, brain.ErrOutputCap, nil},
		{"api_key", map[string]any{"api_key_source": "ANTHROPIC_API_KEY", "sleep_ms": 3000}, brain.ErrConfig, nil},
		{"mcp", map[string]any{"mcp_status": "failed", "sleep_ms": 3000}, brain.ErrMCPUnavailable, []string{"history_search"}},
		{"memory", map[string]any{"memory_paths": json.RawMessage(`{"auto":"/x"}`), "sleep_ms": 3000}, brain.ErrConfig, nil},
		{"crash", map[string]any{"no_result": true, "exit_code": 1}, brain.ErrCrash, nil},
		{"rejected", map[string]any{"events": []json.RawMessage{json.RawMessage(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected"}}`)},
			"result": map[string]any{"subtype": "success", "is_error": true, "terminal_reason": "api_error", "text": "x"}}, brain.ErrRateLimited, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, c.run)
			sp := e.spec()
			sp.Tools = c.tools
			res := e.eng.Run(context.Background(), sp)
			if res.OK || res.ErrorClass != c.want {
				t.Fatalf("got %s want %s (%+v)", res.ErrorClass, c.want, res.Runs)
			}
		})
	}
}

func TestDeadline(t *testing.T) {
	run := ok("好")
	run["sleep_ms"] = 5000
	e := newEnv(t, run)
	sp := e.spec()
	sp.Deadline = time.Now().Add(300 * time.Millisecond)
	start := time.Now()
	res := e.eng.Run(context.Background(), sp)
	if res.ErrorClass != brain.ErrTimeout || time.Since(start) > 3*time.Second {
		t.Fatalf("%s after %v", res.ErrorClass, time.Since(start))
	}
}

func TestBeforeDeliverFails(t *testing.T) {
	e := newEnv(t, ok("好"))
	sp := e.spec()
	sp.BeforeDeliver = func(context.Context, int) error { return errors.New("db down") }
	res := e.eng.Run(context.Background(), sp)
	if res.ErrorClass != brain.ErrDeliveryRecordFailed || res.Runs[0].Delivered || e.file("count") != "" {
		t.Fatalf("%+v count=%q", res, e.file("count"))
	}
}

func TestSpawnFailed(t *testing.T) {
	e := newEnvCfg(t, func(c *claude.Config) { c.ClaudeBin = "/nonexistent/claude" })
	res := e.eng.Run(context.Background(), e.spec())
	if res.ErrorClass != brain.ErrSpawnFailed || res.Runs[0].Delivered || len(e.usage.cancelled) != 1 {
		t.Fatalf("%+v cancelled=%v", res, e.usage.cancelled)
	}
}

func TestOverBudget(t *testing.T) {
	run := ok("好")
	run["assistant"] = []map[string]any{{"id": "a"}, {"id": "b"}}
	run["sleep_ms"] = 3000
	e := newEnv(t, run)
	e.usage.failAt = 2
	res := e.eng.Run(context.Background(), e.spec())
	if res.ErrorClass != brain.ErrOverBudget || !res.UsageUnknown() {
		t.Fatalf("%+v", res)
	}
}

func TestProxyDown(t *testing.T) {
	e := newEnvCfg(t, func(c *claude.Config) {
		c.ProxyCheck = func(context.Context) error { return errors.New("down") }
	}, ok("好"))
	delivered := false
	sp := e.spec()
	sp.BeforeDeliver = func(context.Context, int) error { delivered = true; return nil }
	res := e.eng.Run(context.Background(), sp)
	if res.ErrorClass != brain.ErrProxyUnavailable || delivered {
		t.Fatalf("%+v delivered=%v", res, delivered)
	}
}
