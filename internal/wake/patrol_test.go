package wake

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func patrolFixture(t *testing.T, check, digest string, list ...string) *fx {
	t.Helper()
	f := setup(t)
	cfg := multiCfg(true)
	cfg.Schedule.Enabled = false
	cfg.Autonomy.Enabled, cfg.Autonomy.AttentionEnabled, cfg.Autonomy.ActiveSendEnabled = true, true, true
	cfg.Brain.ChatCheckIsolatedChats = list
	if check != "" {
		cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "main"}
		cfg.Brain.Roles.ChatLow = config.RoleTarget{Provider: "claude", Model: "low"}
		cfg.Brain.Roles.ChatCheck = config.RoleTarget{Provider: check, Model: "main"}
		cfg.Brain.Roles.Digest = config.RoleTarget{Provider: digest, Model: "summary"}
	}
	f.installRuntime(cfg, brain.NewRegistry(&stubDriver{name: "claude", caps: fullCaps()}, &stubDriver{name: "antigravity", caps: fullCaps()}))
	f.chat = core.GroupChat(30001)
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, f.chat, core.ChatGroup, "", time.Now()); err != nil {
			return err
		}
		_, _, err := tx.SetChatStatus(f.ctx, f.chat, store.ChatActive, "test", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fx) patrolTurn(kind Kind, text string) (brain.RunSpec, store.Attempt) {
	f.t.Helper()
	seq := f.msg(text)
	req := Request{Kind: kind.Name, Chat: f.chat}
	if kind.Name != KindCheck.Name {
		req.Trigger = store.Trigger{MsgSeq: seq, Sender: core.QQPerson(10002), Reason: "ROUTE_AT_ME"}
	}
	r, err := f.o.Enqueue(f.ctx, req)
	if err != nil || r.Outcome != Created {
		f.t.Fatal(r, err)
	}
	before := f.brain.calls()
	if w := f.runNow(r.Wake); w.State != StateSucceeded || f.brain.calls() <= before {
		f.t.Fatal(w)
	}
	spec := f.brain.specs[f.brain.calls()-1]
	att, ok, err := store.Get[store.Attempt](f.ctx, f.db, "att_id=?", spec.Att)
	if err != nil || !ok || att.State != "succeeded" {
		f.t.Fatal(att, err)
	}
	return spec, att
}

func TestPatrolRoutingAndRollout(t *testing.T) {
	for _, tc := range []struct {
		check string
		list  []string
		want  bool
	}{
		{"", nil, false},
		{"antigravity", nil, true},
		{"antigravity", []string{"qq:g:30001"}, true},
		{"antigravity", []string{"qq:g:30002"}, false},
		{"antigravity", []string{"none"}, false},
	} {
		f := patrolFixture(t, tc.check, "claude", tc.list...)
		f.window(.61, "allowed")
		spec, att := f.patrolTurn(KindCheck, "话题")
		s := f.o.rt.Snapshot()
		if f.o.useIndependentCheck(core.PrivateChat(12345), s) || spec.NoPersist != tc.want {
			t.Fatal(tc, spec.Provider, att)
		}
		if tc.want {
			if spec.Provider != "antigravity" || att.SessionDecision != "new:transient_chat_check" || len(f.o.lowChats) != 0 {
				t.Fatal(tc, att)
			}
			if n, err := store.Count[store.Session](f.ctx, f.db, "state IN ('active','transient')"); n != 0 || err != nil {
				t.Fatal(n, err)
			}
		} else if spec.Provider != "claude" || spec.Model != s.ForRole("chat_low").ModelChat {
			t.Fatal(tc, att)
		}
	}
}

func TestPatrolProviderHealthAndDigestOwner(t *testing.T) {
	for _, digest := range []string{"claude", "antigravity"} {
		f := patrolFixture(t, "antigravity", digest)
		s := f.o.rt.Snapshot()
		f.window(.95, "rejected")
		f.o.brain.reportBound(f.ctx, s.ForRole("chat"), brain.ErrAuth, time.Time{})
		w := store.Wake{ID: "patrol", Chat: f.chat, Kind: KindCheck.Name}
		var bound RuntimeSnapshot
		var reason string
		var healthy bool
		if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
			healthy = f.o.CheckHealthyTx(f.ctx, tx, f.chat)
			bound, reason = f.o.gate(f.ctx, tx, w, "att")
			return nil
		}); err != nil || !healthy || reason != "" || bound.Provider != "antigravity" {
			t.Fatal(err, reason, healthy)
		}
		if err := f.o.recheck(f.ctx, w, "att", bound); err != nil {
			t.Fatal(err)
		}
		d := ResolveDigestTarget(bound, bound.Config(), bound.Provider)
		if d.Provider != digest || d.Independent != (digest == "claude") || d.Driver != s.Driver(digest) {
			t.Fatal(d)
		}
	}
	f := patrolFixture(t, "antigravity", "claude")
	f.o.brain.reportBound(f.ctx, f.o.rt.Snapshot().ForRole("chat_check"), brain.ErrAuth, time.Time{})
	var healthy bool
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		healthy = f.o.CheckHealthyTx(f.ctx, tx, f.chat)
		return nil
	}); err != nil || healthy {
		t.Fatal(err, healthy)
	}
	if _, reason := f.admit(); reason != "" {
		t.Fatal(reason)
	}
	g := patrolFixture(t, "claude", "claude")
	g.window(.75, "allowed")
	if err := g.db.Write(g.ctx, func(tx *store.Tx) error {
		healthy = g.o.CheckHealthyTx(g.ctx, tx, g.chat)
		return nil
	}); err != nil || healthy {
		t.Fatal(err, healthy)
	}
}

type patrolMemory struct{ main string }

func (m *patrolMemory) Search(_ context.Context, req memory.SearchRequest) (memory.SearchResult, error) {
	if m.main == "" {
		m.main = req.Audience.SessionID
	}
	if req.Audience.SessionID != m.main {
		return memory.SearchResult{}, nil
	}
	return memory.SearchResult{Hits: []memory.SearchHit{{IsPrivateInjection: true,
		Memory: visibility.MemoryView{MemID: "secret", VerID: "v1", Content: "主聊私密材料"}}}}, nil
}

func TestTransientPreservesMainAndBackfillsUntilReset(t *testing.T) {
	f := patrolFixture(t, "antigravity", "claude")
	f.o.d.Builder.SetMemory(&patrolMemory{})
	closed := 0
	f.o.d.OnSessionClosed = func(context.Context, *store.Tx, string) error {
		closed++
		return nil
	}
	first, main := f.patrolTurn(KindMention, "你好")
	before, _, err := store.Get[store.Session](f.ctx, f.db, "ses_id=?", main.SesID)
	if err != nil || before.FirstPrivateInjectionAt.IsZero() || !strings.Contains(string(first.Prompt), "主聊私密材料") {
		t.Fatal(before, err)
	}
	spec, check := f.patrolTurn(KindCheck, "旁观材料")
	if !spec.NoPersist || spec.ResumeID != "" || spec.Baseline != nil || check.SesID == main.SesID ||
		strings.Contains(string(spec.Prompt), "主聊私密材料") || closed != 0 {
		t.Fatal(check, closed)
	}
	ses, _, err := store.Get[store.Session](f.ctx, f.db, "ses_id=?", check.SesID)
	if err != nil || ses.State != "closed" || ses.CloseReason != "transient_chat_check" || !ses.FirstPrivateInjectionAt.IsZero() || !ses.ExposureComplete {
		t.Fatal(ses, err)
	}
	after, _, err := store.Get[store.Session](f.ctx, f.db, "ses_id=?", main.SesID)
	if err != nil || after.State != "active" || after.LastWake != before.LastWake || !before.FirstPrivateInjectionAt.Equal(after.FirstPrivateInjectionAt) {
		t.Fatal(after, err)
	}
	resume, att := f.patrolTurn(KindMention, "为什么")
	if resume.ResumeID != "cs-1" || att.SesID != main.SesID || !strings.Contains(string(resume.Prompt), "<patrol_context>") ||
		!strings.Contains(string(resume.Prompt), "旁观材料") {
		t.Fatal(att, string(resume.Prompt))
	}
	f.patrolTurn(KindCheck, "下一轮")
	if n, err := f.o.ResetSession(f.ctx, f.chat, "test"); err != nil || n != 1 || closed != 1 {
		t.Fatal(n, err, closed)
	}
	cold, att := f.patrolTurn(KindMention, "新对话")
	if cold.ResumeID != "" || main.SesID == att.SesID || strings.Contains(string(cold.Prompt), "<patrol_context>") {
		t.Fatal(att)
	}
}

func TestPatrolSameTargetReuseAndIncompatibleSystem(t *testing.T) {
	f := patrolFixture(t, "claude", "claude")
	_, first := f.patrolTurn(KindCheck, "开场")
	spec, second := f.patrolTurn(KindCheck, "接着说")
	if spec.NoPersist || spec.ResumeID == "" || first.SesID != second.SesID {
		t.Fatal(first, second)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Session](f.ctx, tx, map[string]any{"system_hash": "old"}, "ses_id=?", first.SesID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	spec, third := f.patrolTurn(KindCheck, "变更后")
	if !spec.NoPersist || third.SesID == first.SesID {
		t.Fatal(third)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "ses_id=? AND state='active'", first.SesID); n != 1 || err != nil {
		t.Fatal(n, err)
	}
}

func TestTransientRetryAndRecover(t *testing.T) {
	f := patrolFixture(t, "antigravity", "claude")
	_, main := f.patrolTurn(KindMention, "主聊")
	for _, class := range []brain.ErrorClass{brain.ErrSessionLost, brain.ErrInvalidOutput} {
		f.brain.results = []brain.Result{fail(class), ok("[沉默]")}
		_, success := f.patrolTurn(KindCheck, "重试")
		failed, found, err := store.Get[store.Attempt](f.ctx, f.db, "wak_id=? AND state='failed'", success.WakID)
		if err != nil || !found || failed.SesID == success.SesID {
			t.Fatal(failed, success, err)
		}
		if n, err := store.Count[store.Session](f.ctx, f.db, "ses_id=? AND state='lost' AND close_reason='transient_aborted'", failed.SesID); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if n, err := store.Count[store.Batch](f.ctx, f.db, "bat_id=? AND state='discarded'", failed.BatID); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		for _, id := range []string{"interrupted", "orphan"} {
			if err := store.Insert(f.ctx, tx, &store.Session{ID: id, State: "transient", Chat: f.chat, FirstPrivateInjectionAt: time.Now().Add(-2 * time.Hour), ModelUsage: []byte("{}"), SystemParts: []byte("{}")}); err != nil {
				return err
			}
		}
		if err := store.Insert(f.ctx, tx, &store.Batch{ID: "bat", AttID: "att", State: "open"}); err != nil {
			return err
		}
		return store.Insert(f.ctx, tx, &store.Attempt{ID: "att", WakID: "crash", BatID: "bat", SesID: "interrupted", State: "preparing", Delivery: "none"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.o.SweepSessions(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "state='transient'"); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if err := f.o.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "state='lost' AND close_reason='crash_recover'"); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Batch](f.ctx, f.db, "bat_id='bat' AND state='discarded'"); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "ses_id=? AND state='active'", main.SesID); n != 1 || err != nil {
		t.Fatal(n, err)
	}
}

func TestPatrolHotRolloutAndConnectionRotation(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	old := rt.Snapshot()
	chat := core.GroupChat(30001)
	var main store.Session
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		main, _, _, err = f.o.chooseSession(f.ctx, tx, chat, "claude", "chat", "system", map[string]string{}, old)
		if err != nil {
			return err
		}
		_, err = store.Update[store.Session](f.ctx, tx, map[string]any{"claude_session_id": "before"}, "ses_id=?", main.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	saveHot(t, pair, "stop", "[brain]\nchat_check_isolated_chats=[' NONE ']\n"+hotConfig+extraAPI, "first")
	if res := rt.Apply(f.ctx, "stop", false); !res.Applied || res.RestartNeeded {
		t.Fatal(res)
	}
	stopped := rt.Snapshot()
	if !f.o.useIndependentCheck(chat, old) || f.o.useIndependentCheck(chat, stopped) || stopped.ProviderRev != old.ProviderRev {
		t.Fatal("灰度变更不应影响旧快照或连接版本")
	}
	saveHot(t, pair, "rotate", hotConfig+extraAPI, "second")
	if res := rt.Apply(f.ctx, "rotate", false); !res.Applied || res.RestartNeeded {
		t.Fatal(res)
	}
	next := rt.Snapshot().ForRole("chat_check")
	if next.ProviderRev <= old.ProviderRev || !f.o.useIndependentCheck(chat, next) {
		t.Fatal(next.target())
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		ses, fresh, _, err := f.o.chooseSessionForWake(f.ctx, tx, chat, next.Provider, next.ModelChat, "system", map[string]string{}, true, next)
		if !fresh || ses.State != "transient" || ses.ID == main.ID {
			t.Error("连接轮换后巡群复用了主聊")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "ses_id=? AND state='active'", main.ID); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

type patrolConflict struct{ calls int }

func (p *patrolConflict) PublishBatchTx(context.Context, *store.Tx, string, time.Time) (int, error) {
	p.calls++
	if p.calls == 1 {
		return 0, &memory.ConflictError{}
	}
	return 0, nil
}

func TestPatrolConflictDiscardsOnlyFailedAttempt(t *testing.T) {
	f := patrolFixture(t, "antigravity", "claude")
	_, main := f.patrolTurn(KindMention, "主聊")
	f.o.d.Memory = &patrolConflict{}
	_, final := f.patrolTurn(KindCheck, "冲突后重试")
	failed, found, err := store.Get[store.Attempt](f.ctx, f.db, "wak_id=? AND error_class='publish_conflict'", final.WakID)
	if err != nil || !found || failed.SesID == final.SesID || failed.SesID == main.SesID {
		t.Fatal(failed, final, err)
	}
	if n, err := store.Count[store.Batch](f.ctx, f.db, "bat_id=? AND state='discarded'", failed.BatID); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Session](f.ctx, f.db, "ses_id=? AND state='active'", main.SesID); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

type patrolActive struct{}

func (patrolActive) CheckGateTx(context.Context, *store.Tx, store.Wake) (string, error) {
	return "", nil
}
func (patrolActive) ReserveContactTx(context.Context, *store.Tx, store.Wake) (bool, error) {
	return true, nil
}
func (patrolActive) ReserveMessagesTx(context.Context, *store.Tx, store.Wake) error {
	return nil
}
func (patrolActive) Finish(context.Context, *store.Tx, store.Wake, bool) error {
	return nil
}

func TestPatrolPublishingSpeechOnlyAuditsClose(t *testing.T) {
	f := patrolFixture(t, "antigravity", "claude")
	f.o.d.Active = patrolActive{}
	f.o.d.OnSessionClosed = func(context.Context, *store.Tx, string) error {
		t.Error("发布阶段不应触发摘要")
		return nil
	}
	f.brain.results = []brain.Result{ok("巡群发言")}
	_, att := f.patrolTurn(KindCheck, "群友消息")
	got := f.o.d.Stager.(*fakeStager).got
	if len(got) != 1 || got[0].Ses != att.SesID || got[0].Bat != att.BatID || len(got[0].Reply.Messages) != 1 {
		t.Fatal(got)
	}
	if n, err := store.Count[store.Decision](f.ctx, f.db, "subject_id=? AND reason_code='SESSION_CLOSED'", att.SesID); n != 1 || err != nil {
		t.Fatal(n, err)
	}
}
