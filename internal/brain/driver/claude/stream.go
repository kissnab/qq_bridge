package claude

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

type apiUsage struct {
	Input      int64 `json:"input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

func (u apiUsage) tokens() brain.Tokens {
	return brain.Tokens{Input: u.Input, CacheWrite: u.CacheWrite, CacheRead: u.CacheRead, Output: u.Output}
}

type mcpServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// event 是 Claude CLI 输出流中的一行 JSONL。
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
		Status   string   `json:"status"`
		ResetsAt int64    `json:"resetsAt"`
		Type     string   `json:"rateLimitType"`
		Util     *float64 `json:"utilization"`
		Windows  map[string]struct {
			Util     *float64 `json:"utilization"`
			ResetsAt int64    `json:"resetsAt"`
		} `json:"unifiedWindows"`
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

func (e event) modelUsage() brain.ModelUsage {
	out := brain.ModelUsage{}
	for model, raw := range e.ModelUsageRaw {
		var m struct {
			In  int64 `json:"inputTokens"`
			Out int64 `json:"outputTokens"`
			CR  int64 `json:"cacheReadInputTokens"`
			CW  int64 `json:"cacheCreationInputTokens"`
		}
		if json.Unmarshal(raw, &m) == nil {
			out[model] = brain.Tokens{Input: m.In, CacheWrite: m.CW, CacheRead: m.CR, Output: m.Out}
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

func (e event) rateLimitReport(raw []byte) brain.RateLimitReport {
	rep := brain.RateLimitReport{Raw: append(json.RawMessage(nil), raw...)}
	if e.RateLimitInfo != nil {
		rep.WindowName = e.RateLimitInfo.Type
		rep.Status = e.RateLimitInfo.Status
		rep.Utilization = e.RateLimitInfo.Util
		if e.RateLimitInfo.ResetsAt > 0 {
			rep.ResetsAt = time.Unix(e.RateLimitInfo.ResetsAt, 0)
		}
		if w, ok := e.RateLimitInfo.Windows[e.RateLimitInfo.Type]; ok && rep.Utilization == nil {
			rep.Utilization = w.Util
		}
		for name, w := range e.RateLimitInfo.Windows {
			if name == e.RateLimitInfo.Type {
				continue
			}
			var rt time.Time
			if w.ResetsAt > 0 {
				rt = time.Unix(w.ResetsAt, 0)
			}
			rep.SubWindows = append(rep.SubWindows, brain.RateLimitSubWindow{
				WindowName:  name,
				Utilization: w.Util,
				ResetsAt:    rt,
			})
		}
	}
	return rep
}
