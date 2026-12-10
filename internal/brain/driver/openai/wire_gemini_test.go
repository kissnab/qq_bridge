package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
)

func TestGeminiNativeToolLoopSafetyMediaResolutionAndUsage(t *testing.T) {
	// 模拟本地 MCP 工具网关
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		switch rpc.Method {
		case "initialize":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"test","version":"1"}}}`)
		case "tools/list":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"history_search","description":"搜索历史","inputSchema":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"properties":{"q":{"type":["string","null"]}}}}]}}`)
		case "tools/call":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"查到一条昨天记录"}]}}`)
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":0,"result":{}}`)
		}
	}))
	defer mcpSrv.Close()

	var turn atomic.Int32
	var capturedReqs []map[string]any
	var capturedPath, capturedQuery, capturedKeyHeader, capturedAuthHeader string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		capturedPath = r.URL.Path
		capturedQuery = r.URL.RawQuery
		capturedKeyHeader = r.Header.Get("x-goog-api-key")
		capturedAuthHeader = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		capturedReqs = append(capturedReqs, body)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			fmt.Fprint(w, "data: {\"responseId\":\"resp-g1\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"先查一下历史\",\"thought\":true},{\"functionCall\":{\"name\":\"history_search\",\"args\":{\"q\":\"火锅\"}},\"thoughtSignature\":\"sig_native_42\"}]}}],\"usageMetadata\":{\"promptTokenCount\":1000,\"cachedContentTokenCount\":600,\"candidatesTokenCount\":50,\"thoughtsTokenCount\":30}}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"responseId\":\"resp-g2\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"昨天说过想吃火锅啦\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1200,\"cachedContentTokenCount\":800,\"candidatesTokenCount\":40,\"thoughtsTokenCount\":10}}\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()

	tb := 2048
	inc := true
	drv := New(Config{
		Name:                   "api:gemini",
		Dialect:                "gemini-native",
		BaseURL:                upstream.URL + "/v1beta",
		APIKey:                 "AIza-test-key",
		Proxy:                  "direct",
		DefaultMaxOutputTokens: 4000,
		Gemini: config.APIGeminiConfig{
			MediaResolution: "MEDIA_RESOLUTION_HIGH",
			StopSequences:   []string{"END_CHAT"},
			ThinkingBudget:  &tb,
			IncludeThoughts: &inc,
			SafetySettings: map[string]string{
				"HARM_CATEGORY_HARASSMENT":        "BLOCK_NONE",
				"HARM_CATEGORY_DANGEROUS_CONTENT": "OFF",
			},
		},
	})
	defer drv.Close()

	res := drv.Invoke(context.Background(), brain.InvokeRequest{
		Model:        "gemini-2.5-pro",
		SystemPrompt: []byte("你是 A小姐"),
		Prompt:       []byte("昨天说想吃啥来着"),
		AttemptDir:   t.TempDir(),
		RunNo:        0,
		MaxTurns:     3,
		Deadline:     time.Now().Add(10 * time.Second),
		AllowedTools: []string{"history_search"},
		MCPServerURL: mcpSrv.URL,
	}, nil)

	if res.ErrorClass != brain.ErrNone || !res.HasResult || !res.UsageKnown {
		t.Fatalf("expected clean success, got %+v", res)
	}
	if res.Text != "昨天说过想吃火锅啦" {
		t.Fatalf("expected stripped text without thought, got %q", res.Text)
	}
	if capturedPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || capturedQuery != "alt=sse" {
		t.Fatalf("unexpected endpoint path=%q query=%q", capturedPath, capturedQuery)
	}
	if capturedKeyHeader != "AIza-test-key" || capturedAuthHeader != "" {
		t.Fatalf("expected x-goog-api-key auth only, got key=%q auth=%q", capturedKeyHeader, capturedAuthHeader)
	}

	// 核对互斥用量：Turn1 (Input=400, CacheRead=600, Output=80) + Turn2 (Input=400, CacheRead=800, Output=50)
	if res.Usage.Input != 800 || res.Usage.CacheRead != 1400 || res.Usage.Output != 130 {
		t.Fatalf("unexpected mutually-exclusive usage: %+v", res.Usage)
	}

	if len(capturedReqs) != 2 {
		t.Fatalf("expected 2 HTTP calls, got %d", len(capturedReqs))
	}
	// 检查 Turn 1 请求体中的 Gemini 专属字段与清洗后的工具 schema
	req1Bytes, _ := json.Marshal(capturedReqs[0])
	req1Str := string(req1Bytes)
	for _, want := range []string{
		`"systemInstruction"`,
		`"mediaResolution":"MEDIA_RESOLUTION_HIGH"`,
		`"stopSequences":["END_CHAT"]`,
		`"thinkingBudget":2048`,
		`"includeThoughts":true`,
		`"candidateCount":1`,
		`"maxOutputTokens":4000`,
		`"category":"HARM_CATEGORY_DANGEROUS_CONTENT","threshold":"OFF"`,
		`"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"`,
	} {
		if !strings.Contains(req1Str, want) {
			t.Fatalf("turn 1 request missing %s\nbody=%s", want, req1Str)
		}
	}
	if strings.Contains(req1Str, "additionalProperties") || strings.Contains(req1Str, "$schema") {
		t.Fatalf("expected Gemini schema sanitized, got %s", req1Str)
	}

	// 检查 Turn 2 请求体原样保留 thoughtSignature 且携带 functionResponse.name="history_search"
	req2Bytes, _ := json.Marshal(capturedReqs[1])
	req2Str := string(req2Bytes)
	if !strings.Contains(req2Str, `"thoughtSignature":"sig_native_42"`) {
		t.Fatalf("turn 2 missing preserved thoughtSignature: %s", req2Str)
	}
	if !strings.Contains(req2Str, `"functionResponse":{"name":"history_search","response":{"result":"查到一条昨天记录"}}`) {
		t.Fatalf("turn 2 missing expected functionResponse: %s", req2Str)
	}
}

func TestGeminiNativeMaxTokensAndInvalidKey(t *testing.T) {
	// 1) MAX_TOKENS -> ErrOutputCap
	srvCap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"截断文本\"}]},\"finishReason\":\"MAX_TOKENS\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":800}}\n\n")
	}))
	defer srvCap.Close()

	drv := New(Config{
		Name:    "api:gem",
		Dialect: "gemini-native",
		BaseURL: srvCap.URL + "/v1beta",
		APIKey:  "k",
		Proxy:   "direct",
	})
	defer drv.Close()
	res := drv.Invoke(context.Background(), brain.InvokeRequest{
		Model:           "gemini-2.5-flash",
		Prompt:          []byte("写长文"),
		AttemptDir:      t.TempDir(),
		MaxOutputTokens: 800,
	}, nil)
	if res.ErrorClass != brain.ErrOutputCap {
		t.Fatalf("expected ErrOutputCap on MAX_TOKENS, got %+v", res)
	}

	// 2) HTTP 400 API key not valid -> ErrAuth
	srvAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`)
	}))
	defer srvAuth.Close()

	drv2 := New(Config{
		Name:    "api:gem",
		Dialect: "gemini-native",
		BaseURL: srvAuth.URL + "/v1beta",
		APIKey:  "bad",
		Proxy:   "direct",
	})
	defer drv2.Close()
	res2 := drv2.Invoke(context.Background(), brain.InvokeRequest{
		Model:      "gemini-2.5-flash",
		Prompt:     []byte("hi"),
		AttemptDir: t.TempDir(),
	}, nil)
	if res2.ErrorClass != brain.ErrAuth {
		t.Fatalf("expected ErrAuth on invalid Gemini API key, got %+v", res2)
	}
}
