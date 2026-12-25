package digest_test

import (
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	review "github.com/kissnab/claude_bridge/internal/reflect"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestThreeProviderSummaryAccounting(t *testing.T) {
	cfg := config.Defaults()
	cfg.Reflect.MinEpisodeMsgs = 1
	cfg.Brain.Antigravity.AllowProd = boolP(true)
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"b": {APIKeyEnv: "B_KEY", Dialect: "openai", BaseURL: "https://example.com/v1", AllowProd: boolP(true), ModelChat: "same"},
	}
	cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "same"}
	cfg.Brain.Roles.Digest = config.RoleTarget{Provider: "api:b", Model: "same"}
	cfg.Brain.Roles.Summary = config.RoleTarget{Provider: "antigravity", Model: "same"}
	a := &mockDriver{name: "claude", caps: apiCaps(), invoke: okChatReply("你好")}
	b := &mockDriver{name: "api:b", caps: apiCaps(), invoke: okChatReply("这是同步概要驱动生成的内容，长度足够并且可以用于后续的聊天。")}
	c := &mockDriver{name: "antigravity", caps: brain.Capabilities{SupportsPerRequestUsage: true}, invoke: okChatReply(`{"summary":"群友聊天"}`)}
	e := newPhaseAEnv(t, cfg, a, b, c)
	ctx := e.ctx
	chat := core.GroupChat(91009)
	e.seedBacklogGroup(chat)
	var triggerSeq int64
	if err := e.db.Write(ctx, func(tx *store.Tx) error {
		now := e.clock.Now().Add(20 * time.Second)
		m := store.Message{
			Chat: chat, PlatformID: "trigger-short", Sender: core.QQPerson(20099), SenderName: "群友短消息",
			Kind: core.KindChat, Origin: "live", PlatformTime: now, ReceivedAt: now,
			Text: "总结下", Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "总结下"}}}, Flags: []string{},
		}
		if err := store.Insert(ctx, tx, &m); err != nil {
			return err
		}
		triggerSeq = m.Seq
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.enqueueAndRunOnce(chat, triggerSeq)
	ses, ok, err := store.Get[store.Session](ctx, e.db, "chat=?", chat)
	if err != nil || !ok || ses.Provider != "claude" {
		t.Fatal(ses, err)
	}
	if err := e.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "closed"}, "ses_id=?", ses.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s := review.New(review.Deps{DB: e.db, Config: cfg, Clock: e.clock, Runtime: e.rt, Digest: e.dig, Ledger: e.ledger})
	for range 2 {
		if err := s.Summarize(ctx, ses.ID); err != nil {
			t.Fatal(err)
		}
	}
	if a.CallCount() != 1 || b.CallCount() != 1 || c.CallCount() != 1 {
		t.Fatal(a.CallCount(), b.CallCount(), c.CallCount())
	}
	snap := e.rt.Snapshot()
	if !wake.ResolveSummaryTarget(snap, cfg, ses.Provider).Independent || wake.ResolveSummaryTarget(snap, cfg, c.Name()).Independent {
		t.Fatal("summary owner mismatch")
	}
	rows, err := store.List[store.UsageRequest](ctx, e.db, "", 0, "")
	if err != nil || len(rows) != 3 {
		t.Fatal(rows, err)
	}
	want := map[string]usage.Scope{"claude": usage.ScopeMention, "api:b": usage.ScopeDigest, "antigravity": usage.ScopeDigest}
	weight := e.ledger.Weighted(brain.Tokens{Input: 100, Output: 20})
	for _, q := range rows {
		run, ok, err := store.Get[store.AttemptRun](ctx, e.db, "att_id=? AND run_no=?", q.AttID, q.RunNo)
		if err != nil || !ok || q.Provisional || q.Model != "same" || q.Scope != string(want[run.Provider]) || q.Weighted != weight {
			t.Fatal(run, q, err)
		}
		delete(want, run.Provider)
	}
	if len(want) != 0 {
		t.Fatal(want)
	}
	for scope, count := range map[usage.Scope]int64{usage.ScopeTotal: 3, usage.ScopeDigest: 2, usage.ScopeMention: 1} {
		if left, err := e.ledger.Available(ctx, scope); err != nil || left != usage.DefaultConfig().Limits[scope]-count*weight {
			t.Fatal(scope, left, err)
		}
	}
}
