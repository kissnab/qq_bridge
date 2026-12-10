package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
)

func TestOpenAIMultiToolImageMessageOrdering(t *testing.T) {
	// IMG-03：同轮两次看图 + 一次查历史，必须先连续发齐所有 role="tool"，再追加 1 条 role="user" 多模态图片消息
	msgs := []wireMessage{
		{Role: "user", Content: "看看这两张图并查历史"},
		{Role: "assistant", ToolCalls: []wireToolCall{
			{ID: "call_1", Type: "function", Function: wireFunction{Name: "view_image", Arguments: `{"ref":"m1#0"}`}},
			{ID: "call_2", Type: "function", Function: wireFunction{Name: "history_search", Arguments: `{"query":"火锅"}`}},
			{ID: "call_3", Type: "function", Function: wireFunction{Name: "view_image", Arguments: `{"ref":"m2#0"}`}},
		}},
		{Role: "tool", ToolCallID: "call_1", ToolName: "view_image", Content: "图片 m1#0", Images: []mcpImage{{Data: "QUFB", MIME: "image/jpeg"}}},
		{Role: "tool", ToolCallID: "call_2", ToolName: "history_search", Content: "昨天聊了火锅"},
		{Role: "tool", ToolCallID: "call_3", ToolName: "view_image", Content: "图片 m2#0", Images: []mcpImage{{Data: "QkJC", MIME: "image/jpeg"}}},
	}

	encoded := encodeMessages(msgs)
	if len(encoded) != 6 {
		t.Fatalf("expected 6 messages (user, assistant, 3x tool, 1x user images), got %d", len(encoded))
	}
	wantRoles := []string{"user", "assistant", "tool", "tool", "tool", "user"}
	for i, w := range wantRoles {
		if encoded[i]["role"] != w {
			t.Fatalf("msg[%d].role=%v want %s", i, encoded[i]["role"], w)
		}
	}
	b, _ := json.Marshal(encoded[5])
	s := string(b)
	if !strings.Contains(s, "data:image/jpeg;base64,QUFB") || !strings.Contains(s, "data:image/jpeg;base64,QkJC") {
		t.Fatalf("expected both images in trailing user message: %s", s)
	}
}

func TestGeminiNativeFunctionResponsePartsInlineData(t *testing.T) {
	codec := geminiCodec{}
	raw, err := codec.EncodeRequest(wireRequest{
		Model: "gemini-3-pro",
		Messages: []wireMessage{
			{Role: "user", Content: "看图"},
			{Role: "assistant", ToolCalls: []wireToolCall{
				{ID: "c1", Type: "function", Function: wireFunction{Name: "view_image", Arguments: `{"ref":"m1#0"}`}},
			}},
			{Role: "tool", ToolCallID: "c1", ToolName: "view_image", Content: "图片 m1#0", Images: []mcpImage{{Data: "QUFB", MIME: "image/jpeg"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"name":"view_image"`) || !strings.Contains(s, `"result":"图片 m1#0"`) || !strings.Contains(s, `"inlineData":{"data":"QUFB","mimeType":"image/jpeg"}`) {
		t.Fatalf("unexpected gemini-native multimodal functionResponse: %s", s)
	}
}

func TestOpenAIHTTPErrorRedactsEchoedDataURI(t *testing.T) {
	// V-C01：上游 400 错误回显句子中间的 data:image/...;base64,... 时，LocalStop 与流日志均不得保留原图载荷，且错误分类保持正确
	secret := "SECRET_ECHO_IMAGE_BYTES_XYZ123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"unsupported image payload data:image/jpeg;base64,`+secret+` in user message"}}`)
	}))
	defer srv.Close()

	drv := New(Config{
		Name:    "oa",
		Dialect: "openai",
		BaseURL: srv.URL,
		Proxy:   "direct",
		APIKey:  "sk-test",
	})
	attDir := t.TempDir()
	out := drv.Invoke(context.Background(), brain.InvokeRequest{
		Model:      "gpt-4o",
		Prompt:     []byte("hi"),
		AttemptDir: attDir,
		RunNo:      1,
	}, nil)
	if out.ErrorClass != brain.ErrConfig {
		t.Fatalf("ErrorClass=%s want %s", out.ErrorClass, brain.ErrConfig)
	}
	if out.LocalStop != "http_400:"+string(brain.ErrConfig) {
		t.Fatalf("LocalStop=%q want %q", out.LocalStop, "http_400:"+string(brain.ErrConfig))
	}
	if strings.Contains(out.LocalStop, secret) {
		t.Fatalf("LocalStop leaked image data: %s", out.LocalStop)
	}
	logBytes, err := os.ReadFile(filepath.Join(attDir, "r1.stream.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logBytes), secret) || strings.Contains(string(logBytes), "unsupported image payload") {
		t.Fatalf("stream log leaked echoed image data or raw upstream text: %s", string(logBytes))
	}
}

func TestGeminiNativeHTTPErrorRedactsInlineDataEcho(t *testing.T) {
	// V-C01 收尾：原生 Gemini 报错（含嵌套/截断/inline_data.data 字段路径/base64 斜杠转义 \/）
	// 仅在内存中分类，LocalStop 与流日志只写受控字段，绝不落盘任何上游载荷标记。
	secretFull := "GEMINI_INLINE_SECRET_FULL_987654"
	secretTrunc := "GEMINI_INLINE_SECRET_TRUNC_12345"
	secretPath := "GEMINI_INLINE_PATH_SECRET_55555"
	secretSlash := "GEMINI_SLASH_SECRET_PART_A"
	cases := []struct {
		name      string
		body      string
		secret    string
		wantClass brain.ErrorClass
		wantStop  string
	}{
		{
			name:      "escaped_json_inlineData",
			body:      `{"error":{"code":400,"message":"Invalid argument at part: {\"inlineData\":{\"mimeType\":\"image/jpeg\",\"data\":\"` + secretFull + `\"}}","status":"INVALID_ARGUMENT"}}`,
			secret:    secretFull,
			wantClass: brain.ErrConfig,
			wantStop:  "http_400:" + string(brain.ErrConfig),
		},
		{
			name:      "truncated_inlineData",
			body:      `{"error":{"code":400,"message":"Invalid argument at part: {\"inlineData\":{\"mimeType\":\"image/jpeg\",\"data\":\"` + secretTrunc + `","status":"INVALID_ARGUMENT"}}`,
			secret:    secretTrunc,
			wantClass: brain.ErrConfig,
			wantStop:  "http_400:" + string(brain.ErrConfig),
		},
		{
			name:      "field_path_inline_data_dot_data",
			body:      `{"error":{"code":400,"message":"Invalid value at 'contents[0].parts[0].inline_data.data' (TYPE_BYTES), \"` + secretPath + `\"","status":"INVALID_ARGUMENT"}}`,
			secret:    secretPath,
			wantClass: brain.ErrConfig,
			wantStop:  "http_400:" + string(brain.ErrConfig),
		},
		{
			name:      "escaped_slash_in_inlineData_base64",
			body:      `{"error":{"code":400,"message":"Invalid argument: {\"inlineData\":{\"mimeType\":\"image/jpeg\",\"data\":\"` + secretSlash + `\\/TAIL999==\"}}","status":"INVALID_ARGUMENT"}}`,
			secret:    secretSlash,
			wantClass: brain.ErrConfig,
			wantStop:  "http_400:" + string(brain.ErrConfig),
		},
		{
			name:      "quota_error_still_classified_without_leaking_body",
			body:      `{"error":{"code":400,"message":"RESOURCE_EXHAUSTED near inline_data.data \"` + secretPath + `\"","status":"RESOURCE_EXHAUSTED"}}`,
			secret:    secretPath,
			wantClass: brain.ErrRateLimited,
			wantStop:  "http_400:" + string(brain.ErrRateLimited),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			drv := New(Config{
				Name:    "gem",
				Dialect: "gemini-native",
				BaseURL: srv.URL,
				Proxy:   "direct",
				APIKey:  "sk-gem",
			})
			attDir := t.TempDir()
			out := drv.Invoke(context.Background(), brain.InvokeRequest{
				Model:      "gemini-3-pro",
				Prompt:     []byte("hi"),
				AttemptDir: attDir,
				RunNo:      1,
			}, nil)
			if out.ErrorClass != tc.wantClass {
				t.Fatalf("ErrorClass=%s want %s", out.ErrorClass, tc.wantClass)
			}
			if out.LocalStop != tc.wantStop {
				t.Fatalf("LocalStop=%q want %q", out.LocalStop, tc.wantStop)
			}
			if strings.Contains(out.LocalStop, tc.secret) {
				t.Fatalf("LocalStop leaked inlineData secret: %s", out.LocalStop)
			}
			logBytes, err := os.ReadFile(filepath.Join(attDir, "r1.stream.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(logBytes), tc.secret) {
				t.Fatalf("stream log leaked inlineData secret: %s", string(logBytes))
			}
		})
	}
}
