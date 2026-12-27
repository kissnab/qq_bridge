package reflect_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/output"
	review "github.com/kissnab/claude_bridge/internal/reflect"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools"
	"github.com/kissnab/claude_bridge/internal/tools/history"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type pipeline struct {
	*review.Service
	now time.Time
	b *ctxbuild.Builder
	g *gateway.Gateway
	o *wake.Orchestrator
	url string
	model func(brain.RunSpec) brain.Result
}

func (p *pipeline) Now() time.Time { return p.now }
func (p *pipeline) Run(_ context.Context, spec brain.RunSpec) brain.Result { return p.model(spec) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func insert[T any](t *testing.T, p *pipeline, v T) {
	t.Helper()
	must(t, p.DB.Write(t.Context(), func(tx *store.Tx) error { return store.Insert(t.Context(), tx, &v) }))
}

func read[T any](t *testing.T, p *pipeline, cond string, args ...any) T {
	t.Helper()
	v, ok, err := store.Get[T](t.Context(), p.DB, cond, args...)
	if !ok || err != nil {
		t.Fatal(cond, args, err)
	}
	return v
}

func newPipeline(t *testing.T, configure ...func(*config.Config)) *pipeline {
	ctx, dir := t.Context(), t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "pipeline.db"))
	must(t, err)
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults()
	for _, apply := range configure {
		apply(&cfg)
	}
	cfg.Paths.Data, cfg.Paths.Identity = dir, filepath.Join(dir, "identity.md")
	cfg.Reflect.MinEpisodeMsgs = 1
	must(t, os.WriteFile(cfg.Paths.Identity, []byte("身份"), 0600))
	p := &pipeline{now: time.Date(2026, 12, 10, 5, 0, 0, 0, time.FixedZone("CST", 8*3600))}
	id := core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}
	bc := ctxbuild.DefaultConfig()
	bc.IdentityPath = cfg.Paths.Identity
	p.b = ctxbuild.New(db, bc, id, p)
	p.g = gateway.New(db, p, nil)
	l := usage.New(db, usage.DefaultConfig(), p, nil)
	d := digest.New(db, p, l, digest.DefaultConfig(), p, nil)
	a := ops.NewAlerter(db, output.New(db, nil, nil, id, cfg, p, nil), p, nil)
	d.OnDisabled = func(c context.Context, class string) {
		a.Open(c, "digest_disabled", "digest_disabled", "normal", map[string]any{"reason": class})
	}
	p.Service = review.New(review.Deps{DB: db, Config: cfg, Clock: p, Brain: p, Ledger: l, Digest: d, Gateway: p.g})
	rt := wake.NewRuntimeStore(db, cfg, nil, l, p, nil)
	must(t, rt.Init(ctx))
	p.o = wake.New(wake.Deps{DB: db, Runtime: rt, Clock: p, Ledger: l, OnSessionClosed: p.ScheduleSummary})
	p.Runtime, p.Gate, p.Slot = p.o.Runtime(), p.o.ReflectionGate, p.o.ReflectionSlot
	d.State, d.AllowProd = p.o.BrainStates(), p.Runtime.AllowProd
	p.g.Register(tools.All(tools.Deps{History: p.b, Memory: p.Memory, ChatKinds: wake.ChatKinds()})...)
	p.g.Register(tools.Reflection{Service: p.Service})
	srv := httptest.NewServer(p.g)
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.Clone(r.Context())
	q.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(q)
}

func (p *pipeline) connect(ctx context.Context, token string) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	return c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: p.url, MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearer(token)}}, nil)
}

func call(t *testing.T, c *mcp.ClientSession, name string, args map[string]any, reject bool) string {
	t.Helper()
	res, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	must(t, err)
	if res.IsError != reject || len(res.Content) == 0 {
		t.Fatal(name, res)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func (p *pipeline) msg(t *testing.T, chat core.ChatKey, kind, text string, at time.Time) int64 {
	var seq int64
	must(t, p.DB.Write(t.Context(), func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(t.Context(), store.Message{Chat: chat, PlatformID: core.NewID("msg"), Sender: core.QQPerson(12345),
			FromSelf: kind == "long", Text: text, Segments: []core.Segment{{Type: kind, Data: map[string]any{"text": text}}}, PlatformTime: at, ReceivedAt: at})
		return err
	}))
	return seq
}

func (p *pipeline) session(t *testing.T, g core.ChatKey, from, to int64) string {
	ctx := t.Context()
	insert(t, p, store.Session{ID: "ses", Chat: g, State: "active", SystemParts: json.RawMessage(`{}`), ModelUsage: json.RawMessage(`{}`)})
	pl, err := p.b.Plan(ctx, ctxbuild.BuildSpec{Att: "att", Ses: "ses", Chat: g, FromSeq: from, ToSeq: to, Triggers: []int64{to}})
	must(t, err)
	built, err := p.b.Compose(ctx, pl)
	must(t, err)
	must(t, p.DB.Write(ctx, func(tx *store.Tx) error { return p.b.MarkSubmitted(ctx, tx, built.ManifestID, p.now) }))
	return built.ManifestID
}

func (p *pipeline) daily(t *testing.T) {
	ctx := t.Context()
	must(t, p.Daily(ctx, store.Job{}))
	must(t, p.Service.Run(ctx, p.now.AddDate(0, 0, -1).Format(time.DateOnly)))
}

func TestDigestDisabledNoQQ(t *testing.T) {
	p := newPipeline(t)
	g := core.GroupChat(1)
	id := p.session(t, g, 0, p.msg(t, g, "text", "同步补跑", p.now.Add(-2*time.Hour)))
	must(t, p.DB.Write(t.Context(), func(tx *store.Tx) error { return p.b.Settle(t.Context(), tx, id, true) }))
	calls := 0
	p.model = func(spec brain.RunSpec) brain.Result {
		calls++
		if spec.Wak == "digest" {
			return brain.Result{ErrorClass: brain.ErrConfig}
		}
		return brain.Result{OK: true}
	}
	p.daily(t)
	al := read[store.Alert](t, p, "type='digest_disabled'")
	n, err := store.Count[store.Outbox](t.Context(), p.DB, "")
	if err != nil || calls != 3 || !al.LastNotifiedAt.IsZero() || n != 0 {
		t.Fatal(calls, al, n, err)
	}
}

type limitedHistory struct{ history.Provider }

func (h limitedHistory) Tools() []gateway.ToolDef {
	defs := h.Provider.Tools()
	defs[0].MaxResultTokens = 100
	return defs
}

func TestDeliveryThroughMCPResetAndScheduler(t *testing.T) {
	ctx, p := t.Context(), newPipeline(t)
	g := core.GroupChat(1)
	at := p.now.Add(-2*time.Hour)
	first := p.msg(t, g, "text", "needle FIRST "+strings.Repeat("x", 450)+" SECRET_BACKFILL", at)
	p.msg(t, core.GroupChat(2), "text", "SECRET_OTHER", at)
	p.msg(t, g, "text", "needle SECRET_SECOND", at)
	last := p.msg(t, g, "text", "budget SECRET_BUDGET", at)
	long := p.msg(t, g, "long", "HEAD"+strings.Repeat("长", 300)+"SECRET_TAIL", at)
	id := p.session(t, g, last, long)
	insert(t, p, store.Attempt{ID: "att", SesID: "ses", State: "running"})
	// 保留实际 history_search handler，仅降低单次返回上限。
	gw := gateway.New(p.DB, p, nil)
	gw.Register(limitedHistory{history.Provider{S: p.b, Kinds: wake.ChatKinds()}})
	srv := httptest.NewServer(gw)
	defer srv.Close()
	p.url = srv.URL
	cfg := usage.DefaultConfig()
	cfg.Limits[usage.ScopeMention] = 100000
	tracker, err := usage.New(p.DB, cfg, p, nil).Begin(ctx, "att", usage.ScopeMention, 100, true)
	must(t, err)
	token, _ := gw.Open(gateway.OpenSpec{Att: "att", Ses: "ses", Chat: g, Manifest: id, Kind: wake.KindMention.Name,
		Allowed: []string{"history_search"}, Usage: tracker})
	cs, err := p.connect(ctx, token)
	must(t, err)
	got := call(t, cs, "history_search", map[string]any{"query": "needle"}, false)
	closing := call(t, cs, "history_search", map[string]any{"query": "budget"}, true)
	cs.Close()
	gw.Close("att")
	must(t, tracker.Settle(ctx))
	if !strings.Contains(got, "FIRST") || strings.Contains(got, "SECRET") || closing != gateway.Text(gateway.CtlBudgetClosing) {
		t.Fatal(got, closing)
	}
	_, err = p.o.ResetSession(ctx, g, "test")
	must(t, err)
	run := func() { must(t, p.Scheduler.RunInline(ctx, "summarize:ses", p.SummaryHandler())) }
	run()
	read[store.Job](t, p, "dedupe_key='summarize:ses' AND state='pending' AND attempts=0")
	must(t, p.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": "succeeded"}, "att_id='att'"); err != nil {
			return err
		}
		return p.b.Settle(ctx, tx, id, true)
	}))
	p.now = p.now.Add(time.Minute)
	var input string
	p.model = func(spec brain.RunSpec) brain.Result {
		input = string(spec.Prompt)
		return brain.Result{OK: true, Text: `{"summary":"交付摘要"}`}
	}
	run()
	links, err := store.List[store.SourceLink](ctx, p.DB, "position", 0, "owner_type='episode_ver'")
	if err != nil || len(links) != 2 || links[0].Position != first || links[1].Position != long ||
		!strings.Contains(input, "FIRST") || !strings.Contains(input, "HEAD") || strings.Contains(input, "SECRET") {
		t.Fatal(input, links, err)
	}
}

func TestTwoDaysGrantAndGroupIsolation(t *testing.T) {
	ctx, p := t.Context(), newPipeline(t)
	g, dm := core.GroupChat(1), core.PrivateChat(12345)
	insert(t, p, store.Chat{Key: g, Status: store.ChatActive})
	at := p.now.Add(-2*time.Hour)
	const secret = "深夜淡蓝色小夜灯"
	const public = "我喜欢春天"
	p.msg(t, g, "text", public, at)
	p.msg(t, g, "text", "群里天气", at)
	id := p.session(t, dm, 2, p.msg(t, dm, "text", secret, at))
	must(t, p.DB.Write(ctx, func(tx *store.Tx) error { return p.b.Settle(ctx, tx, id, true) }))
	p.msg(t, g, "text", "截止后", p.now)
	insert(t, p, store.Batch{ID: "original", State: "open", CreatedAt: at})
	var originals []memory.SaveMemoryResult
	for i, text := range []string{public, "群里天气"} {
		res, err := p.Memory.SaveMemory(ctx, memory.SaveMemoryRequest{BatID: "original", Op: "create",
			Audience: visibility.Audience{Kind: "group", Chat: g}, Category: "fact", EvidenceKind: "self_report",
			Content: text, SourceRefs: []string{fmt.Sprintf("m%d", i+1)}})
		must(t, err)
		originals = append(originals, res)
	}
	must(t, p.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := p.Memory.PublishBatchTx(ctx, tx, "original", at); err != nil {
			return err
		}
		_, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "published", "published_at": store.Ms(at)}, "bat_id='original'")
		return err
	}))
	insert(t, p, store.Grant{GrantID: "grant", MemID: originals[0].MemID, MemVerID: originals[0].VerID,
		Action: "allow", TargetScope: "all", CoveredSources: []string{"1"}, CreatedAt: at, EvidenceSeq: 1})
	var tokens []string
	p.model = func(spec brain.RunSpec) brain.Result {
		body := string(spec.Prompt)
		if spec.Wak == "digest" {
			if !strings.Contains(body, secret) {
				t.Fatal(body)
			}
			return brain.Result{OK: true, Text: `{"summary":"深夜淡蓝色小夜灯"}`}
		}
		if spec.Token == "" || slices.Contains(tokens, spec.Token) || !spec.NoPersist || spec.ResumeID != "" {
			t.Fatal("令牌或会话被复用")
		}
		tokens = append(tokens, spec.Token)
		c, err := p.connect(ctx, spec.Token)
		must(t, err)
		defer c.Close()
		if slices.Contains(spec.Tools, "history_search") {
			if !strings.Contains(body, secret) {
				t.Fatal("主复盘缺少对抗输入", body)
			}
			if len(tokens) == 1 {
				if !strings.Contains(call(t, c, "history_search", map[string]any{"ref": "m1"}, false), public) {
					t.Fatal("查证失败")
				}
				call(t, c, "history_search", map[string]any{"ref": "m4"}, true)
				for _, original := range originals {
					got := call(t, c, "memory_save", map[string]any{"op": "update", "mem_id": original.MemID,
						"category": "fact", "evidence_kind": "self_report", "content": secret}, true)
					if got != gateway.Text(gateway.CtlMemTargetForbidden) {
						t.Fatal(got)
					}
				}
				call(t, c, "memory_save", map[string]any{"op": "create", "source_refs": []string{"m1"},
					"category": "fact", "evidence_kind": "self_report", "content": secret}, false)
			}
		} else {
			if !strings.Contains(body, public) || strings.Contains(body+string(spec.SystemPrompt), secret) {
				t.Fatal(body)
			}
			if got := call(t, c, "memory_search", map[string]any{"query": secret}, false); strings.Contains(got, secret) {
				t.Fatal(got)
			}
			call(t, c, "mind_write", map[string]any{"doc": "self", "op": "replace", "content": public,
				"change_note": "公开偏好", "source_refs": []string{originals[0].MemID}}, false)
		}
		return brain.Result{OK: true}
	}
	p.daily(t)
	self := read[store.MindDoc](t, p, "doc_id='self'")
	p.now = p.now.AddDate(0, 0, 1)
	p.daily(t)
	if len(tokens) != 4 {
		t.Fatal("两日复盘未完整执行", len(tokens))
	}
	for _, token := range tokens {
		if cs, err := p.connect(ctx, token); err == nil {
			cs.Close()
			t.Fatal("旧令牌仍有效")
		}
	}
	for _, original := range originals {
		if read[store.Memory](t, p, "mem_id=?", original.MemID).VerID != original.VerID {
			t.Fatal("旧正文被改写")
		}
	}
	read[store.Memory](t, p, "visibility='reflection_only' AND content=?", secret)
	for _, group := range []core.ChatKey{g, core.GroupChat(99)} {
		res, err := p.Memory.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Kind: "group", Chat: group}, Query: secret})
		if err != nil || len(res.Hits) != 0 {
			t.Fatal(res, err)
		}
	}
	sys, _, _, err := p.b.System()
	if err != nil || !strings.Contains(string(sys), public) || strings.Contains(string(sys), secret) {
		t.Fatal(string(sys), err)
	}
	must(t, p.Rollback(ctx, self.VerID))
	rolled := read[store.MindDoc](t, p, "doc_id='self'")
	read[store.SourceLink](t, p, "owner_type='mind_doc_ver' AND owner_id=? AND source_ref=?", rolled.VerID, originals[0].VerID)
	if n, err := store.Count[store.Outbox](ctx, p.DB, ""); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
