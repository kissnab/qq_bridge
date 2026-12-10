package brain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// SupportsVision 按 10 §7.1（IMG-03 复核）判定给定驱动、方言与实际调用模型是否支持看图协议。
// override 非空时最高优先；否则按具体传图协议与模型代际保守判定。
func SupportsVision(provider, dialect, model string, override *bool) bool {
	if override != nil {
		return *override
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude", "":
		return true
	case "antigravity", "agy":
		// IMG-03：需在目标容器 agy 版本实测确认能读出 MCP ImageContent 后再默认开启
		return false
	}

	d := strings.ToLower(strings.TrimSpace(dialect))
	m := normalizeModelName(model)
	if m == "" {
		return false
	}
	switch d {
	case "deepseek":
		return false
	case "gemini-native":
		// Google 官方标明多模态 functionResponse.parts 自 Gemini 3 起支持（IMG-03 复核：不含 gemini-2.5-*）
		return strings.HasPrefix(m, "gemini-3") || strings.HasPrefix(m, "gemini-4")
	case "openai", "openrouter", "qwen", "gemini", "custom", "":
		return isConfirmedOpenAIVisionModel(m)
	default:
		return false
	}
}

func normalizeModelName(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(m, '/'); i >= 0 && i+1 < len(m) {
		m = m[i+1:]
	}
	return m
}

func isConfirmedOpenAIVisionModel(m string) bool {
	// 仅对明确支持图像输入的型号族默认开启；不包含无法区分纯文本与视觉的宽泛前缀（如 qwen3*）
	prefixes := []string{
		"gpt-4o",
		"gpt-4.1",
		"gpt-5",
		"o3",
		"o4",
		"claude-",
		"gemini-2",
		"gemini-3",
		"gemini-4",
		"qwen-vl",
		"qwen2-vl",
		"qwen2.5-vl",
		"qwen3-vl",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(m, p) {
			return true
		}
	}
	return false
}

// SanitizeStreamEvent 在流事件写入 r*.stream.jsonl 前剥离图片字节/base64 负载，
// 返回合法 JSON 文本（10 §7.3、IMG-05 复核）。
// - 未命中图片特征标记：有效 JSON 原样返回，否则按字符串编码；
// - 命中图片特征标记且 JSON 解析失败（如子进程中断留下的截断半行）：严禁回退写入原始前缀，
//   改写为仅含原因与字节长度的受控诊断 JSON。
func SanitizeStreamEvent(raw []byte) string {
	if !hasImageMarker(raw) {
		if json.Valid(raw) {
			return string(raw)
		}
		b, _ := json.Marshal(string(raw))
		return string(b)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		b, _ := json.Marshal(map[string]any{
			"_redacted_parse_error": true,
			"reason":                "invalid_json_with_image_marker",
			"bytes":                 len(raw),
		})
		return string(b)
	}
	redacted := redactImageValue(v)
	b, err := json.Marshal(redacted)
	if err != nil {
		fallback, _ := json.Marshal(map[string]any{
			"_redacted_parse_error": true,
			"reason":                "marshal_failed_after_redact",
			"bytes":                 len(raw),
		})
		return string(fallback)
	}
	return string(b)
}

func hasImageMarker(raw []byte) bool {
	lower := bytes.ToLower(raw)
	return bytes.Contains(lower, []byte("data:image/")) ||
		bytes.Contains(lower, []byte(`"inlinedata"`)) ||
		bytes.Contains(lower, []byte(`"inline_data"`)) ||
		bytes.Contains(lower, []byte(`"image_url"`)) ||
		bytes.Contains(lower, []byte(`"image"`))
}

var (
	dataImageURIRe       = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+;base64,[a-z0-9+/=_-]+`)
	jsonDataFieldRe      = regexp.MustCompile(`(?i)(\\?"data\\?"\s*:\s*\\?")((?:\\/|[^"\\])+)(\\?")`)
	jsonDataFieldTruncRe = regexp.MustCompile(`(?i)(\\?"data\\?"\s*:\s*\\?")((?:\\/|[^"\\])+)$`)
	inlinePathDataRe     = regexp.MustCompile(`(?i)(inline_?data\.data['"]?\s*(?:[:=]|value)?\s*\\?")((?:\\/|[^"\\])+)(\\?")`)
)

// RedactImageText 脱敏任意文本中出现的图片负载（V-C01）：
// 1. 句子任意位置的 data:image/...;base64,...；
// 2. 命中图片结构标记（inlineData / inline_data / "image" / image_url）时的嵌套、转义字符串化、斜杠转义（\/）、字段路径及截断的 data 字段。
func RedactImageText(s string) string {
	lower := strings.ToLower(s)
	if !strings.Contains(lower, "data:image/") &&
		!strings.Contains(lower, "inlinedata") &&
		!strings.Contains(lower, "inline_data") &&
		!strings.Contains(lower, "image_url") &&
		!strings.Contains(lower, `"image"`) &&
		!strings.Contains(lower, `\"image\"`) {
		return s
	}
	out := dataImageURIRe.ReplaceAllStringFunc(s, func(match string) string {
		return fmt.Sprintf("[redacted-image-data-uri bytes=%d]", len(match))
	})
	outLower := strings.ToLower(out)
	if strings.Contains(outLower, "inlinedata") ||
		strings.Contains(outLower, "inline_data") ||
		strings.Contains(outLower, "image_url") ||
		strings.Contains(outLower, `"image"`) ||
		strings.Contains(outLower, `\"image\"`) {
		out = jsonDataFieldRe.ReplaceAllStringFunc(out, func(m string) string {
			sub := jsonDataFieldRe.FindStringSubmatch(m)
			if len(sub) != 4 {
				return m
			}
			return fmt.Sprintf("%s[redacted-image-base64 bytes=%d]%s", sub[1], len(sub[2]), sub[3])
		})
		out = inlinePathDataRe.ReplaceAllStringFunc(out, func(m string) string {
			sub := inlinePathDataRe.FindStringSubmatch(m)
			if len(sub) != 4 {
				return m
			}
			return fmt.Sprintf("%s[redacted-image-base64 bytes=%d]%s", sub[1], len(sub[2]), sub[3])
		})
		out = jsonDataFieldTruncRe.ReplaceAllStringFunc(out, func(m string) string {
			sub := jsonDataFieldTruncRe.FindStringSubmatch(m)
			if len(sub) != 3 {
				return m
			}
			return fmt.Sprintf("%s[redacted-image-base64 bytes=%d]", sub[1], len(sub[2]))
		})
	}
	return out
}

func redactImageValue(v any) any {
	switch x := v.(type) {
	case string:
		return RedactImageText(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactImageValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		typ, _ := x["type"].(string)
		isImageObj := strings.EqualFold(typ, "image")
		isBase64Obj := strings.EqualFold(typ, "base64")
		for k, val := range x {
			kl := strings.ToLower(k)
			if kl == "data" {
				if s, ok := val.(string); ok && (isImageObj || isBase64Obj) {
					out[k] = fmt.Sprintf("[redacted-image-base64 bytes=%d]", len(s))
					continue
				}
			}
			if kl == "inlinedata" || kl == "inline_data" {
				if sub, ok := val.(map[string]any); ok {
					out[k] = redactInlineDataMap(sub)
					continue
				}
			}
			out[k] = redactImageValue(val)
		}
		return out
	default:
		return v
	}
}

func redactInlineDataMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if strings.EqualFold(k, "data") {
			if s, ok := v.(string); ok {
				out[k] = fmt.Sprintf("[redacted-image-base64 bytes=%d]", len(s))
				continue
			}
		}
		out[k] = redactImageValue(v)
	}
	return out
}
