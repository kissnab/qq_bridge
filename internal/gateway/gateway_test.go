package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

type rt struct{ tok string }

func (r rt) RoundTrip(q *http.Request) (*http.Response, error) {
	q = q.Clone(q.Context())
	q.Header.Set("Authorization", "Bearer "+r.tok)
	return http.DefaultTransport.RoundTrip(q)
}

type fakeUsage struct{ fail bool }

func (f *fakeUsage) ToolResult(context.Context, int64) error {
	if f.fail {
		return errors.New("insufficient")
	}
	return nil
}

type prov []ToolDef

func (p prov) Tools() []ToolDef { return p }

func setup(t *testing.T, defs ...ToolDef) (*Gateway, *store.DB, string) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	g := New(db, nil, nil)
	g.Register(prov(defs))
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return g, db, srv.URL
}

func connect(t *testing.T, url, tok string) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	return c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url, MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: rt{tok}}}, nil)
}

func call(t *testing.T, cs *mcp.ClientSession, name string) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

var obj = json.RawMessage(`{"type":"object"}`)

func def(name string, h func(context.Context, Call) (Result, error)) ToolDef {
	return ToolDef{Name: name, Description: "d", InputSchema: obj, Kinds: []string{"chat"}, Handler: h, MaxResultTokens: 50}
}

func TestTokenAndScope(t *testing.T) {
	ok := func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{{Text: "x", Sources: []string{"s"}}}}, nil
	}
	g, _, url := setup(t, def("a", ok), ToolDef{Name: "b", InputSchema: obj, Kinds: []string{"reflect"}, Handler: ok})
	if _, err := connect(t, url, "wrong"); err == nil {
		t.Fatal("wrong token accepted")
	}
	tok, names := g.Open(OpenSpec{Att: "att_1", Kind: "chat", Allowed: []string{"a", "b", "c"}})
	if len(names) != 1 || names[0] != "a" {
		t.Fatalf("scope %v", names)
	}
	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	lt, _ := cs.ListTools(context.Background(), nil)
	if len(lt.Tools) != 1 || lt.Tools[0].Name != "a" {
		t.Fatalf("list %+v", lt.Tools)
	}
	cs.Close()
	g.Close("att_1")
	if _, err := connect(t, url, tok); err == nil {
		t.Fatal("closed token accepted")
	}
	if tok, _ := g.Open(OpenSpec{Att: "att_2", Kind: "chat", Allowed: []string{"b"}}); tok != "" {
		t.Fatal("token issued with no tools")
	}
}

func TestCallPaths(t *testing.T) {
	g, db, url := setup(t,
		def("ok", func(context.Context, Call) (Result, error) {
			return Result{Items: []Item{{Text: "有来源", Sources: []string{"m1"}}, {Text: "没有来源"}}}, nil
		}),
		def("long", func(context.Context, Call) (Result, error) {
			return Result{Items: []Item{{Text: strings.Repeat("长", 30), Sources: []string{"m1"}}, {Text: strings.Repeat("长", 30), Sources: []string{"m2"}}}}, nil
		}),
		ToolDef{Name: "slow", InputSchema: obj, Kinds: []string{"chat"}, Timeout: 50 * time.Millisecond, Handler: func(ctx context.Context, _ Call) (Result, error) {
			<-ctx.Done()
			return Result{}, ctx.Err()
		}},
		def("boom", func(context.Context, Call) (Result, error) { return Result{}, errors.New("内部错误 /secret/path") }),
	)
	u := &fakeUsage{}
	tok, _ := g.Open(OpenSpec{Att: "att_1", Wak: "wak_1", Kind: "chat", Allowed: []string{"ok", "long", "slow", "boom"}, MaxCalls: 4, Usage: u})
	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if s, e := call(t, cs, "ok"); s != "有来源" || e {
		t.Fatalf("ok: %q", s)
	}
	if s, _ := call(t, cs, "long"); strings.Count(strings.Split(s, "\n")[0], "长") != 30 || strings.Count(s, "\n") != 1 || !strings.Contains(s, "省略") {
		t.Fatalf("long: %q", s)
	}
	if s, e := call(t, cs, "slow"); !e || !strings.Contains(s, "超时") {
		t.Fatalf("slow: %q", s)
	}
	if s, e := call(t, cs, "boom"); !e || strings.Contains(s, "secret") {
		t.Fatalf("boom: %q", s)
	}
	// 第 5 次：超过整次上限，收尾；之后再调用被拒绝
	if s, e := call(t, cs, "ok"); !e || !strings.Contains(s, "用完") {
		t.Fatalf("limit: %q", s)
	}
	if s, _ := call(t, cs, "ok"); !strings.Contains(s, "不能再用") {
		t.Fatalf("after closing: %q", s)
	}
	tcs, _ := store.List[store.ToolCall](context.Background(), db, "started_at, tc_id", 0, "att_id = ?", "att_1")
	got := []string{}
	for _, c := range tcs {
		got = append(got, c.Status+"/"+c.Reason)
	}
	want := "ok/,truncated/TOOL_RESULT_TRUNCATED,timeout/TOOL_TIMEOUT,error/TOOL_FAILED,denied/TOOL_LIMIT,denied/TOOL_AFTER_CLOSING"
	if strings.Join(got, ",") != want {
		t.Fatalf("records %v", got)
	}
	if tcs[0].Meta["withheld_no_source"] != float64(1) {
		t.Fatalf("meta %+v", tcs[0].Meta)
	}
}

// 预留失败：第一次改为收尾文字（05 §7.2 第 5 步）
func TestBudgetClosing(t *testing.T) {
	g, db, url := setup(t, def("ok", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{{Text: "x", Sources: []string{"m1"}}}}, nil
	}))
	tok, _ := g.Open(OpenSpec{Att: "att_1", Kind: "chat", Allowed: []string{"ok"}, Usage: &fakeUsage{fail: true}})
	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if s, e := call(t, cs, "ok"); !e || !strings.Contains(s, "额度") {
		t.Fatalf("%q", s)
	}
	tc, _, _ := store.Get[store.ToolCall](context.Background(), db, "att_id = ?", "att_1")
	if tc.Status != "budget_closing" {
		t.Fatal(tc.Status)
	}
}

// 05 §6.3、评审 C-13：网关自检只初始化和列出工具，不调用工具；网关停了就失败；自检用的令牌之后作废
func TestSelfCheck(t *testing.T) {
	g, db, _ := setup(t, def("a", func(context.Context, Call) (Result, error) { t.Fatal("called"); return Result{}, nil }),
		def("b", func(context.Context, Call) (Result, error) { return Result{}, nil }))
	if err := g.SelfCheck(context.Background()); err == nil {
		t.Fatal("passed without listening")
	}
	ln, _, err := g.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = g.Serve(ctx, ln); close(done) }()
	if err := g.SelfCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.Count[store.ToolCall](context.Background(), db, ""); n != 0 {
		t.Fatal("self check called a tool")
	}
	g.mu.Lock()
	left := len(g.byAtt)
	g.mu.Unlock()
	if left != 0 {
		t.Fatal("self-check token not revoked")
	}
	cancel()
	<-done
	if err := g.SelfCheck(context.Background()); err == nil {
		t.Fatal("passed after stop")
	}
}

func TestBackfillFinalDelivery(t *testing.T) {
	ctx := context.Background()
	first := strings.Repeat("a", 100) + "SECRET_BACKFILL_88"
	d := def("history_search", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{
			{Text: "hidden", Sources: []string{"forbidden"}, Backfill: &BackfillMeta{MsgSeq: 1, FullText: "hidden"}},
			{Text: first, Sources: []string{"msg:2"}, Backfill: &BackfillMeta{MsgSeq: 2, FullText: first}},
			{Text: "second", Sources: []string{"msg:3"}, Backfill: &BackfillMeta{MsgSeq: 3, FullText: "second"}},
		}}, nil
	})
	g, db, url := setup(t, d)
	for _, fail := range []bool{false, true} {
		att := "delivered"
		if fail {
			att = "closing"
		}
		tok, _ := g.Open(OpenSpec{Att: att, Manifest: att, Kind: "chat", Allowed: []string{d.Name}, Usage: &fakeUsage{fail: fail},
			Visibility: func(_ context.Context, _ core.ChatKey, src []string) error {
				if src[0] == "forbidden" {
					return errors.New("denied")
				}
				return nil
			}})
		cs, err := connect(t, url, tok)
		if err != nil {
			t.Fatal(err)
		}
		body, failed := call(t, cs, d.Name)
		cs.Close()
		g.Close(att)
		if failed != fail || strings.Contains(body, "SECRET") || strings.Contains(body, "second") {
			t.Fatal(body, failed)
		}
		rows, err := store.List[store.ManifestItem](ctx, db, "", 0, "manifest_id=?", att)
		if err != nil {
			t.Fatal(err)
		}
		if fail {
			if len(rows) != 0 || body != Text(CtlBudgetClosing) {
				t.Fatal(body, rows)
			}
		} else if len(rows) != 1 || rows[0].Key != "2" || rows[0].Outcome != "partial" || rows[0].RenderedExcerpt != first[:100] || !strings.HasPrefix(body, rows[0].RenderedExcerpt) { t.Fatal(body, rows) }
	}
}

func TestPerToolLimitDoesNotCloseOtherTools(t *testing.T) {
	search := def("search", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{{Text: "hit", Sources: []string{"m1"}}}}, nil
	})
	search.MaxPerAttempt = 2
	write := def("write", func(context.Context, Call) (Result, error) {
		return Result{Items: []Item{{Text: "saved", Sources: []string{"m1"}}}}, nil
	})
	g, db, url := setup(t, search, write)
	tok, _ := g.Open(OpenSpec{Att: "att_per_tool", Wak: "wak_1", Kind: "chat", Allowed: []string{"search", "write"}, MaxCalls: 10, Usage: &fakeUsage{}})
	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	for i := 0; i < 2; i++ {
		if s, e := call(t, cs, "search"); e || s != "hit" {
			t.Fatalf("search #%d: err=%v body=%q", i+1, e, s)
		}
	}
	// 第 3 次触发单工具上限，但不能锁死整次尝试
	if s, e := call(t, cs, "search"); !e || !strings.Contains(s, "其他工具仍可继续使用") {
		t.Fatalf("expected per-tool limit hint, err=%v body=%q", e, s)
	}
	// 仍可继续调用其他工具
	if s, e := call(t, cs, "write"); e || s != "saved" {
		t.Fatalf("expected other tool to still work after per-tool limit, err=%v body=%q", e, s)
	}

	tcs, err := store.List[store.ToolCall](context.Background(), db, "started_at, tc_id", 0, "att_id = ?", "att_per_tool")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(tcs))
	for _, c := range tcs {
		got = append(got, c.Tool+":"+c.Status+"/"+c.Reason)
	}
	want := "search:ok/,search:ok/,search:denied/TOOL_LIMIT,write:ok/"
	if strings.Join(got, ",") != want {
		t.Fatalf("records=%v want=%s", got, want)
	}
}
