package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

func sseWrite(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	for _, ch := range chunks {
		_, _ = io.WriteString(w, "data: "+ch+"\n\n")
		if fl != nil {
			fl.Flush()
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

func startMockMCP(t *testing.T, onCall func(name string, args map[string]any) string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": "2025-03-26"},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "history_search",
							"description": "search chat history",
							"inputSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"query": map[string]any{"type": "string"}},
							},
						},
					},
				},
			})
		case "tools/call":
			text := "tool-ok"
			if onCall != nil {
				text = onCall(req.Params.Name, req.Params.Arguments)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": text}},
				},
			})
		}
	}))
}

// TestOpenAIUsageCacheExclusive 验收 API-01 / R1：
// 验证 OpenAI（cached_tokens=800）与 DeepSeek（prompt_cache_hit_tokens=800）的互斥换算，
// 核对 usage_requests 暂记行 Input=200, CacheRead=800，以及段末 RunEnd + Settle 后精确结算 780。
func TestOpenAIUsageCacheExclusive(t *testing.T) {
	cases := []struct {
		name      string
		dialect   string
		usageJSON string
	}{
		{
			name:      "openai_cached_tokens",
			dialect:   "openai",
			usageJSON: `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,"prompt_tokens_details":{"cached_tokens":800}}`,
		},
		{
			name:      "deepseek_prompt_cache_hit_tokens",
			dialect:   "deepseek",
			usageJSON: `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100,"prompt_cache_hit_tokens":800}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sseWrite(w,
					`{"id":"resp-1","choices":[{"index":0,"delta":{"content":"你好"},"finish_reason":null}]}`,
					`{"id":"resp-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":`+tc.usageJSON+`}`,
				)
			}))
			defer srv.Close()

			drv := New(Config{
				Name:    "api:" + tc.dialect,
				Dialect: tc.dialect,
				BaseURL: srv.URL,
				APIKey:  "sk-test",
				Proxy:   "direct",
			})
			defer drv.Close()

			ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
			attID := "att_" + tc.name
			tr, err := ledger.BeginFor(ctx, drv.Name(), attID, usage.ScopeMention, 1000, true)
			if err != nil {
				t.Fatal(err)
			}

			eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
			res := eng.Run(ctx, brain.RunSpec{
				Provider: drv.Name(),
				Wak:      "wak_1",
				Att:      attID,
				Model:    "m-test",
				Prompt:   []byte("hi"),
				Deadline: time.Now().Add(5 * time.Second),
				MaxTurns: 2,
				Usage:    tr,
				Raw:      true,
			})
			if !res.OK || len(res.Runs) != 1 || !res.Runs[0].UsageKnown {
				t.Fatalf("unexpected run: %+v", res)
			}
			wantToks := brain.Tokens{Input: 200, CacheWrite: 0, CacheRead: 800, Output: 100}
			if res.Runs[0].Usage != wantToks {
				t.Fatalf("normalized usage mismatch: got %+v, want %+v", res.Runs[0].Usage, wantToks)
			}

			// 核对 usage_requests 落库行
			var reqs []store.UsageRequest
			if err := db.Write(ctx, func(tx *store.Tx) error {
				var rerr error
				reqs, rerr = tx.UsageRequests(ctx, attID)
				return rerr
			}); err != nil {
				t.Fatal(err)
			}
			if len(reqs) != 1 || reqs[0].Input != 200 || reqs[0].CacheRead != 800 || reqs[0].Output != 100 {
				t.Fatalf("unexpected usage_requests: %+v", reqs)
			}

			if err := tr.Settle(ctx); err != nil {
				t.Fatal(err)
			}
			s, ok, err := db.GetSettlement(ctx, attID)
			if err != nil || !ok {
				t.Fatalf("GetSettlement: ok=%v err=%v", ok, err)
			}
			// ceil(200*1.0 + 800*0.1 + 100*5.0) = 780
			if s.Unknown || s.Weighted != 780 {
				t.Fatalf("expected settled unknown=false weighted=780, got %+v", s)
			}
		})
	}
}

// TestOpenAIOutputCapAndExtraBodyGuard 验收 API-04 / R3：
// 验证普通聊天与概要请求均只含唯一上限字段且不出现 n>1，以及 EncodeRequest 对受保护字段的二次防御。
func TestOpenAIOutputCapAndExtraBodyGuard(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		bodies = append(bodies, m)
		mu.Unlock()
		sseWrite(w,
			`{"id":"r1","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
		)
	}))
	defer srv.Close()

	drv := New(Config{
		Name:                   "api:openai",
		Dialect:                "openai",
		BaseURL:                srv.URL,
		APIKey:                 "sk-test",
		Proxy:                  "direct",
		DefaultMaxOutputTokens: config.MaxOutputTokensCap,
	})
	defer drv.Close()

	// 1. 普通聊天（req.MaxOutputTokens == 0）→ max_completion_tokens=4000，无 max_tokens，无 n
	r1 := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "gpt-test", Prompt: []byte("hi"), Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if r1.ErrorClass != brain.ErrNone {
		t.Fatalf("chat invoke failed: %+v", r1)
	}
	// 2. 概要请求（req.MaxOutputTokens == 800）→ max_completion_tokens=800，无 max_tokens，无 n
	r2 := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "gpt-test", Prompt: []byte("digest"), MaxOutputTokens: 800, Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if r2.ErrorClass != brain.ErrNone {
		t.Fatalf("digest invoke failed: %+v", r2)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(bodies))
	}
	checkCap := func(body map[string]any, want float64) {
		t.Helper()
		_, hasLegacy := body["max_tokens"]
		v, hasComp := body["max_completion_tokens"]
		if hasLegacy || !hasComp || v != want {
			t.Fatalf("expected sole max_completion_tokens=%v, got body=%v", want, body)
		}
		if _, hasN := body["n"]; hasN {
			t.Fatalf("single-candidate invariant violated: n present in %v", body)
		}
	}
	checkCap(bodies[0], 4000)
	checkCap(bodies[1], 800)

	// 二次防御：即使绕过 config.Validate 直接构造 extra_body 含受保护键（含 n=2），编码阶段仍拒绝。
	for _, bad := range []string{"max_tokens", "max_completion_tokens", "n", "model", "messages", "tools", "stream", "stream_options"} {
		badDrv := New(Config{
			Name:    "api:bad",
			Dialect: "deepseek",
			BaseURL: srv.URL,
			APIKey:  "sk-test",
			Proxy:   "direct",
			Compat:  CompatOverrides{ExtraBody: map[string]any{bad: 2}},
		})
		res := badDrv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m", Prompt: []byte("hi"), Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		badDrv.Close()
		if res.ErrorClass != brain.ErrConfig || res.Delivered {
			t.Fatalf("key %q: expected ErrConfig undelivered, got class=%v delivered=%v", bad, res.ErrorClass, res.Delivered)
		}
	}
}

// TestOpenAIMultiTurnSettlement 验收 API-05：
// (1) Call #1 建连失败 → Delivered=false，CancelDelivering，结算 0；
// (2) 两轮工具循环均成功 → Delivered=true, UsageKnown=true，精确结算两轮合计；
// (3) Call #1 成功、Call #2 交付后在 usage 到达前断流 → Delivered=true, UsageKnown=false，保守结算。
func TestOpenAIMultiTurnSettlement(t *testing.T) {
	ctx := context.Background()

	t.Run("call1_dial_failure_settles_zero", func(t *testing.T) {
		db, _ := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
		defer db.Close()

		// 找一个立即可释放的空闲端口，确保连接必然被拒（未送出任何请求字节）
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := ln.Addr().String()
		ln.Close()

		drv := New(Config{
			Name: "api:dead", Dialect: "deepseek", BaseURL: "http://" + deadAddr + "/v1", APIKey: "sk-test", Proxy: "direct",
		})
		defer drv.Close()

		ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
		tr, err := ledger.BeginFor(ctx, drv.Name(), "att_dial", usage.ScopeMention, 1000, true)
		if err != nil {
			t.Fatal(err)
		}
		eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
		res := eng.Run(ctx, brain.RunSpec{
			Provider: drv.Name(), Wak: "w1", Att: "att_dial", Model: "m", Prompt: []byte("hi"),
			Deadline: time.Now().Add(5 * time.Second), MaxTurns: 2, Usage: tr, Raw: true,
		})
		if res.Delivered() || res.ErrorClass != brain.ErrProxyUnavailable {
			t.Fatalf("expected Delivered=false ErrProxyUnavailable, got deliv=%v class=%v", res.Delivered(), res.ErrorClass)
		}
		if err := tr.Settle(ctx); err != nil {
			t.Fatal(err)
		}
		s, ok, _ := db.GetSettlement(ctx, "att_dial")
		if !ok || s.Unknown || s.Weighted != 0 {
			t.Fatalf("expected settled 0 unknown=false, got ok=%v %+v", ok, s)
		}
	})

	t.Run("two_turns_success_exact_settlement", func(t *testing.T) {
		db, _ := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
		defer db.Close()

		mcpSrv := startMockMCP(t, func(name string, args map[string]any) string {
			return "找到了历史记录"
		})
		defer mcpSrv.Close()

		var callNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := callNum.Add(1)
			if n == 1 {
				sseWrite(w,
					`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tc_1","type":"function","function":{"name":"history_search","arguments":"{\"query\":\"hi\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":300,"completion_tokens":20}}`,
				)
				return
			}
			sseWrite(w,
				`{"id":"c2","choices":[{"index":0,"delta":{"content":"查到了"},"finish_reason":"stop"}],"usage":{"prompt_tokens":500,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":200}}}`,
			)
		}))
		defer srv.Close()

		drv := New(Config{Name: "api:ds", Dialect: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Proxy: "direct"})
		defer drv.Close()

		ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
		tr, err := ledger.BeginFor(ctx, drv.Name(), "att_2t", usage.ScopeMention, 1000, true)
		if err != nil {
			t.Fatal(err)
		}
		eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir(), GatewayURL: mcpSrv.URL}, brain.NewRegistry(drv))
		res := eng.Run(ctx, brain.RunSpec{
			Provider: drv.Name(), Wak: "w2", Att: "att_2t", Model: "m", Prompt: []byte("帮我查一下"),
			Tools: []string{"history_search"}, Token: "mcp-tok",
			Deadline: time.Now().Add(5 * time.Second), MaxTurns: 3, Usage: tr, Raw: true,
		})
		if !res.OK || res.Text != "查到了" || !res.Delivered() || res.UsageUnknown() {
			t.Fatalf("unexpected res: %+v", res)
		}
		if err := tr.Settle(ctx); err != nil {
			t.Fatal(err)
		}
		// Call 1: in=300, cache=0, out=20 → 300 + 100 = 400
		// Call 2: in=300, cache=200, out=30 → 300 + 20 + 150 = 470
		// Total = 870
		s, ok, _ := db.GetSettlement(ctx, "att_2t")
		if !ok || s.Unknown || s.Weighted != 870 {
			t.Fatalf("expected weighted=870 unknown=false, got ok=%v %+v", ok, s)
		}
	})

	t.Run("call2_midstream_drop_conservative_settlement", func(t *testing.T) {
		db, _ := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
		defer db.Close()

		mcpSrv := startMockMCP(t, nil)
		defer mcpSrv.Close()

		var callNum atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := callNum.Add(1)
			if n == 1 {
				sseWrite(w,
					`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tc_1","type":"function","function":{"name":"history_search","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":300,"completion_tokens":20}}`,
				)
				return
			}
			// Call #2 发一半正文直接断流，不发 usage 也不发 [DONE]
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"一半\"}}]}\n\n")
		}))
		defer srv.Close()

		drv := New(Config{Name: "api:ds", Dialect: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Proxy: "direct"})
		defer drv.Close()

		ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
		tr, err := ledger.BeginFor(ctx, drv.Name(), "att_drop2", usage.ScopeMention, 1000, true)
		if err != nil {
			t.Fatal(err)
		}
		var resv store.Reservation
		_ = db.Write(ctx, func(tx *store.Tx) error {
			resv, _, _ = tx.GetReservation(ctx, "att_drop2")
			return nil
		})

		eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir(), GatewayURL: mcpSrv.URL}, brain.NewRegistry(drv))
		res := eng.Run(ctx, brain.RunSpec{
			Provider: drv.Name(), Wak: "w3", Att: "att_drop2", Model: "m", Prompt: []byte("hi"),
			Tools: []string{"history_search"}, Token: "mcp-tok",
			Deadline: time.Now().Add(5 * time.Second), MaxTurns: 3, Usage: tr, Raw: true,
		})
		if !res.Delivered() || !res.UsageUnknown() {
			t.Fatalf("expected Delivered=true UsageUnknown=true, got deliv=%v unknown=%v runs=%+v", res.Delivered(), res.UsageUnknown(), res.Runs)
		}
		if err := tr.Settle(ctx); err != nil {
			t.Fatal(err)
		}
		s, ok, _ := db.GetSettlement(ctx, "att_drop2")
		if !ok || !s.Unknown || s.Weighted < resv.Total {
			t.Fatalf("expected conservative settlement unknown=true weighted>=%d, got %+v", resv.Total, s)
		}
	})
}

type failingRequestSink struct {
	*usage.Tracker
	failOnce atomic.Bool
	err      error
}

func (f *failingRequestSink) Request(ctx context.Context, run int, model, msgID string, u brain.Tokens) error {
	if f.failOnce.CompareAndSwap(true, false) {
		return f.err
	}
	return f.Tracker.Request(ctx, run, model, msgID, u)
}

// TestOpenAIUsageRecordErrorStops 验收 API-05 / R4：
// Call #1 收到 usage 与 tool_call，但 OnRequestUsage 返回普通 SQLite 写错 →
// 断言不执行工具、不发 Call #2、以 ErrCrash + "usage_record_failed: ..." 退出，
// reservation_runs 保持 Delivered=true, UsageKnown=false，恢复后按预留保守结算。
func TestOpenAIUsageRecordErrorStops(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var toolCalls atomic.Int32
	mcpSrv := startMockMCP(t, func(name string, args map[string]any) string {
		toolCalls.Add(1)
		return "should-not-run"
	})
	defer mcpSrv.Close()

	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		sseWrite(w,
			`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"tc_1","type":"function","function":{"name":"history_search","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":300,"completion_tokens":20}}`,
		)
	}))
	defer srv.Close()

	drv := New(Config{Name: "api:ds", Dialect: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Proxy: "direct"})
	defer drv.Close()

	ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
	tr, err := ledger.BeginFor(ctx, drv.Name(), "att_r4", usage.ScopeMention, 1000, true)
	if err != nil {
		t.Fatal(err)
	}
	var resv store.Reservation
	_ = db.Write(ctx, func(tx *store.Tx) error {
		resv, _, _ = tx.GetReservation(ctx, "att_r4")
		return nil
	})

	sink := &failingRequestSink{Tracker: tr, err: errors.New("SQLITE_BUSY: database is locked")}
	sink.failOnce.Store(true)

	eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir(), GatewayURL: mcpSrv.URL}, brain.NewRegistry(drv))
	res := eng.Run(ctx, brain.RunSpec{
		Provider: drv.Name(), Wak: "w_r4", Att: "att_r4", Model: "m", Prompt: []byte("hi"),
		Tools: []string{"history_search"}, Token: "mcp-tok",
		Deadline: time.Now().Add(5 * time.Second), MaxTurns: 3, Usage: sink, Raw: true,
	})

	if httpCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream HTTP call (no Call #2), got %d", httpCalls.Load())
	}
	if toolCalls.Load() != 0 {
		t.Fatalf("expected 0 tool executions after usage write error, got %d", toolCalls.Load())
	}
	if res.ErrorClass != brain.ErrCrash || len(res.Runs) != 1 || !strings.HasPrefix(res.Runs[0].LocalStop, "usage_record_failed:") {
		t.Fatalf("expected ErrCrash + usage_record_failed, got class=%v runs=%+v", res.ErrorClass, res.Runs)
	}
	if !res.Delivered() || !res.UsageUnknown() {
		t.Fatalf("expected Delivered=true UsageUnknown=true")
	}

	var runs []store.ReservationRun
	_ = db.Write(ctx, func(tx *store.Tx) error {
		runs, _ = tx.ReservationRuns(ctx, "att_r4")
		return nil
	})
	if len(runs) != 1 || !runs[0].Delivered || runs[0].UsageKnown {
		t.Fatalf("expected reservation_runs delivered=true usage_known=false, got %+v", runs)
	}

	// 数据库恢复后保守结算
	if err := tr.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	s, ok, _ := db.GetSettlement(ctx, "att_r4")
	if !ok || !s.Unknown || s.Weighted != resv.Total {
		t.Fatalf("expected conservative settlement unknown=true weighted=%d, got %+v", resv.Total, s)
	}
}

// TestGeminiThoughtSignatureRoundTrip 验收 API-06：
// 第 1 轮返回空 id + extra_content.google.thought_signature="sig_test_1"，
// 断言第 2 轮 assistant tool_calls 原样回传该签名且与 role="tool" 的 tool_call_id 精确一致。
func TestGeminiThoughtSignatureRoundTrip(t *testing.T) {
	mcpSrv := startMockMCP(t, func(name string, args map[string]any) string {
		return "history-result"
	})
	defer mcpSrv.Close()

	var (
		mu       sync.Mutex
		turn2Req map[string]any
		calls    int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls++
		cur := calls
		if cur == 2 {
			turn2Req = body
		}
		mu.Unlock()

		if cur == 1 {
			// 刻意留空 id 测试兜底 ID 生成，同时分片返回 extra_content.google.thought_signature
			sseWrite(w,
				`{"id":"g1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","extra_content":{"google":{"thought_signature":"sig_test_1"}},"function":{"name":"history_search","arguments":"{\"query\":"}}]},"finish_reason":null}]}`,
				`{"id":"g1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"abc\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":15}}`,
			)
			return
		}
		sseWrite(w,
			`{"id":"g2","choices":[{"index":0,"delta":{"content":"收到"},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":10}}`,
		)
	}))
	defer srv.Close()

	drv := New(Config{Name: "api:gemini", Dialect: "gemini", BaseURL: srv.URL, APIKey: "sk-gem", Proxy: "direct"})
	defer drv.Close()

	res := drv.Invoke(context.Background(), brain.InvokeRequest{
		AttemptDir:     t.TempDir(),
		RunNo:          0,
		Kind:           "main",
		Model:          "gemini-2.5-flash",
		Prompt:         []byte("查记录"),
		Deadline:       time.Now().Add(5 * time.Second),
		MaxTurns:       3,
		MCPServerURL:   mcpSrv.URL,
		MCPBearerToken: "tok",
		AllowedTools:   []string{"history_search"},
	}, nil)
	if res.ErrorClass != brain.ErrNone || res.Text != "收到" {
		t.Fatalf("unexpected result: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	msgs, _ := turn2Req["messages"].([]any)
	if len(msgs) < 3 {
		t.Fatalf("expected >=3 messages in turn 2, got %v", msgs)
	}
	asst := msgs[len(msgs)-2].(map[string]any)
	toolMsg := msgs[len(msgs)-1].(map[string]any)
	tcs := asst["tool_calls"].([]any)
	tc0 := tcs[0].(map[string]any)
	ec := tc0["extra_content"].(map[string]any)
	google := ec["google"].(map[string]any)
	if google["thought_signature"] != "sig_test_1" {
		t.Fatalf("thought_signature lost: %v", tc0)
	}
	if tc0["id"] == "" || tc0["id"] != toolMsg["tool_call_id"] {
		t.Fatalf("tool_call_id mismatch: tc.id=%v toolMsg.tool_call_id=%v", tc0["id"], toolMsg["tool_call_id"])
	}
}

func TestOpenAIProxyIsolationReasoningStripAndRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 8, 20, 0, 0, 0, time.UTC)

	t.Run("direct_ignores_broken_env_proxy_and_strips_reasoning", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sseWrite(w,
				`{"id":"r1","choices":[{"index":0,"delta":{"reasoning_content":"内部思考不可见","content":"<think>再想想</think>你好呀"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":10}}`,
			)
		}))
		defer srv.Close()

		drv := New(Config{
			Name:          "api:direct",
			Dialect:       "deepseek",
			BaseURL:       srv.URL,
			APIKey:        "sk-test",
			Proxy:         "direct",
			EnvHTTPSProxy: "http://127.0.0.1:1", // 若走继承代理必然失败
		})
		defer drv.Close()

		res := drv.Invoke(context.Background(), brain.InvokeRequest{
			AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m", Prompt: []byte("hi"), Deadline: time.Now().Add(5 * time.Second),
		}, nil)
		if res.ErrorClass != brain.ErrNone || res.Text != "你好呀" {
			t.Fatalf("expected direct success with stripped text '你好呀', got err=%v text=%q", res.ErrorClass, res.Text)
		}
	})

	t.Run("429_retry_after_and_reset_headers", func(t *testing.T) {
		httpDate := now.Add(120 * time.Second).Format(http.TimeFormat)
		cases := []struct {
			name     string
			header   string
			val      string
			wantDiff time.Duration
		}{
			{"delta_seconds", "Retry-After", "90", 90 * time.Second},
			{"http_date", "Retry-After", httpDate, 120 * time.Second},
			{"ratelimit_duration", "X-Ratelimit-Reset-Requests", "1m30s", 90 * time.Second},
			{"ratelimit_unix", "X-Ratelimit-Reset-Tokens", fmt.Sprintf("%d", now.Add(45*time.Second).Unix()), 45 * time.Second},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set(tc.header, tc.val)
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"message":"rate limit exceeded"}}`)
				}))
				defer srv.Close()

				drv := New(Config{
					Name: "api:rl", Dialect: "openai", BaseURL: srv.URL, APIKey: "sk-test", Proxy: "direct", Clock: fixedClock{t: now},
				})
				defer drv.Close()
				res := drv.Invoke(context.Background(), brain.InvokeRequest{
					AttemptDir: t.TempDir(), RunNo: 0, Kind: "main", Model: "m", Prompt: []byte("hi"), Deadline: time.Now().Add(5 * time.Second),
				}, nil)
				if res.ErrorClass != brain.ErrRateLimited {
					t.Fatalf("expected ErrRateLimited, got %v", res.ErrorClass)
				}
				if !res.RetryAt.Equal(now.Add(tc.wantDiff)) {
					t.Fatalf("RetryAt mismatch: got %v, want %v", res.RetryAt, now.Add(tc.wantDiff))
				}
			})
		}
	})
}

// TestOpenAIUnallowedAndMalformedToolDoNotContinue 回归 C04：
// 余额仅够首轮时，分别注入未开放工具名与畸形参数 JSON，断言驱动直接以 ErrInvalidOutput 结束，
// 上游 HTTP 请求数严格为 1，不绕过网关预算预留发起续轮。
func TestOpenAIUnallowedAndMalformedToolDoNotContinue(t *testing.T) {
	cases := []struct {
		name     string
		toolName string
		toolArgs string
	}{
		{"unallowed_tool_name", "secret_admin_tool", `{}`},
		{"malformed_json_args", "history_search", `{"query":`},
		{"non_object_json_args", "history_search", `[1,2,3]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := upstreamCalls.Add(1)
				if n == 1 {
					chunk, _ := json.Marshal(map[string]any{
						"id": "r1",
						"choices": []map[string]any{{
							"index": 0,
							"delta": map[string]any{
								"tool_calls": []map[string]any{{
									"index": 0,
									"id":    "call_bad_1",
									"type":  "function",
									"function": map[string]any{
										"name":      tc.toolName,
										"arguments": tc.toolArgs,
									},
								}},
							},
							"finish_reason": "tool_calls",
						}},
						"usage": map[string]any{"prompt_tokens": 200, "completion_tokens": 50},
					})
					sseWrite(w, string(chunk))
					return
				}
				sseWrite(w, `{"id":"r2","choices":[{"index":0,"delta":{"content":"should not happen"},"finish_reason":"stop"}],"usage":{"prompt_tokens":300,"completion_tokens":50}}`)
			}))
			defer srv.Close()

			mcpSrv := startMockMCP(t, func(name string, args map[string]any) string {
				return "unexpected-mcp-call"
			})
			defer mcpSrv.Close()

			db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "c04.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ucfg := usage.DefaultConfig()
			// 余额仅够首轮预留（1500 <= 1550），不足以追加任何续轮预留
			ucfg.OutCap = 100
			ucfg.Protocol = 0
			ucfg.NewSessionExtraIn = 0
			ucfg.NewSessionExtraOut = 0
			ucfg.OverrunFraction = 0
			ucfg.Limits[usage.ScopeMention] = 1550
			ucfg.Limits[usage.ScopeTotal] = 1550
			ledger := usage.New(db, ucfg, nil, nil)
			resv, err := ledger.BeginFor(context.Background(), "api:c04", "att_"+tc.name, usage.ScopeMention, 200, true)
			if err != nil {
				t.Fatal(err)
			}

			drv := New(Config{
				Name: "api:c04", Dialect: "openai", BaseURL: srv.URL, APIKey: "sk-test", Proxy: "direct",
			})
			defer drv.Close()
			eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir(), GatewayURL: mcpSrv.URL}, brain.NewRegistry(drv))
			res := eng.Run(context.Background(), brain.RunSpec{
				Provider: "api:c04",
				Wak:      "wak_c04",
				Att:      "att_" + tc.name,
				Model:    "m",
				Prompt:   []byte("hi"),
				Deadline: time.Now().Add(5 * time.Second),
				MaxTurns: 4,
				Tools:    []string{"history_search"},
				Token:    "tok",
				Raw:      true,
				Usage:    resv,
			})
			if res.ErrorClass != brain.ErrInvalidOutput {
				t.Fatalf("expected ErrInvalidOutput, got %+v", res)
			}
			if got := upstreamCalls.Load(); got != 1 {
				t.Fatalf("expected exactly 1 upstream HTTP request, got %d", got)
			}
		})
	}
}

type writeFailConn struct {
	net.Conn
	wrote chan struct{}
	once  sync.Once
}

func (c *writeFailConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.wrote) })
	return 0, errors.New("connection reset while writing request")
}

func (c *writeFailConn) Read(p []byte) (int, error) {
	<-c.wrote
	return 0, io.ErrUnexpectedEOF
}

// TestOpenAIDeliveryAttributionDialWriteHeader 回归 C10：
// 覆盖拨号前失败、进入写入后报错、收到响应头后三种结果，
// 验证仅拨号前失败可撤销交付登记（结算 0 且 Unknown=false），进入写入后即便未完成也保留 Delivered=true 且按未知用量保守结算。
func TestOpenAIDeliveryAttributionDialWriteHeader(t *testing.T) {
	runWithTransport := func(t *testing.T, tr *http.Transport) (brain.Result, store.Settlement) {
		t.Helper()
		db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "c10.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ledger := usage.New(db, usage.DefaultConfig(), nil, nil)
		resv, err := ledger.BeginFor(context.Background(), "api:c10", "att_c10", usage.ScopeMention, 500, true)
		if err != nil {
			t.Fatal(err)
		}
		drv := New(Config{
			Name: "api:c10", Dialect: "openai", BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-test", Proxy: "direct",
		})
		defer drv.Close()
		drv.client.Transport = tr

		eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
		res := eng.Run(context.Background(), brain.RunSpec{
			Provider: "api:c10",
			Wak:      "wak_c10",
			Att:      "att_c10",
			Model:    "m",
			Prompt:   []byte("hi"),
			Deadline: time.Now().Add(5 * time.Second),
			MaxTurns: 1,
			Raw:      true,
			Usage:    resv,
		})
		if err := resv.Settle(context.Background()); err != nil {
			t.Fatal(err)
		}
		s, ok, err := db.GetSettlement(context.Background(), "att_c10")
		if err != nil || !ok {
			t.Fatalf("missing settlement: ok=%v err=%v", ok, err)
		}
		return res, s
	}

	t.Run("dial_failure_cancels_delivery", func(t *testing.T) {
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
			},
		}
		res, s := runWithTransport(t, tr)
		if res.Delivered() {
			t.Fatalf("dial failure should have Delivered=false, got %+v", res.Runs)
		}
		if res.UsageUnknown() {
			t.Fatalf("dial failure should have UsageUnknown=false")
		}
		if s.Unknown || s.Weighted != 0 {
			t.Fatalf("dial failure should cancel delivery and settle 0, got %+v", s)
		}
	})

	t.Run("write_error_keeps_delivery_and_marks_usage_unknown", func(t *testing.T) {
		tr := &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				t.Cleanup(func() { _ = c2.Close() })
				return &writeFailConn{Conn: c1, wrote: make(chan struct{})}, nil
			},
		}
		res, s := runWithTransport(t, tr)
		if !res.Delivered() {
			t.Fatalf("write failure must keep Delivered=true, got %+v", res.Runs)
		}
		if !res.UsageUnknown() {
			t.Fatalf("write failure must mark UsageUnknown=true")
		}
		if !s.Unknown || s.Weighted == 0 {
			t.Fatalf("write failure must keep delivery and settle conservatively as Unknown, got %+v", s)
		}
	})

	t.Run("response_header_keeps_delivery", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
		}))
		defer srv.Close()
		tr := &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}
		res, s := runWithTransport(t, tr)
		if !res.Delivered() || !res.UsageUnknown() || !s.Unknown || s.Weighted == 0 {
			t.Fatalf("500 response must keep Delivered=true, UsageUnknown=true and settle conservatively; got delivered=%v unknown=%v settlement=%+v",
				res.Delivered(), res.UsageUnknown(), s)
		}
	})
}

func TestDriverRetries503AndSucceeds(t *testing.T) {
	orig := retry503Backoffs
	retry503Backoffs = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond}
	defer func() { retry503Backoffs = orig }()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":503,"message":"This model is currently experiencing high demand.","status":"UNAVAILABLE"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","choices":[{"message":{"role":"assistant","content":"终于通了"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer srv.Close()

	d := New(Config{
		Name: "test", Dialect: "openai", BaseURL: srv.URL + "/v1", APIKey: "sk-test",
		Proxy: "direct", MaxOutputTokens: 256,
	})
	res := d.Invoke(context.Background(), brain.InvokeRequest{
		Model: "gpt-4o-mini", Prompt: []byte("hi"), AttemptDir: t.TempDir(), MaxTurns: 2,
		Deadline: time.Now().Add(5 * time.Second),
	}, nil)
	if res.ErrorClass != "" || res.Text != "终于通了" {
		t.Fatalf("expected retry success, got err=%q text=%q local=%q", res.ErrorClass, res.Text, res.LocalStop)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 HTTP attempts (2x503 + 1x200), got %d", hits.Load())
	}
	if !res.UsageKnown || res.Usage.Input != 10 || res.Usage.Output != 5 {
		t.Fatalf("expected UsageKnown=true after 503 retry recovery, got known=%v usage=%+v", res.UsageKnown, res.Usage)
	}
}

func TestGeminiTerminalUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chunk string
		class brain.ErrorClass
		known bool
	}{
		{"thoughts_only", `{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":100,"thoughtsTokenCount":800,"totalTokenCount":900}}`, brain.ErrOutputCap, true},
		{"incomplete", `{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":100}}`, brain.ErrOutputCap, false},
		{"blocked", `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`, brain.ErrContentBlocked, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				sseWrite(w, tc.chunk)
			}))
			defer srv.Close()
			drv := New(Config{Name: "api:gem", Dialect: "gemini-native", BaseURL: srv.URL + "/v1beta", APIKey: "k", Proxy: "direct"})
			defer drv.Close()
			tr, err := usage.New(db, usage.DefaultConfig(), nil, nil).BeginFor(ctx, drv.Name(), "att_cap", usage.ScopeMention, 1000, true)
			if err != nil {
				t.Fatal(err)
			}
			eng := brain.NewEngine(brain.EngineConfig{AttemptRoot: t.TempDir()}, brain.NewRegistry(drv))
			res := eng.Run(ctx, brain.RunSpec{Provider: drv.Name(), Wak: "wak_cap", Att: "att_cap", Model: "gemini-2.5-flash",
				Prompt: []byte("hi"), Deadline: time.Now().Add(10 * time.Second), MaxTurns: 2, Usage: tr, Raw: true})
			if res.OK || res.ErrorClass != tc.class || calls.Load() != 1 || len(res.Runs) != 1 || res.Runs[0].UsageKnown != tc.known {
				t.Fatalf("calls=%d result=%+v", calls.Load(), res)
			}
			if err := tr.Settle(ctx); err != nil {
				t.Fatal(err)
			}
			s, ok, err := db.GetSettlement(ctx, "att_cap")
			if err != nil || !ok || s.Unknown == tc.known || s.Weighted <= 0 || (tc.known && s.Weighted != 4100) {
				t.Fatalf("settlement=%+v err=%v", s, err)
			}
		})
	}
}

func TestReasoningEffortWirePresence(t *testing.T) {
	for _, effort := range []string{"", "none", "high"} {
		spec := ResolveDialect("openai", CompatOverrides{ReasoningEffort: effort})
		raw, err := (openaiCodec{}).EncodeRequest(wireRequest{Model: "gpt-6.1-terra", Dialect: spec})
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		got, present := body["reasoning_effort"]
		if present != (effort != "") || present && got != effort {
			t.Fatalf("effort=%q body=%s", effort, raw)
		}
	}
}
