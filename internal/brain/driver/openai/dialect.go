// Package openai 实现基于 OpenAI Chat Completions 协议的原生 HTTP/SSE 模型驱动。
package openai

import (
	"maps"
	"strings"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
)

// DialectSpec 描述一个 API 厂商方言的默认行为与兼容参数。
type DialectSpec struct {
	Name                  string
	MaxTokensField        string // "max_tokens" | "max_completion_tokens"
	SystemRole            string // "system" | "developer"
	StreamIncludeUsage    bool
	PromptIncludesCache   bool // OpenAI 兼容协议均为 true：prompt_tokens 包含 cached_tokens，需扣减保证与账本四项互斥
	ReasoningEffort       string
	StripReasoningContent bool
	ExtraBody             map[string]any
}

// CompatOverrides 允许端点在方言预设之上覆盖细粒度字段。
type CompatOverrides struct {
	MaxTokensField        string
	SystemRole            string
	StreamIncludeUsage    *bool
	ReasoningEffort       string
	StripReasoningContent *bool
	ExtraBody             map[string]any
}

// ResolveDialect 根据方言预设和覆盖项返回最终生效的 DialectSpec。
func ResolveDialect(name string, ov CompatOverrides) DialectSpec {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = "openai"
	}
	spec := DialectSpec{
		Name:                  name,
		MaxTokensField:        "max_tokens",
		SystemRole:            "system",
		StreamIncludeUsage:    true,
		PromptIncludesCache:   true,
		StripReasoningContent: true,
	}
	switch name {
	case "openai":
		spec.MaxTokensField = "max_completion_tokens"
		spec.SystemRole = "developer"
	case "deepseek", "gemini", "gemini-native", "qwen", "openrouter", "custom":
		spec.MaxTokensField = "max_tokens"
		spec.SystemRole = "system"
	}
	if ov.MaxTokensField != "" {
		spec.MaxTokensField = ov.MaxTokensField
	}
	if ov.SystemRole != "" {
		spec.SystemRole = ov.SystemRole
	}
	if ov.StreamIncludeUsage != nil {
		spec.StreamIncludeUsage = *ov.StreamIncludeUsage
	}
	if ov.ReasoningEffort != "" {
		spec.ReasoningEffort = ov.ReasoningEffort
	}
	if ov.StripReasoningContent != nil {
		spec.StripReasoningContent = *ov.StripReasoningContent
	}
	if len(ov.ExtraBody) > 0 {
		spec.ExtraBody = make(map[string]any, len(ov.ExtraBody))
		maps.Copy(spec.ExtraBody, ov.ExtraBody)
	}
	return spec
}

// wireUsage 是上游返回的用量字段（兼容 OpenAI / DeepSeek / Gemini / Qwen / OpenRouter）。
type wireUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
	PromptCacheHit      int64  `json:"prompt_cache_hit_tokens"`     // DeepSeek
	CacheCreationInput  int64  `json:"cache_creation_input_tokens"` // 部分中转站
	PromptTokensDetails *struct {
		CachedTokens        int64 `json:"cached_tokens"`
		CacheCreationTokens int64 `json:"cache_creation_tokens"`
	} `json:"prompt_tokens_details"`
}

// normalizeUsage 把上游用量转为账本严格互斥的四项 brain.Tokens（API-01 / R1）。
// 仅当 prompt_tokens 与 completion_tokens 均存在时返回 ok=true。
func (d DialectSpec) normalizeUsage(u *wireUsage) (brain.Tokens, bool) {
	if u == nil || u.PromptTokens == nil || u.CompletionTokens == nil {
		return brain.Tokens{}, false
	}
	prompt := max(*u.PromptTokens, 0)
	completion := max(*u.CompletionTokens, 0)

	var cacheRead int64
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cacheRead = u.PromptTokensDetails.CachedTokens
	} else if u.PromptCacheHit > 0 {
		cacheRead = u.PromptCacheHit
	}

	var cacheWrite int64
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CacheCreationTokens > 0 {
		cacheWrite = u.PromptTokensDetails.CacheCreationTokens
	} else if u.CacheCreationInput > 0 {
		cacheWrite = u.CacheCreationInput
	}

	input := prompt
	if d.PromptIncludesCache {
		input = max(prompt-cacheRead-cacheWrite, 0)
	}
	return brain.Tokens{
		Input:      input,
		CacheWrite: cacheWrite,
		CacheRead:  cacheRead,
		Output:     completion,
	}, true
}

func isProtectedExtraKey(k string) bool {
	return config.ProtectedExtraBodyKeys[strings.ToLower(strings.TrimSpace(k))]
}
