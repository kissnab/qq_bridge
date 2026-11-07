package brain

import (
	"encoding/json"
	"strings"
)

// Tokens 是一次请求或一段运行的用量（00 §6.5）。输入侧三项：输入、缓存写入、缓存读取。
type Tokens struct {
	Input      int64 `json:"input"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
	Output     int64 `json:"output"`
}

// Add 返回两者之和。
func (t Tokens) Add(o Tokens) Tokens {
	return Tokens{t.Input + o.Input, t.CacheWrite + o.CacheWrite, t.CacheRead + o.CacheRead, t.Output + o.Output}
}

// Sub 返回差值。
func (t Tokens) Sub(o Tokens) Tokens {
	return Tokens{t.Input - o.Input, t.CacheWrite - o.CacheWrite, t.CacheRead - o.CacheRead, t.Output - o.Output}
}

// InputSide 是输入侧合计。
func (t Tokens) InputSide() int64 { return t.Input + t.CacheWrite + t.CacheRead }

// ModelUsage 是会话累计、按模型分开的用量（result.modelUsage）。
type ModelUsage map[string]Tokens

type apiUsage struct {
	Input      int64 `json:"input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

func (u apiUsage) tokens() Tokens { return Tokens{u.Input, u.CacheWrite, u.CacheRead, u.Output} }

type mcpServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// event 是输出流中的一行。只解码需要的字段。
type event struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`

	// system/init
	SessionID         string          `json:"session_id"`
	Tools             []string        `json:"tools"`
	MCPServers        []mcpServer     `json:"mcp_servers"`
	APIKeySource      string          `json:"apiKeySource"`
	MemoryPaths       json.RawMessage `json:"memory_paths"`
	AnalyticsDisabled *bool           `json:"analytics_disabled"`

	// assistant
	Message *struct {
		ID      string   `json:"id"`
		Model   string   `json:"model"`
		Usage   apiUsage `json:"usage"`
		Content []struct {
			Type string `json:"type"`
		} `json:"content"`
	} `json:"message"`

	// system/api_retry
	ErrorStatus *int   `json:"error_status"`
	Error       string `json:"error"`

	// rate_limit_event
	RateLimitInfo *struct {
		Status string `json:"status"`
	} `json:"rate_limit_info"`

	// result
	IsError        *bool                      `json:"is_error"`
	TerminalReason string                     `json:"terminal_reason"`
	APIErrorStatus *int                       `json:"api_error_status"`
	APIError       string                     `json:"api_error"`
	Errors         []string                   `json:"errors"`
	NumTurns       int                        `json:"num_turns"`
	Result         *string                    `json:"result"`
	Usage          *apiUsage                  `json:"usage"`
	ModelUsageRaw  map[string]json.RawMessage `json:"modelUsage"`
}

// memoryEmpty 判断 memory_paths 是否为空（T-35：关闭自动记忆后为空）。
func (e event) memoryEmpty() bool {
	s := strings.TrimSpace(string(e.MemoryPaths))
	return s == "" || s == "null" || s == "{}" || s == "[]"
}

func (e event) modelUsage() ModelUsage {
	out := ModelUsage{}
	for model, raw := range e.ModelUsageRaw {
		var m struct {
			In  int64 `json:"inputTokens"`
			Out int64 `json:"outputTokens"`
			CR  int64 `json:"cacheReadInputTokens"`
			CW  int64 `json:"cacheCreationInputTokens"`
		}
		if json.Unmarshal(raw, &m) == nil {
			out[model] = Tokens{Input: m.In, CacheWrite: m.CW, CacheRead: m.CR, Output: m.Out}
		}
	}
	return out
}

func (e event) hasToolUse() bool {
	if e.Message == nil {
		return false
	}
	for _, c := range e.Message.Content {
		if c.Type == "tool_use" {
			return true
		}
	}
	return false
}
