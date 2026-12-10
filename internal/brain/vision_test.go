package brain

import (
	"strings"
	"testing"
)

func TestSupportsVisionMatrix(t *testing.T) {
	tr, fa := true, false
	cases := []struct {
		name     string
		provider string
		dialect  string
		model    string
		override *bool
		want     bool
	}{
		{"claude default", "claude", "", "claude-sonnet-5-5", nil, true},
		{"antigravity default false", "antigravity", "", "gemini-4-neon-low", nil, false},
		{"antigravity override true", "antigravity", "", "gemini-4-neon-low", &tr, true},
		{"gemini-native 2.5 default false", "api:gem", "gemini-native", "gemini-2.5-pro", nil, false},
		{"gemini-native 3 default true", "api:gem", "gemini-native", "gemini-3-pro-preview", nil, true},
		{"gemini-native 2.5 override true", "api:gem", "gemini-native", "gemini-2.5-pro", &tr, true},
		{"openai gpt-4o default true", "api:oa", "openai", "gpt-4o", nil, true},
		{"openrouter vendor prefix gpt-4.1", "api:or", "openrouter", "openai/gpt-4.1-mini", nil, true},
		{"qwen3 text default false", "api:qw", "qwen", "qwen3-32b", nil, false},
		{"qwen3-vl default true", "api:qw", "qwen", "qwen3-vl-plus", nil, true},
		{"deepseek default false", "api:ds", "deepseek", "deepseek-chat", nil, false},
		{"unknown model default false", "api:oa", "openai", "my-custom-text-model", nil, false},
		{"explicit override false", "api:oa", "openai", "gpt-4o", &fa, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SupportsVision(tc.provider, tc.dialect, tc.model, tc.override); got != tc.want {
				t.Fatalf("SupportsVision(%q,%q,%q)=%v want %v", tc.provider, tc.dialect, tc.model, got, tc.want)
			}
		})
	}
}

func TestSanitizeStreamEvent(t *testing.T) {
	secretB64 := "SECRET_IMAGE_PAYLOAD_1234567890"

	// 1. 普通文本事件原样保留
	plain := `{"type":"assistant","text":"hello world"}`
	if got := SanitizeStreamEvent([]byte(plain)); got != plain {
		t.Fatalf("plain event changed: %s", got)
	}

	// 2. MCP/Claude image content 脱敏
	mcpEv := `{"type":"tool_result","content":[{"type":"text","text":"ok"},{"type":"image","mimeType":"image/jpeg","data":"` + secretB64 + `"}]}`
	gotMCP := SanitizeStreamEvent([]byte(mcpEv))
	if strings.Contains(gotMCP, secretB64) || !strings.Contains(gotMCP, "image/jpeg") || !strings.Contains(gotMCP, "redacted-image-base64") {
		t.Fatalf("mcp image not properly redacted: %s", gotMCP)
	}

	// 3. Gemini inlineData 脱敏
	gemEv := `{"functionResponse":{"name":"view_image","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"` + secretB64 + `"}}]}}`
	gotGem := SanitizeStreamEvent([]byte(gemEv))
	if strings.Contains(gotGem, secretB64) || !strings.Contains(gotGem, "redacted-image-base64") {
		t.Fatalf("gemini inlineData not properly redacted: %s", gotGem)
	}

	// 4. 中途截断的半行 JSON 含图片标记：绝不泄露已读到的 base64 前缀（IMG-05 复核）
	trunc := `{"type":"tool_result","content":[{"type":"image","data":"` + secretB64[:18]
	gotTrunc := SanitizeStreamEvent([]byte(trunc))
	if strings.Contains(gotTrunc, secretB64[:10]) || !strings.Contains(gotTrunc, "_redacted_parse_error") {
		t.Fatalf("truncated image event leaked prefix: %s", gotTrunc)
	}

	// 5. 普通句子中间嵌入的 data:image URI 脱敏（V-C01）
	mid := "upstream rejected image data:image/jpeg;base64," + secretB64 + " due to format"
	gotMid := RedactImageText(mid)
	if strings.Contains(gotMid, secretB64) || !strings.Contains(gotMid, "redacted-image-data-uri") {
		t.Fatalf("inline data URI not redacted: %s", gotMid)
	}
}
