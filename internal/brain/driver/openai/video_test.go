package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
)

func TestInlineVideoDialectAndLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(raw), `"inlineData":{"data":"bXA0","mimeType":"video/mp4"}`) || !strings.Contains(string(raw), `"maxOutputTokens":2048`) {
			t.Errorf("missing inline video or output budget: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":1}}`+"\n\n")
	}))
	defer srv.Close()
	for _, dialect := range []string{"openai", "gemini", "gemini-native"} {
		d := New(Config{Name: "api:v", Dialect: dialect, APIKey: "k", BaseURL: srv.URL, Proxy: "direct"})
		defer d.Close()
		r := brain.InvokeRequest{Model: "gemini", AttemptDir: t.TempDir(), Kind: "media_analysis", MaxOutputTokens: 2048, InlineImages: []brain.InlineImage{{MIME: "video/mp4", Data: []byte("mp4")}}}
		res := d.Invoke(t.Context(), r, nil)
		if dialect != "gemini-native" {
			if res.ErrorClass != brain.ErrConfig {
				t.Fatal(dialect, res)
			}
			continue
		}
		if res.ErrorClass != brain.ErrNone || res.Text != "ok" {
			t.Fatal(res)
		}
		r.InlineImages[0].Data = make([]byte, (12<<20)+1)
		if d.Invoke(t.Context(), r, nil).ErrorClass != brain.ErrConfig {
			t.Fatal("accepted oversized video")
		}
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
}
