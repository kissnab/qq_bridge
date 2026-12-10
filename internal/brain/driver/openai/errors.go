package openai

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

// classifyHTTPFailure 把上游非 2xx HTTP 响应归一为 brain.ErrorClass 与建议恢复时刻 retryAt（API-07）。
func classifyHTTPFailure(status int, hdr http.Header, body []byte, now time.Time) (brain.ErrorClass, time.Time, string) {
	msg := extractErrorMessage(body)
	lower := strings.ToLower(msg)

	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return brain.ErrAuth, time.Time{}, msg
	case http.StatusTooManyRequests:
		return brain.ErrRateLimited, parseRetryAt(hdr, now), msg
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		if strings.Contains(lower, "invalid api key") ||
			strings.Contains(lower, "incorrect api key") ||
			strings.Contains(lower, "api key not valid") ||
			strings.Contains(lower, "api_key_invalid") ||
			strings.Contains(lower, "unauthorized") ||
			strings.Contains(lower, "authentication") {
			return brain.ErrAuth, time.Time{}, msg
		}
		if strings.Contains(lower, "rate limit") ||
			strings.Contains(lower, "quota") ||
			strings.Contains(lower, "resource_exhausted") {
			return brain.ErrRateLimited, parseRetryAt(hdr, now), msg
		}
		return brain.ErrConfig, time.Time{}, msg
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return brain.ErrTimeout, time.Time{}, msg
	default:
		if status >= 500 {
			return brain.ErrServer, time.Time{}, msg
		}
		return brain.ErrServer, time.Time{}, msg
	}
}

// classifyTransportError 把 HTTP 客户端建连/读写错误归一为 brain.ErrorClass。
func classifyTransportError(err error, delivered bool) brain.ErrorClass {
	if err == nil {
		return brain.ErrNone
	}
	if errors.Is(err, brain.ErrOverBudgetSignal) {
		return brain.ErrOverBudget
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		if !delivered {
			return brain.ErrProxyUnavailable
		}
		return brain.ErrTimeout
	}
	if !delivered {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return brain.ErrProxyUnavailable
		}
		return brain.ErrProxyUnavailable
	}
	return brain.ErrServer
}

// parseRetryAt 按 §6.3 优先级解析 429 响应头中的恢复时刻：
//  1. Retry-After（非负整数秒或 HTTP-date）；
//  2. x-ratelimit-reset-requests / x-ratelimit-reset-tokens（Go duration 或 Unix 秒级时间戳）；
//  3. 缺失、非法或不晚于 now 时返回零值。
func parseRetryAt(hdr http.Header, now time.Time) time.Time {
	if hdr == nil {
		return time.Time{}
	}
	if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
		if sec, err := strconv.ParseInt(ra, 10, 64); err == nil {
			if sec > 0 {
				return now.Add(time.Duration(sec) * time.Second)
			}
			return time.Time{}
		}
		if t, err := http.ParseTime(ra); err == nil && t.After(now) {
			return t
		}
	}
	for _, key := range []string{"X-Ratelimit-Reset-Requests", "X-Ratelimit-Reset-Tokens"} {
		v := strings.TrimSpace(hdr.Get(key))
		if v == "" {
			continue
		}
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return now.Add(d)
		}
		if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
			if sec > 1_000_000_000 {
				t := time.Unix(sec, 0)
				if t.After(now) {
					return t
				}
			} else if sec > 0 {
				return now.Add(time.Duration(sec) * time.Second)
			}
		}
	}
	return time.Time{}
}

// extractErrorMessage 兼容 OpenAI / DeepSeek / OpenRouter / Google Error（含数组包装）的错误体提取。
func extractErrorMessage(body []byte) string {
	b := strings.TrimSpace(string(body))
	if b == "" {
		return ""
	}
	// OpenAI / DeepSeek / Qwen / OpenRouter: {"error":{"message":"...","type":"...","code":"..."}}
	var obj struct {
		Error *struct {
			Message  string `json:"message"`
			Type     string `json:"type"`
			Code     any    `json:"code"`
			Metadata *struct {
				Raw string `json:"raw"`
			} `json:"metadata"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &obj) == nil {
		if obj.Error != nil && obj.Error.Message != "" {
			if obj.Error.Metadata != nil && obj.Error.Metadata.Raw != "" {
				return obj.Error.Message + " (" + obj.Error.Metadata.Raw + ")"
			}
			return obj.Error.Message
		}
		if obj.Message != "" {
			return obj.Message
		}
	}
	// Gemini OpenAI 兼容端点偶发数组包装：[{"error":{"message":"..."}}]
	var arr []struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &arr) == nil && len(arr) > 0 && arr[0].Error != nil && arr[0].Error.Message != "" {
		return arr[0].Error.Message
	}
	if len(b) > 240 {
		return b[:240]
	}
	return b
}
