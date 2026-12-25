package webui

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/kissnab/claude_bridge/internal/ops"
)

// ModelOption 表示下拉框中的一个模型选项。
type ModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

func defaultModelCatalog() map[string][]ModelOption {
	return map[string][]ModelOption{
		"antigravity": {
			{ID: "gemini-4-neon-low", Label: "Gemini 4 Neon (Low)"},
			{ID: "gemini-4-neon-medium", Label: "Gemini 4 Neon (Medium)"},
			{ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"},
			{ID: "gemini-4-neon-xhigh", Label: "Gemini 4 Neon (XHigh)"},
			{ID: "gemini-4-hydrogen-low", Label: "Gemini 4 Hydrogen (Low)"},
			{ID: "gemini-4-hydrogen-medium", Label: "Gemini 4 Hydrogen (Medium)"},
			{ID: "gemini-4-hydrogen-high", Label: "Gemini 4 Hydrogen (High)"},
			{ID: "gemini-4-hydrogen-xhigh", Label: "Gemini 4 Hydrogen (XHigh)"},
			{ID: "gemini-4-carbon-low", Label: "Gemini 4 Carbon (Low)"},
			{ID: "gemini-4-carbon-medium", Label: "Gemini 4 Carbon (Medium)"},
			{ID: "gemini-4-carbon-high", Label: "Gemini 4 Carbon (High)"},
			{ID: "claude-opus-5-5-low", Label: "Claude Opus 5.5 (Low)"},
			{ID: "claude-opus-5-5-medium", Label: "Claude Opus 5.5 (Medium)"},
			{ID: "claude-opus-5-5-high", Label: "Claude Opus 5.5 (High)"},
			{ID: "claude-sonnet-5-5-low", Label: "Claude Sonnet 5.5 (Low)"},
			{ID: "claude-sonnet-5-5-medium", Label: "Claude Sonnet 5.5 (Medium)"},
			{ID: "claude-sonnet-5-5-high", Label: "Claude Sonnet 5.5 (High)"},
			{ID: "gemini-pro-orchestrator-neon", Label: "Orchestrator (Neon)"},
			{ID: "gemini-pro-orchestrator", Label: "Orchestrator (Carbon)"},
			{ID: "gemini-pro-orchestrator-argon", Label: "Orchestrator (Argon)"},
		},
		"claude": {
			{ID: "claude-opus-5-5", Label: "Claude Opus 5.5"},
			{ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5"},
			{ID: "claude-haiku-5-5", Label: "Claude Haiku 5.5"},
			{ID: "claude-opus-4-5", Label: "Claude Opus 4.5"},
			{ID: "claude-sonnet-4-5", Label: "Claude Sonnet 4.5"},
			{ID: "claude-haiku-4-5", Label: "Claude Haiku 4.5"},
		},
		"deepseek": {
			{ID: "deepseek-chat", Label: "DeepSeek Chat (V3)"},
			{ID: "deepseek-reasoner", Label: "DeepSeek Reasoner (R1)"},
		},
		"openai": {
			{ID: "gpt-4.1", Label: "GPT-4.1"},
			{ID: "gpt-4.1-mini", Label: "GPT-4.1 Mini"},
			{ID: "gpt-4.1-nano", Label: "GPT-4.1 Nano"},
			{ID: "gpt-4o", Label: "GPT-4o"},
			{ID: "gpt-4o-mini", Label: "GPT-4o Mini"},
			{ID: "o4-mini", Label: "o4-mini"},
		},
		"gemini-native": {
			{ID: "gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "gemini-2.5-flash-lite", Label: "Gemini 2.5 Flash-Lite"},
		},
		"gemini": {
			{ID: "gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "gemini-2.5-flash-lite", Label: "Gemini 2.5 Flash-Lite"},
		},
		"qwen": {
			{ID: "qwen-max", Label: "Qwen Max"},
			{ID: "qwen-plus", Label: "Qwen Plus"},
			{ID: "qwen-turbo", Label: "Qwen Turbo"},
			{ID: "qwen3-235b-a22b", Label: "Qwen3 235B"},
		},
		"openrouter": {
			{ID: "anthropic/claude-sonnet-4", Label: "Claude Sonnet 4"},
			{ID: "anthropic/claude-opus-4", Label: "Claude Opus 4"},
			{ID: "google/gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "google/gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "deepseek/deepseek-chat-v3-0324", Label: "DeepSeek V3"},
			{ID: "openai/gpt-4.1-mini", Label: "GPT-4.1 Mini"},
		},
		"custom": {
			{ID: "gpt-4o-mini", Label: "GPT-4o Mini"},
			{ID: "deepseek-chat", Label: "DeepSeek Chat"},
		},
	}
}

func (s *Server) handleGetModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"catalog": defaultModelCatalog(),
	})
}

func (s *Server) handleFetchModels(w http.ResponseWriter, r *http.Request) {
	var req ops.DiscoveryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, 400, "模型发现参数无效")
		return
	}
	raw, err := json.Marshal(req)
	if err != nil || len(raw) > 24<<10 {
		writeError(w, 400, "模型发现参数过长")
		return
	}
	resp, err := ops.CallCtl(s.sockPath(), []string{"__discover_models", string(raw)}, 15*time.Second)
	if err != nil || resp.Discovery == nil {
		writeError(w, 503, "bridge 离线或发现超时，已保留手工清单")
		return
	}
	if !resp.Discovery.OK {
		writeError(w, 502, resp.Discovery.Error)
		return
	}
	writeJSON(w, 200, resp.Discovery)
}
