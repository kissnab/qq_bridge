package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

type approvalRig struct {
	t        *testing.T
	ctx      context.Context
	db       *store.DB
	s        *ingest.Approvals
	cmd      *ops.Ops
	now      time.Time
	mu       sync.Mutex
	calls    []string
	alerts   []string
	late     func(onebot.Response)
	timeout  bool
	response onebot.Response
	list     string
}

func (f *approvalRig) Now() time.Time { return f.now }

func (f *approvalRig) SendSystem(_ context.Context, text string) (string, error) {
	f.alerts = append(f.alerts, text)
	return "", nil
}

func (f *approvalRig) Do(_ context.Context, method string, _ any) (onebot.Response, error) {
	if method != "get_group_list" && method != "get_friend_list" {
		f.t.Errorf("unexpected %s", method)
	}
	return onebot.Response{Status: "ok", Data: json.RawMessage(f.list)}, nil
}

func (f *approvalRig) DoLate(ctx context.Context, method string, params any, late func(onebot.Response)) (onebot.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		f.t.Error("missing timeout")
	}
	p := params.(map[string]any)
	if p["flag"] != "SECRET" || method == "set_group_add_request" && (p["sub_type"] != "invite" || p["reason"] != "") ||
		method == "set_friend_add_request" && p["remark"] != "" {
		f.t.Error("bad request")
	}
	f.calls = append(f.calls, method)
	f.late = late
	if f.timeout {
		return onebot.Response{}, context.DeadlineExceeded
	}
	return f.response, nil
}

func (f *approvalRig) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func newApprovalRig(t *testing.T, enabled bool) *approvalRig {
	t.Helper()
	f := &approvalRig{t: t, ctx: context.Background(), now: time.Now().Truncate(time.Second)}
	db, err := store.Open(f.ctx, filepath.Join(t.TempDir(), "test.db"))
	f.must(err)
	t.Cleanup(func() { db.Close() })
	f.db = db
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = 111, 222
	cfg.Autonomy.Enabled, cfg.Autonomy.AttentionEnabled, cfg.Autonomy.ApprovalEnabled = true, true, enabled
	sch := scheduler.New(db, f, nil)
	auto := &autonomy.Service{DB: db, Config: cfg, Clock: f, Sched: sch}
	auto.Register()
	alert := ops.NewAlerter(db, f, f, nil)
	p := ingest.New(ingest.Deps{DB: db, Config: cfg, Identity: cfg.IdentityInfo(), Clock: f,
		Channel: f, Alerts: alert, OnEpochChanged: auto.OnEpochChanged})
	f.s = &ingest.Approvals{Processor: p, Client: f, Sched: sch}
	f.s.Register()
	f.cmd = ops.New(db, p, alert, f, nil, cfg.IdentityInfo(), cfg, f, nil)
	if enabled {
		f.cmd.RegisterApprovals(f.s)
	}
	f.must(sch.Recover(f.ctx))
	f.must(f.s.Recover(f.ctx))
	return f
}

func (f *approvalRig) row(target int64) store.Approval {
	f.t.Helper()
	a, ok, err := store.Get[store.Approval](f.ctx, f.db, "target_id=?", target)
	f.must(err)
	if !ok {
		f.t.Fatalf("missing approval %d", target)
	}
	return a
}

func requestEvent(group int64) onebot.Event {
	e := onebot.Event{PostType: "request", RequestType: "friend", UserID: 333, Time: 1234,
		Flag: "SECRET", Comment: "PRIVATE\n[CQ:at,qq=all]" + strings.Repeat("长", 90) + "尾"}
	if group != 0 {
		e.RequestType, e.SubType, e.GroupID = "group", "invite", group
	}
	return e
}

func (f *approvalRig) exec(args ...string) string {
	return f.cmd.Exec(f.ctx, ops.EntryLocal, args, "ctl")
}

func (f *approvalRig) code(entry ops.Entry, args ...string) string {
	f.t.Helper()
	out := f.cmd.Exec(f.ctx, entry, args, "ctl")
	_, tail, ok := strings.Cut(out, "/confirm ")
	if !ok {
		f.t.Fatal(out)
	}
	return strings.Fields(tail)[0]
}

func (f *approvalRig) verify(a store.Approval) {
	f.t.Helper()
	f.now = a.NextVerifyAt
	f.must(f.s.Sched.RunInline(f.ctx, "approval_verify:"+a.ActionID,
		scheduler.Handler{Kind: "approval_verify", Run: f.s.Verify, Timeout: 20 * time.Second}))
}

func TestApprovalCollectConfirmAndAdmit(t *testing.T) {
	t.Chdir(t.TempDir())
	f := newApprovalRig(t, true)
	add := requestEvent(999)
	add.SubType = "add"
	f.s.Handle(f.ctx, add)
	for _, group := range []int64{0, 444} {
		e := requestEvent(group)
		f.s.Handle(f.ctx, e)
		f.s.Handle(f.ctx, e)
	}
	if n, err := store.Count[store.ApprovalEvent](f.ctx, f.db, "1=1"); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Message](f.ctx, f.db, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if d, err := f.db.DecisionsByReason(f.ctx, "APPROVAL_DUPLICATE"); err != nil || len(d) != 2 {
		t.Fatal(d, err)
	}
	if len(f.alerts) != 2 {
		t.Fatal(f.alerts)
	}
	for _, text := range f.alerts {
		if strings.Contains(text, "PRIVATE") || strings.Contains(text, "SECRET") || !strings.Contains(text, "/pending") {
			t.Fatal(text)
		}
	}
	if text := f.exec("pending"); strings.Contains(text, "SECRET") || strings.Contains(text, "[CQ") ||
		!strings.Contains(text, "PRIVATE") || strings.Contains(text, "尾") {
		t.Fatal(text)
	}
	for i, target := range []int64{333, 444} {
		a := f.row(target)
		entry := []ops.Entry{ops.EntryQQ, ops.EntryLocal}[i]
		code := f.code(entry, "approve", a.ApvID)
		if len(f.calls) != i || f.cmd.Exec(f.ctx, entry, []string{"confirm", code}, "test") != "verifying" {
			t.Fatal(f.calls, f.row(target).State)
		}
		f.list = []string{`[{"user_id":333}]`, `[{"group_id":444}]`}[i]
		f.verify(f.row(target))
		if f.row(target).State != "approved" {
			t.Fatal(f.row(target).State)
		}
	}
	if strings.Join(f.calls, ",") != "set_friend_add_request,set_group_add_request" {
		t.Fatal(f.calls)
	}
	for _, k := range []core.ChatKey{core.GroupChat(444), core.PrivateChat(333)} {
		c, ok, err := f.db.GetChat(f.ctx, k)
		if err != nil || !ok || c.Status != store.ChatActive || c.ChatEpoch < 2 {
			t.Fatal(c, err)
		}
	}
	if _, ok, err := store.Get[store.AttentionState](f.ctx, f.db, "chat=?", core.GroupChat(444)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, err := store.Get[store.AttentionRuntime](f.ctx, f.db, "chat=?", core.GroupChat(444)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if n, err := store.Count[store.Job](f.ctx, f.db, "kind='chat_check' AND state='pending'"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := os.Stat("relations"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, list := range []string{"[]", `[{"user_id":1},{}]`, `[{"user_id":1}]`} {
		f.list = list
		f.must(f.s.SyncFriends(f.ctx, store.Job{}))
		p, ok, err := store.Get[store.Person](f.ctx, f.db, "person=?", core.QQPerson(333))
		if err != nil || !ok || p.IsFriend != (list != `[{"user_id":1}]`) {
			t.Fatal(p, err)
		}
	}
	c, _, err := f.db.GetChat(f.ctx, core.PrivateChat(333))
	if err != nil || c.Status != store.ChatDisabled {
		t.Fatal(c, err)
	}
}

func TestApprovalStaleTimeoutSweepAndLate(t *testing.T) {
	f := newApprovalRig(t, true)
	e := requestEvent(444)
	f.s.Handle(f.ctx, e)
	id := f.row(444).ApvID
	code := f.code(ops.EntryLocal, "approve", id)
	e.Time++
	f.s.Handle(f.ctx, e)
	if f.row(444).Revision != 2 || f.exec("confirm", code) != "APPROVAL_STALE_CONFIRM" || len(f.calls) != 0 {
		t.Fatal("stale confirmation accepted")
	}
	f.timeout = true
	if out := f.exec("confirm", f.code(ops.EntryLocal, "approve", id)); out != "APPROVAL_UNKNOWN" {
		t.Fatal(out)
	}
	e.Time++
	f.s.Handle(f.ctx, e)
	f.s.Handle(f.ctx, requestEvent(555))
	f.now = f.now.Add(7 * 24 * time.Hour)
	f.must(f.s.Sweep(f.ctx, store.Job{}))
	f.must(f.s.Recover(f.ctx))
	if f.row(444).State != "unknown" || f.row(444).Revision != 2 || f.row(555).State != "expired" || len(f.calls) != 1 {
		t.Fatal("sweep or replay")
	}
	if out := f.exec("approve-resolve", id, "rejected"); out != "APPROVAL_REJECTED" {
		t.Fatal(out)
	}
	f.late(onebot.Response{Status: "ok"})
	if f.row(444).State != "rejected" {
		t.Fatal("late response replaced resolution")
	}
	f.s.Handle(f.ctx, requestEvent(666))
	id = f.row(666).ApvID
	if f.exec("reject", id) != "APPROVAL_UNKNOWN" || f.exec("approve-resolve", id, "approved") != "APPROVAL_APPROVED" {
		t.Fatal(f.row(666).State)
	}
}

func TestApprovalRecoveryAndVerifyBackoff(t *testing.T) {
	f := newApprovalRig(t, true)
	for _, id := range []int64{444, 555} {
		f.s.Handle(f.ctx, requestEvent(id))
		if out := f.exec("confirm", f.code(ops.EntryLocal, "approve", f.row(id).ApvID)); out != "verifying" {
			t.Fatal(out)
		}
	}
	f.must(f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Job](f.ctx, tx, map[string]any{"state": "cancelled"}, "kind='approval_verify'"); err != nil {
			return err
		}
		if _, err := store.Update[store.ApprovalAction](f.ctx, tx, map[string]any{"state": "processing"},
			"apv_id IN (SELECT apv_id FROM approvals WHERE target_id=444)"); err != nil {
			return err
		}
		_, err := store.Update[store.Approval](f.ctx, tx, map[string]any{"state": "processing", "updated_at": store.Ms(f.now)}, "target_id=444")
		return err
	}))
	f.must(f.s.Recover(f.ctx))
	f.must(f.s.Recover(f.ctx))
	if f.row(444).State != "unknown" {
		t.Fatal("processing replayed")
	}
	for _, delay := range []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute} {
		a := f.row(555)
		if a.NextVerifyAt.Sub(f.now) != delay {
			t.Fatal(a.NextVerifyAt, f.now)
		}
		f.verify(a)
	}
	if a := f.row(555); a.State != "unknown" || a.VerifyAttempts != 4 || len(f.calls) != 2 {
		t.Fatal(a.State, a.VerifyAttempts, f.calls)
	}
}

func TestApprovalLastSlot(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			f := newApprovalRig(t, true)
			for i := int64(1); i <= 9; i++ {
				f.must(f.s.SetStatus(f.ctx, core.GroupChat(i), store.ChatActive, "test"))
			}
			f.timeout = true
			var commands [][]string
			for _, id := range []int64{444, 555} {
				f.s.Handle(f.ctx, requestEvent(id))
				commands = append(commands, []string{"confirm", f.code(ops.EntryLocal, "approve", f.row(id).ApvID)})
			}
			if allow {
				commands[1] = []string{"allow", "qq:g:555"}
			}
			results := make(chan string, 2)
			for _, args := range commands {
				go func() { results <- f.exec(args...) }()
			}
			out := <-results + " " + <-results
			if strings.Count(out, "APPROVAL_CAPACITY_LIMIT") != 1 || !strings.Contains(f.exec("allow", "qq:g:777"), "APPROVAL_CAPACITY_LIMIT") {
				t.Fatal(out)
			}
			for _, id := range []int64{444, 555} {
				if a := f.row(id); a.State == "unknown" && f.exec("approve-resolve", a.ApvID, "approved") != "APPROVAL_APPROVED" {
					t.Fatal("reserved slot lost")
				}
			}
			if n, err := store.Count[store.Chat](f.ctx, f.db, "type='group' AND status='active'"); err != nil || n != 10 {
				t.Fatal(n, err)
			}
		})
	}
}

func TestApprovalDenyAndInvalidFlag(t *testing.T) {
	f := newApprovalRig(t, true)
	f.s.Handle(f.ctx, requestEvent(444))
	f.exec("confirm", f.code(ops.EntryLocal, "approve", f.row(444).ApvID))
	f.exec("confirm", f.code(ops.EntryLocal, "deny", "qq:g:444"))
	f.list = `[{"group_id":444}]`
	f.verify(f.row(444))
	c, _, err := f.db.GetChat(f.ctx, core.GroupChat(444))
	if err != nil || c.Status != store.ChatDisabled || f.row(444).State != "failed" {
		t.Fatal(c, err)
	}
	f.s.Handle(f.ctx, requestEvent(555))
	if out := f.exec("reject", f.row(555).ApvID, "reason"); out != "APPROVAL_REJECTED" {
		t.Fatal(out)
	}
	f.response = onebot.Response{Status: "failed", Retcode: 1, Message: "invalid flag SECRET"}
	f.s.Handle(f.ctx, requestEvent(666))
	if out := f.exec("confirm", f.code(ops.EntryLocal, "approve", f.row(666).ApvID)); !strings.Contains(out, "/allow") ||
		strings.Contains(out, "SECRET") || f.row(666).State != "failed" {
		t.Fatal(out)
	}
}

func TestApprovalLateAndRejectCapacity(t *testing.T) {
	f := newApprovalRig(t, true)
	f.timeout = true
	f.s.Handle(f.ctx, requestEvent(444))
	id := f.row(444).ApvID
	if out := f.exec("confirm", f.code(ops.EntryLocal, "approve", id)); out != "APPROVAL_UNKNOWN" {
		t.Fatal(out)
	}
	f.late(onebot.Response{Status: "ok"})
	if f.row(444).State != "verifying" {
		t.Fatal("late success did not enqueue verification")
	}
	f.list = `[{"group_id":444}]`
	f.verify(f.row(444))
	f.s.Handle(f.ctx, requestEvent(555))
	id = f.row(555).ApvID
	if out := f.exec("reject", id); out != "APPROVAL_UNKNOWN" {
		t.Fatal(out)
	}
	for i := int64(1); i <= 9; i++ {
		f.must(f.s.SetStatus(f.ctx, core.GroupChat(i), store.ChatActive, "test"))
	}
	if out := f.exec("approve-resolve", id, "approved"); out != "APPROVAL_CAPACITY_LIMIT" || f.row(555).State != "unknown" {
		t.Fatal(out)
	}
	if out := f.exec("allow", "qq:g:444"); strings.Contains(out, "APPROVAL_CAPACITY_LIMIT") {
		t.Fatal(out)
	}
}

func TestApprovalDisabled(t *testing.T) {
	f := newApprovalRig(t, false)
	f.s.Handle(f.ctx, requestEvent(0))
	if f.cmd.IsCommand("approve") || len(f.calls) != 0 || len(f.alerts) != 1 {
		t.Fatal("P1 changed")
	}
	if n, err := store.Count[store.Approval](f.ctx, f.db, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Job](f.ctx, f.db, "kind LIKE 'approval_%' OR kind='friend_sync'"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
