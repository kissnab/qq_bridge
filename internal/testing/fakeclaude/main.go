// fakeclaude 是测试用的假 claude（00 §11.3）：按脚本输出 stream-json，不连网、不花额度。
// 字段按真实 CLI 的样本（experiments/v0/fixtures/）。
//
// 环境变量：
//
//	FAKE_CLAUDE_SCRIPT  脚本文件（JSON），runs 按调用顺序依次使用
//	FAKE_CLAUDE_STATE   状态目录：调用计数，以及每次调用的参数（N.args）和 stdin（N.stdin）
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Run 是一次调用的脚本。
type Run struct {
	NoInit            bool              `json:"no_init"`
	SessionID         string            `json:"session_id"`
	APIKeySource      string            `json:"api_key_source"`
	MCPStatus         string            `json:"mcp_status"`
	Tools             []string          `json:"tools"`
	MemoryPaths       json.RawMessage   `json:"memory_paths"`
	AnalyticsDisabled *bool             `json:"analytics_disabled"`
	Assistant         []Assistant       `json:"assistant"`
	Events            []json.RawMessage `json:"events"`   // 原样输出，放在 assistant 之前
	SleepMS           int               `json:"sleep_ms"` // 输出 result 之前等待
	NoResult          bool              `json:"no_result"`
	ExitCode          int               `json:"exit_code"`
	Result            *Result           `json:"result"`
}

// Assistant 是一次模型请求。
type Assistant struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	Input      int64  `json:"input"`
	CacheWrite int64  `json:"cache_write"`
	CacheRead  int64  `json:"cache_read"`
	Output     int64  `json:"output"`
	ToolUse    bool   `json:"tool_use"`
}

// Result 是 result 事件。
type Result struct {
	Subtype        string   `json:"subtype"`
	IsError        bool     `json:"is_error"`
	TerminalReason string   `json:"terminal_reason"`
	APIErrorStatus *int     `json:"api_error_status"`
	APIError       string   `json:"api_error"`
	Errors         []string `json:"errors"`
	Text           string   `json:"text"`
	NumTurns       int      `json:"num_turns"`
	SessionID      string   `json:"session_id"`
}

type script struct {
	Runs []Run `json:"runs"`
}

func emit(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func main() {
	state := os.Getenv("FAKE_CLAUDE_STATE")
	var sc script
	if b, err := os.ReadFile(os.Getenv("FAKE_CLAUDE_SCRIPT")); err == nil {
		_ = json.Unmarshal(b, &sc)
	}
	n := 0
	if b, err := os.ReadFile(filepath.Join(state, "count")); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	_ = os.WriteFile(filepath.Join(state, "count"), []byte(strconv.Itoa(n+1)), 0o600)
	_ = os.WriteFile(filepath.Join(state, fmt.Sprintf("%d.args", n)), []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	env := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		env = append(env, k)
	}
	_ = os.WriteFile(filepath.Join(state, fmt.Sprintf("%d.env", n)), []byte(strings.Join(env, "\n")), 0o600)
	stdin, _ := io.ReadAll(os.Stdin)
	_ = os.WriteFile(filepath.Join(state, fmt.Sprintf("%d.stdin", n)), stdin, 0o600)
	if n >= len(sc.Runs) {
		fmt.Fprintln(os.Stderr, "fakeclaude: 脚本中没有第", n, "次调用")
		os.Exit(3)
	}
	r := sc.Runs[n]
	resume := ""
	for i, a := range os.Args {
		if a == "--resume" && i+1 < len(os.Args) {
			resume = os.Args[i+1]
		}
	}
	sid := r.SessionID
	if sid == "" {
		sid = resume
	}
	if sid == "" {
		sid = fmt.Sprintf("00000000-0000-4000-8000-%012d", n+1)
	}
	if !r.NoInit {
		if r.APIKeySource == "" {
			r.APIKeySource = "none"
		}
		if r.MCPStatus == "" {
			r.MCPStatus = "connected"
		}
		if r.MemoryPaths == nil {
			r.MemoryPaths = json.RawMessage(`{}`)
		}
		if r.AnalyticsDisabled == nil {
			t := true
			r.AnalyticsDisabled = &t
		}
		mcp := []map[string]string{}
		if len(r.Tools) > 0 || r.MCPStatus != "connected" {
			mcp = append(mcp, map[string]string{"name": "bridge", "status": r.MCPStatus, "source": "dynamic"})
		}
		tools := r.Tools
		if tools == nil {
			tools = []string{}
		}
		emit(map[string]any{"type": "system", "subtype": "init", "session_id": sid, "tools": tools, "mcp_servers": mcp,
			"apiKeySource": r.APIKeySource, "memory_paths": r.MemoryPaths, "analytics_disabled": *r.AnalyticsDisabled, "model": "fake"})
	}
	for _, ev := range r.Events {
		fmt.Println(string(ev))
	}
	var tot [4]int64
	seen := map[string]bool{}
	for i, a := range r.Assistant {
		if a.ID == "" {
			a.ID = fmt.Sprintf("msg_%d_%d", n, i)
		}
		if a.Model == "" {
			a.Model = "claude-opus-5-5"
		}
		content := []map[string]string{{"type": "text"}}
		if a.ToolUse {
			content = []map[string]string{{"type": "tool_use"}}
		}
		u := map[string]int64{"input_tokens": a.Input, "cache_creation_input_tokens": a.CacheWrite, "cache_read_input_tokens": a.CacheRead, "output_tokens": a.Output}
		emit(map[string]any{"type": "assistant", "session_id": sid, "message": map[string]any{"id": a.ID, "model": a.Model, "usage": u, "content": content}})
		if a.Model != "<synthetic>" && !seen[a.ID] { // 同一次请求会拆成多条消息，用量只算一次
			seen[a.ID] = true
			tot[0] += a.Input
			tot[1] += a.CacheWrite
			tot[2] += a.CacheRead
			tot[3] += a.Output
		}
	}
	if r.SleepMS > 0 {
		time.Sleep(time.Duration(r.SleepMS) * time.Millisecond)
	}
	if !r.NoResult {
		res := r.Result
		if res == nil {
			res = &Result{Subtype: "success", TerminalReason: "completed", Text: "[沉默]"}
		}
		if res.SessionID == "" {
			res.SessionID = sid
		}
		var text any = res.Text
		emit(map[string]any{"type": "result", "subtype": res.Subtype, "is_error": res.IsError, "terminal_reason": res.TerminalReason,
			"api_error_status": res.APIErrorStatus, "api_error": res.APIError, "errors": res.Errors, "num_turns": res.NumTurns,
			"session_id": res.SessionID, "result": text,
			"usage":      map[string]int64{"input_tokens": tot[0], "cache_creation_input_tokens": tot[1], "cache_read_input_tokens": tot[2], "output_tokens": tot[3]},
			"modelUsage": map[string]any{"claude-opus-5-5": map[string]int64{"inputTokens": tot[0], "cacheCreationInputTokens": tot[1], "cacheReadInputTokens": tot[2], "outputTokens": tot[3]}}})
	}
	os.Exit(r.ExitCode)
}
