package reflect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools/history"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type fake struct {
	now time.Time
	open gateway.OpenSpec
	run func(brain.RunSpec) bool
	input string
}

func (f *fake) Now() time.Time {
	return f.now
}
func (f *fake) Open(o gateway.OpenSpec) (string, []string) {
	f.open = o
	return o.Att, o.Allowed
}
func (f *fake) Close(string) {}
func (f *fake) Run(_ context.Context, s brain.RunSpec) brain.Result {
	return brain.Result{OK: f.run == nil || f.run(s)}
}
func (f *fake) Digest(_ context.Context, d ctxbuild.DigestInput) (ctxbuild.DigestOutput, error) {
	f.input = string(d.Prompt)
	return ctxbuild.DigestOutput{Text: `{"summary":"摘要","topics":[]}`}, nil
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Service, *fake) {
	t.Helper()
	d := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(d, "test.db"))
	check(t, err)
	t.Cleanup(func(){ db.Close() })
	cfg := config.Defaults()
	cfg.Paths.Data, cfg.Paths.Identity = d, filepath.Join(d, "identity.md")
	check(t, os.WriteFile(cfg.Paths.Identity, []byte("基础身份"), 0600))
	f := &fake{now: time.Date(2026, 12, 10, 5, 0, 0, 0, zone)}
	s := New(Deps{DB: db, Clock: f, Config: cfg, Brain: f, Gateway: f, Digest: f})
	return s, f
}

func put[T any](t *testing.T, s *Service, v T) {
	t.Helper()
	check(t, s.DB.Write(t.Context(), func(tx *store.Tx) error { return store.Insert(t.Context(), tx, &v) }))
}

func get[T any](t *testing.T, s *Service, where string, args ...any) T {
	t.Helper()
	v, ok, err := store.Get[T](t.Context(), s.DB, where, args...)
	if err != nil || !ok {
		t.Fatal(where, args, err)
	}
	return v
}

func message(t *testing.T, s *Service, chat core.ChatKey, body string, at time.Time) int64 {
	t.Helper()
	var seq int64
	check(t, s.DB.Write(t.Context(), func(tx *store.Tx) error {
		var err error
		seq, _, err = tx.InsertMessage(t.Context(), store.Message{Chat: chat, PlatformID: core.NewID("p"), Sender: core.QQPerson(12345), SenderName: "隐藏昵称", Text: body, ReceivedAt: at, PlatformTime: at})
		return err
	}))
	return seq
}

func TestSummaryDelivery(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	g := core.GroupChat(1)
	s.Config.Reflect.MinEpisodeMsgs = 2
	put(t, s, store.Session{ID: "ses", Chat: g, State: "active", SystemParts: json.RawMessage(`{}`), ModelUsage: json.RawMessage(`{}`)})
	put(t, s, store.Manifest{ID: "cm", SesID: "ses", Chat: g, Delivery: "succeeded"})
	for i, body := range []string{"头SECRET_TAIL_99", "其他群", "升级前", "补读SECRET_BACKFILL_88", "第二条", "预算失败"} {
		chat := g
		if i == 1 {
			chat = core.GroupChat(2)
		}
		seq := message(t, s, chat, body, f.now)
		if i >= 4 {
			continue
		}
		row := store.ManifestItem{ManifestID: "cm", Idx: i, Kind: "msg", Key: fmt.Sprint(seq), Outcome: "partial"}
		switch i {
		case 0: row.RenderedExcerpt = "头"
		case 1: row.Outcome = "included"
		case 3: row.DeliveryVerified = true; row.Kind, row.RenderedExcerpt = "backfill", "补读前半"
		}
		put(t, s, row)
	}
	o := wake.New(wake.Deps{DB: s.DB, Clock: f, OnSessionClosed: s.ScheduleSummary})
	_, err := o.ResetSession(ctx, g, "test")
	check(t, err)
	j := get[store.Job](t, s, "dedupe_key=?", "summarize:ses")
	check(t, s.SummaryJob(ctx, j))
	check(t, s.SummaryJob(ctx, j))
	if !strings.Contains(f.input, "头") || !strings.Contains(f.input, "[补读历史]") || !strings.Contains(f.input, "补读前半") {
		t.Fatal(f.input)
	}
	for _, bad := range []string{"SECRET", "其他群", "升级前", "第二条", "预算失败"} {
		if strings.Contains(f.input, bad) {
			t.Fatal(f.input)
		}
	}
	links, err := store.List[store.SourceLink](ctx, s.DB, "position", 0, "owner_type='episode_ver'")
	check(t, err)
	if len(links) != 2 || links[0].Position != 1 || links[1].Position != 4 {
		t.Fatal(links)
	}
	get[store.Decision](t, s, "reason_code='EPISODE_PARTIAL_NO_EXCERPT'")
	b := ctxbuild.New(s.DB, ctxbuild.DefaultConfig(), core.Identity{}, f)
	built, err := b.Build(ctx, ctxbuild.BuildSpec{Att: "next", Ses: "next", Chat: g, NewSession: true, FromSeq: 6, ToSeq: 6})
	check(t, err)
	if !strings.Contains(string(built.Prompt), "<recent_episodes>") {
		t.Fatal(string(built.Prompt))
	}
}

func tool(t *testing.T, s *Service, o gateway.OpenSpec) gateway.Call {
	id := core.NewID("tc")
	put(t, s, store.ToolCall{ID: id, AttID: o.Att, WakID: o.Wak, Status: "running", VersionIDs: json.RawMessage(`[]`), Meta: map[string]any{}})
	return gateway.Call{ID: id, Att: o.Att, Wak: o.Wak, Kind: o.Kind, BatID: o.BatID, Audience: o.Audience, CanWriteBatch: true, WriteFence: o.WriteFence}
}

func finish(t *testing.T, s *Service, c gateway.Call) {
	check(t, s.DB.Write(t.Context(), func(tx *store.Tx) error {
		_, err := store.Update[store.ToolCall](t.Context(), tx, map[string]any{"status": "ok"}, "tc_id=?", c.ID)
		return err
	}))
}

func TestIsolationHistoryAndStats(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	g := core.GroupChat(10)
	put(t, s, store.Chat{Key: g, Status: store.ChatActive})
	secret := "其实我特别怕黑，每晚必须开淡蓝色小夜灯"
	at := f.now.Add(-2*time.Hour)
	message(t, s, core.PrivateChat(12345), secret, at)
	message(t, s, g, "群查证", at)
	message(t, s, g, "截止后", f.now.Add(-30*time.Minute))
	put(t, s, store.Episode{Topics: []string{}, Speakers: []string{}, EpID: "e", SesID: "private", VerID: "ep", ToTime: at})
	put(t, s, store.EpisodeVersion{Topics: []string{}, Speakers: []string{}, EpID: "e", VerID: "ep", Summary: secret, Chat: core.PrivateChat(12345), FromSeq: 1, ToSeq: 1})
	put(t, s, store.SelfNoteVersion{NoteID: "note", VerID: "initial", Op: "create", Status: "open", Content: "待归档"})
	put(t, s, store.EntityHead{EntityType: "self_note", EntityID: "note", VerID: "initial", UpdatedAt: at})
	put(t, s, store.EntityPublish{EntityType: "self_note", EntityID: "note", VerID: "initial", Op: "create", BatID: "old", PublishedAt: at})
	cfg := ctxbuild.DefaultConfig()
	cfg.IdentityPath = s.Config.Paths.Identity
	b := ctxbuild.New(s.DB, cfg, core.Identity{}, f)
	h := (history.Provider{S: b}).Tools()[0]
	var first gateway.OpenSpec
	f.run = func(spec brain.RunSpec) bool {
		o := f.open
		c := tool(t, s, o)
		defer finish(t, s, c)
		if !spec.Raw || !spec.NoPersist || spec.ResumeID != "" {
			t.Fatal("会话隔离")
		}
		if o.Kind == "reflection_main" {
			first = o
			check(t, s.Archive(ctx, c, "note"))
			if !strings.Contains(string(spec.Prompt), secret) {
				t.Fatal("未读到私聊摘要")
			}
			c.Args = json.RawMessage(`{"ref":"m2"}`)
			res, err := h.Handler(ctx, c)
			check(t, err)
			if len(res.Items) != 1 || !strings.Contains(res.Items[0].Text, "群查证") {
				t.Fatal(res)
			}
			c.Args = json.RawMessage(`{"ref":"m3"}`)
			res, err = h.Handler(ctx, c)
			check(t, err)
			if res.Reason != "HIST_AFTER_CUTOFF" {
				t.Fatal(res)
			}
			if s.WriteMind(ctx, c, MindWriteArgs{Doc: "self", Op: "replace", Content: secret, ChangeNote: "x"}) == nil {
				t.Fatal("主复盘写入 self")
			}
			check(t, s.WriteMind(ctx, c, MindWriteArgs{Doc: "diary", Op: "replace", Content: secret}))
			_, err = s.Memory.SaveMemory(ctx, memory.SaveMemoryRequest{BatID: c.BatID, TcID: c.ID, Audience: c.Audience, Fence: c.WriteFence,
				Op: "create", Category: "event", EvidenceKind: "self_report", SourceRefs: []string{"m1"}, Content: "独有暂存记忆"})
			check(t, err)
			return true
		}
		if first.BatID != o.BatID || first.Ses == o.Ses || first.Att == o.Att || !slices.Equal(spec.Tools, []string{"memory_search", "mind_write"}) {
			t.Fatal("工具隔离")
		}
		if strings.Contains(string(spec.Prompt) + string(spec.SystemPrompt), "夜灯") {
			t.Fatal("私聊泄露")
		}
		hits, err := s.Memory.Search(ctx, memory.SearchRequest{BatchID: o.BatID, Audience: o.Audience, Query: "独有暂存记忆"})
		if err != nil || len(hits.Hits) > 0 {
			t.Fatal("暂存记忆泄露", err, hits)
		}
		a := MindWriteArgs{Doc: "self", Op: "replace", Content: "喜欢春天", ChangeNote: "公开偏好", SourceRefs: []string{"m1"}}
		if !errors.Is(s.WriteMind(ctx, c, a), ErrPrivate) {
			t.Fatal("未拒绝私聊来源")
		}
		a.SourceRefs = nil
		check(t, s.WriteMind(ctx, c, a))
		return true
	}
	check(t, s.Daily(ctx, store.Job{}))
	check(t, s.Run(ctx, "2026-12-09"))
	get[store.SelfNote](t, s, "note_id='note' AND status='archived'")
	sys, _, _, err := b.System()
	check(t, err)
	if strings.Contains(string(sys), "夜灯") || !strings.Contains(string(sys), "喜欢春天") {
		t.Fatal(string(sys))
	}
	n, err := store.Count[store.Outbox](ctx, s.DB, "")
	if err != nil || n != 0 {
		t.Fatal(n, err)
	}
	d := get[store.DailyStat](t, s, "day='2026-12-09'")
	if d.MsgsReceived != 2 {
		t.Fatal(d)
	}
	check(t, s.Export(ctx))
	raw, err := os.ReadFile(filepath.Join(s.dir, "stats", "2026-12-09.md"))
	check(t, err)
	if strings.Contains(string(raw), "隐藏昵称") || strings.Contains(string(raw), "夜灯") || strings.Contains(string(raw), "群查证") {
		t.Fatal(string(raw))
	}
	for _, kind := range wake.ChatKinds() {
		if slices.Contains(wake.Kinds[kind].Tools, "mind_write") {
			t.Fatal(kind)
		}
	}
}

func TestDelayedSnapshotRetryAndLateEpisode(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	const day = "2026-12-09"
	cut := f.now.Add(-time.Hour)
	before := cut.Add(-time.Hour)
	after := cut.Add(20*time.Minute)
	// 先实际暂存两次，再发布每个实体的唯一最终版本。
	f.now = before
	put(t, s, store.Batch{ID: "both", State: "open"})
	put(t, s, store.ReflectionRun{RunID: "2026-12-08", WakID: "prev", BatID: "both", State: "running", SnapshotFrozen: true, InputSnapshot: json.RawMessage(`{}`), PrevCutoffAt: before.AddDate(0, 0, -1)})
	for _, text := range []string{"中间版", "截止版"} {
		c := tool(t, s, gateway.OpenSpec{Wak: "prev", BatID: "both", Kind: "reflection_self", Audience: visibility.Audience{Kind: "self"}, WriteFence: memory.DefaultWriteFence("both")})
		check(t, s.WriteMind(ctx, c, MindWriteArgs{Doc: "self", Op: "replace", Content: text, ChangeNote: "测试"}))
		finish(t, s, c)
	}
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := s.Memory.PublishEntitiesTx(ctx, tx, "both", before); err != nil {
			return err
		}
		return publishDocs(ctx, tx, "both", before)
	}))
	v2 := get[store.MindDoc](t, s, "doc_id='self'").VerID
	n, err := store.Count[store.EntityPublish](ctx, s.DB, "bat_id='both'")
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	pub := func(kind, key, id string, at time.Time) {
		put(t, s, store.EntityPublish{BatID: "bat-" + id, EntityType: kind, EntityID: key, VerID: id, Op: "update", PublishedAt: at})
	}
	doc := func(key, id string, at time.Time) {
		put(t, s, store.MindDocVersion{DocID: key, VerID: id, Content: id, RiskFlags: []string{}})
		pub("mind_doc", key, id, at)
	}
	doc("self", "新版", after)
	doc("diary:2026-12-08", "原日记", before)
	for _, status := range []string{"open", "archived"} {
		put(t, s, store.SelfNoteVersion{NoteID: "note", VerID: status, Status: status, Op: "update", Content: "便签"})
		at := before
		if status == "archived" {
			at = after
		}
		pub("self_note", "note", status, at)
	}
	put(t, s, store.MemoryVersion{MemID: "late", VerID: "late", Op: "create", CreatedAt: cut.Add(-time.Minute), Content: "迟到记忆", Visibility: "private",
		Tags: []string{}, Subjects: []string{}, Scope: json.RawMessage(`[]`), MergedFrom: []store.MergedRef{}})
	pub("memory", "late", "late", cut.Add(5*time.Minute))
	message(t, s, core.GroupChat(1), "之前", before)
	message(t, s, core.GroupChat(1), "之后", cut.Add(30*time.Minute))
	f.now = cut.Add(time.Hour)
	check(t, s.Daily(ctx, store.Job{}))
	fail := true
	f.run = func(spec brain.RunSpec) bool {
		body := string(spec.Prompt)
		if !strings.Contains(body, "截止版") || strings.Contains(body, "中间版") || strings.Contains(body, "新版") || strings.Contains(body, "迟到记忆") {
			t.Fatal(body)
		}
		if f.open.Kind == "reflection_main" {
			if !strings.Contains(body, "原日记") || !strings.Contains(body, "便签") || strings.Contains(body, "修改后") {
				t.Fatal(body)
			}
			return true
		}
		return !fail
	}
	if err = s.Run(ctx, day); err == nil {
		t.Fatal("未模拟失败")
	}
	r := get[store.ReflectionRun](t, s, "run_id=?", day)
	var x Snapshot
	check(t, json.Unmarshal(r.InputSnapshot, &x))
	if !r.SnapshotFrozen || r.CutoffSeq != 1 || x.Self != v2 || !slices.Equal(x.Notes, []string{"open"}) || len(x.Memories) != 0 {
		t.Fatal(r, x)
	}
	if get[store.Batch](t, s, "bat_id=?", r.BatID).State != "discarded" {
		t.Fatal("失败批次未丢弃")
	}
	doc("diary:2026-12-08", "修改后", before.Add(time.Minute))
	put(t, s, store.Episode{EpID: "cross", SesID: "cross", VerID: "cross", ToTime: after, Topics: []string{}, Speakers: []string{}})
	put(t, s, store.EpisodeVersion{EpID: "cross", VerID: "cross", Summary: "跨界", Topics: []string{}, Speakers: []string{}})
	fail = false
	check(t, s.Run(ctx, day))
	if string(get[store.ReflectionRun](t, s, "run_id=?", day).InputSnapshot) != string(r.InputSnapshot) {
		t.Fatal("重建了快照")
	}
	check(t, s.Rollback(ctx, v2))
	if get[store.MindDoc](t, s, "doc_id='self'").VerID == v2 {
		t.Fatal("回滚未产生新版本")
	}
	f.run = nil
	for i := 0; i < 2; i++ {
		f.now = f.now.AddDate(0, 0, 1)
		check(t, s.Daily(ctx, store.Job{}))
		next := f.now.AddDate(0, 0, -1).Format(time.DateOnly)
		check(t, s.Run(ctx, next))
		if get[store.Episode](t, s, "ep_id='cross'").ReflectedDay != "2026-12-10" {
			t.Fatal("跨界摘要漏消费或重复消费")
		}
	}
}

func TestSelfSourceGrantCoverage(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	before := f.now.Add(-time.Hour)
	for _, body := range []string{"原来源", "新增来源"} {
		message(t, s, core.PrivateChat(12345), body, before)
	}
	r := store.ReflectionRun{CutoffSeq: 2, CutoffAt: f.now}
	m := visibility.MemoryView{MemID: "m", VerID: "v", Visibility: "private"}
	links := []store.SourceLink{
		{SourceType: "message", SourceRef: "1", Visibility: "private", Position: 1},
		{SourceType: "message", SourceRef: "2", Visibility: "private", Position: 2},
	}
	expect := func(n int, want bool) {
		t.Helper()
		ok, err := visibility.GloballyVisible(ctx, s.DB, m, links[:n], audience(r))
		check(t, err)
		if ok != want {
			t.Fatalf("sources=%d got=%v want=%v", n, ok, want)
		}
	}
	g := store.Grant{GrantID: "chat", MemID: "m", MemVerID: "v", TargetScope: "chat", TargetChat: core.GroupChat(1),
		Action: "allow", CoveredSources: []string{"1"}, CreatedAt: before, EvidenceSeq: 1}
	put(t, s, g)
	expect(1, false)
	g.GrantID, g.TargetScope, g.TargetChat = "all", "all", ""
	put(t, s, g)
	expect(1, true)
	expect(2, false)
	g.GrantID, g.CreatedAt, g.EvidenceSeq, g.CoveredSources = "late", f.now, 2, []string{"1", "2"}
	put(t, s, g)
	expect(2, false)
	r.CutoffAt = f.now.Add(time.Minute)
	expect(2, true)
}

func TestWriteMindArgErrorVsFence(t *testing.T) {
	ctx := t.Context()
	s, _ := setup(t)
	c := gateway.Call{Kind: "reflection_main", Audience: visibility.Audience{Kind: "reflection"}}
	var argErr gateway.ArgError
	if err := s.WriteMind(ctx, c, MindWriteArgs{Content: "漏了doc和op"}); !errors.As(err, &argErr) {
		t.Fatalf("missing doc should return ArgError, got %v", err)
	}
	if err := s.WriteMind(ctx, c, MindWriteArgs{Doc: "self", Op: "replace", Content: "越权", ChangeNote: "x"}); !errors.Is(err, memory.ErrWriteFenced) {
		t.Fatalf("reflection_main writing self should return ErrWriteFenced, got %v", err)
	}
}

func TestReflectionFreezesAttentionAtCutoff(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.Autonomy.Enabled, s.Config.Autonomy.AttentionEnabled = true, true
	check(t, s.Daily(ctx, store.Job{}))
	r := get[store.ReflectionRun](t, s, "run_id=?", "2026-12-09")
	chat := core.GroupChat(12345)
	put(t, s, store.Chat{Key: chat, Type: core.ChatGroup, Status: store.ChatActive, ChatEpoch: 3, StatusAt: r.CutoffAt.Add(-time.Hour)})
	for i, id := range []string{"old", "new"} {
		at := r.CutoffAt.Add(time.Duration(i-1) * time.Minute)
		put(t, s, store.AttentionVersion{Chat: chat, ChatEpoch: 3, VerID: id, IntervalMin: int64(20+i), Note: id, CreatedAt: at})
		put(t, s, store.EntityPublish{EntityType: "attention", EntityID: string(chat), VerID: id, BatID: "bat_"+id, Op: "update", PublishedAt: at})
	}
	put(t, s, store.AttentionState{Chat: chat, ChatEpoch: 3, VerID: "new", IntervalMin: 21, Note: "new", UpdatedAt: f.now})
	x, err := s.prepare(ctx, &r)
	check(t, err)
	if len(x.Attention) != 1 || x.Attention[0].VerID != "old" || x.Attention[0].ChatEpoch != 3 || x.Attention[0].Note != "old" {
		t.Fatal(x.Attention)
	}
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.AttentionState](ctx, tx, "chat = ?", chat)
		return err
	}))
	retry, err := s.prepare(ctx, &r)
	check(t, err)
	if len(retry.Attention) != 1 || retry.Attention[0].IntervalMin != 20 {
		t.Fatal(retry.Attention)
	}
}

func TestReflectOutcomeAuditAndEmptyPublicNotice(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	at := f.now.Add(-2 * time.Hour)
	g := core.GroupChat(77)
	put(t, s, store.Chat{Key: g, Status: store.ChatActive})
	put(t, s, store.Episode{Topics: []string{}, Speakers: []string{}, EpID: "ep_o1", SesID: "ses_o1", VerID: "ver_ep_o1", ToTime: at})
	put(t, s, store.EpisodeVersion{Topics: []string{}, Speakers: []string{}, EpID: "ep_o1", VerID: "ver_ep_o1", Summary: "聊了周末安排", Chat: g, FromSeq: 1, ToSeq: 5})

	var sawMainEvidence, sawSelfEmptyNotice bool
	f.run = func(spec brain.RunSpec) bool {
		body := string(spec.Prompt)
		if f.open.Kind == "reflection_main" {
			sawMainEvidence = strings.Contains(body, "evidence_kind") && strings.Contains(body, "禁止传摘要区间")
		}
		if f.open.Kind == "reflection_self" {
			sawSelfEmptyNotice = strings.Contains(body, "公开记忆候选为空")
		}
		// 模拟全程未调用写工具，直接返回空总结
		return true
	}
	check(t, s.Daily(ctx, store.Job{}))
	check(t, s.Run(ctx, "2026-12-09"))
	if !sawMainEvidence {
		t.Fatal("reflection_main prompt missing evidence_kind / single-ref guidance")
	}
	if !sawSelfEmptyNotice {
		t.Fatal("reflection_self prompt missing empty public candidate notice")
	}
	ds, err := s.DB.DecisionsByReason(ctx, "REFLECT_OUTCOME")
	check(t, err)
	if len(ds) != 1 || ds[0].Outcome != "no_write_attempt" {
		t.Fatalf("want 1 REFLECT_OUTCOME=no_write_attempt, got %+v", ds)
	}
}

func TestReflectionDefersOnBrainDownWithoutBurningRetries(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	check(t, s.Daily(ctx, store.Job{}))
	const day = "2026-12-09"

	brainDown := true
	s.Gate = func(context.Context, string) error {
		if brainDown {
			return errors.New("WAKE_BRAIN_DOWN")
		}
		return nil
	}

	// 连续多次在大脑未就绪时触发：应按 2 分钟退避重排，不消耗 retries，也不判 failed。
	for i := 0; i < 4; i++ {
		check(t, s.Run(ctx, day))
		r := get[store.ReflectionRun](t, s, "run_id=?", day)
		if r.State != "pending" || r.Retries != 0 {
			t.Fatalf("round %d: want pending/retries=0, got state=%s retries=%d", i, r.State, r.Retries)
		}
		j := get[store.Job](t, s, "dedupe_key=? AND state='pending'", "reflection:"+day)
		if !j.DueAt.Equal(f.now.Add(brainDownDeferDelay)) {
			t.Fatalf("round %d: want due=%v, got %v", i, f.now.Add(brainDownDeferDelay), j.DueAt)
		}
		f.now = f.now.Add(brainDownDeferDelay)
	}
	ds, err := s.DB.DecisionsByReason(ctx, "REFLECT_DEFERRED_BRAIN_DOWN")
	check(t, err)
	if len(ds) != 4 {
		t.Fatalf("want 4 REFLECT_DEFERRED_BRAIN_DOWN decisions, got %d", len(ds))
	}

	// 大脑恢复后，直接成功完成。
	brainDown = false
	check(t, s.Run(ctx, day))
	if r := get[store.ReflectionRun](t, s, "run_id=?", day); r.State != "succeeded" {
		t.Fatalf("want succeeded after brain recovery, got %s", r.State)
	}

	// 超过 8 小时窗口后运维手动 RetryDay 遇到大脑未就绪，仍应保留 Force=true 延期而非标 skipped。
	f.now = f.now.Add(12 * time.Hour)
	brainDown = true
	_, err = s.RetryDay(ctx, day)
	check(t, err)
	j := get[store.Job](t, s, "kind=? AND state='pending' AND dedupe_key LIKE 'reflection:retry:%'", core.JobReflection)
	check(t, s.RunJob(ctx, j))
	if r := get[store.ReflectionRun](t, s, "run_id=?", day); r.State != "pending" {
		t.Fatalf("force retry should stay pending on brain down, got %s", r.State)
	}
	deferred := get[store.Job](t, s, "dedupe_key=? AND state='pending'", "reflection:retry:"+day)
	var p reflectJobPayload
	check(t, json.Unmarshal(deferred.Payload, &p))
	if !p.Force || p.Day != day {
		t.Fatalf("force retry payload lost: %+v", p)
	}
}

func TestAttentionGuideOnlyInMainPhase(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s, f := setup(t)
		s.Config.Autonomy.Enabled, s.Config.Autonomy.AttentionEnabled = true, enabled
		calls := 0
		f.run = func(spec brain.RunSpec) bool {
			calls++
			want := enabled && f.open.Kind == "reflection_main"
			if strings.Contains(string(spec.SystemPrompt), "attention_set") != want ||
				slices.Contains(spec.Tools, "attention_set") != want {
				t.Fatal(enabled, f.open.Kind, spec.Tools)
			}
			return true
		}
		check(t, s.Daily(t.Context(), store.Job{}))
		check(t, s.Run(t.Context(), "2026-12-09"))
		if calls != 2 {
			t.Fatal(calls)
		}
	}
}
