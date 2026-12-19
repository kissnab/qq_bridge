package autonomy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/router"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestFrozenAttentionBaseline(t *testing.T) {
	f := setup(t, true)
	f.must(f.publish(f.stage("chat_mention", 25), nil))
	rows, err := f.List(f.ctx, "reflection_main")
	f.must(err)
	call := gateway.Call{Kind: "reflection_main", BatID: core.NewID("bat"), CanWriteBatch: true,
		Audience: visibility.Audience{Kind: "reflection", CutoffPublishedAt: store.Ms(f.clock.Now()), Attention: rows}}
	f.must(f.publish(f.stage("chat_mention", 45), nil))
	got, err := f.ListForCall(f.ctx, call)
	f.must(err)
	if len(got) != 1 || got[0].IntervalMin != 25 {
		t.Fatal(got)
	}
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.Batch{ID: call.BatID, AttID: core.NewID("att"), State: "open", CreatedAt: f.clock.Now()})
	}))
	f.must(f.StageAttention(f.ctx, call, f.chat, 35, "复盘"))
	var conflict *memory.ConflictError
	if !errors.As(f.publish(call.BatID, nil), &conflict) {
		t.Fatal("stale reflection overwrote newer attention")
	}
	f.status(store.ChatLeft)
	f.status(store.ChatActive)
	if err := f.StageAttention(f.ctx, call, f.chat, 35, "旧代次"); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
}

func TestPriorityReserveDecision(t *testing.T) {
	for _, total := range []int64{60000, 10000} {
		f := setup(t, true)
		f.limits[usage.ScopeTotal] = total
		f.msg(false)
		f.poll()
		ds, err := f.DB.DecisionsByReason(f.ctx, "BUDGET_PRIORITY_RESERVED")
		f.must(err)
		// 最低启动开销 51500。60000 足够启动，但剩余额度低于保护额。
		if (len(ds) > 0) != (total == 60000) || f.runtime().PendingWak != "" {
			t.Fatal(total, ds)
		}
		f.reason("CHECK_GUARANTEE_DEFERRED")
	}
}

func TestPriorityReserveAtAttempt(t *testing.T) {
	f := setup(t, true)
	f.msg(false)
	f.poll()
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", f.runtime().PendingWak)
	f.must(err)
	if !ok {
		t.Fatal("no pending check")
	}
	w.DeferReason = "BUDGET_PRIORITY_RESERVED"
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return f.Return(f.ctx, tx, w) }))
	f.reason("BUDGET_PRIORITY_RESERVED")
	if f.runtime().PendingWak != "" || !f.job().DueAt.Equal(f.clock.Now()) {
		t.Fatal("missing immediate floor retry")
	}
}

func TestCheckBusinessDay(t *testing.T) {
	f := setup(t, true)
	if f.delay(0, 0) != time.Minute {
		t.Fatal("zero delay")
	}
	f.msg(false)
	f.clock.at = time.Date(2026, 12, 20, 23, 59, 0, 0, time.Local)
	f.must(f.Check(f.ctx, f.job()))
	w, ok, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", f.runtime().PendingWak)
	f.must(err)
	if !ok {
		t.Fatal("check not reserved")
	}
	f.clock.at = f.clock.at.Add(2 * time.Minute)
	f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return f.Finish(f.ctx, tx, w, true) }))
	if r := f.runtime(); r.FloorDay != "2026-12-20" || !r.LastReadAt.Equal(f.clock.Now()) {
		t.Fatal(r)
	}
}

type checkRunner struct {
	before, after func()
	calls atomic.Int32
}

func (b *checkRunner) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	if b.before != nil {
		b.before()
	}
	if err := spec.BeforeDeliver(ctx, 0); err != nil {
		return brain.Result{ErrorClass: brain.ErrDeliveryRecordFailed}
	}
	b.calls.Add(1)
	if b.after != nil {
		b.after()
	}
	return brain.Result{OK: true, Reply: brain.ChatReply{Silent: true},
		Runs: []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: true}}}
}

func (*checkRunner) Stage(context.Context, *store.Tx, wake.StageInput) (int, error) { return 0, nil }
func (*checkRunner) Kick() {}

func (f *fixture) installRunner() *checkRunner {
	b := &checkRunner{}
	cfg := ctxbuild.DefaultConfig()
	cfg.IdentityPath = filepath.Join(f.t.TempDir(), "identity.md")
	f.must(os.WriteFile(cfg.IdentityPath, []byte("测试身份"), 0600))
	id := core.Identity{SelfQQ: 10001, MaintainerQQ: 12345}
	f.Wake = wake.New(wake.Deps{DB: f.DB, Clock: f.clock, Runtime: f.Wake.Runtime(), Ledger: f.Ledger,
		Active: f.Service, OnReturnToSchedule: f.Return, Brain: b, Stager: b, Identity: id, Builder: ctxbuild.New(f.DB, cfg, id, f.clock)})
	return b
}

func (f *fixture) runCheck() store.Wake {
	id := f.runtime().PendingWak
	if id == "" {
		f.t.Fatal("no pending check")
	}
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Wake.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	f.Wake.Poke()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); {
		w, _, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", id)
		f.must(err)
		if w.State == wake.StateCancelled {
			e, _, err := store.Get[store.AutonomyEvent](f.ctx, f.DB, "event_key = ?", JobChatCheck+":"+id)
			f.must(err)
			if e.State != "released" || f.runtime().PendingWak != "" || !f.job().DueAt.After(f.clock.Now()) {
				f.t.Fatal("reservation or schedule", e)
			}
			return w
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatal("check did not return to schedule")
	return store.Wake{}
}

func (f *fixture) flag(seq int64, key string, value any) error {
	return f.DB.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](f.ctx, tx, map[string]any{key: value}, "msg_seq = ?", seq)
		return err
	})
}

func TestCheckRevalidatesAndReleases(t *testing.T) {
	for _, phase := range []string{"start", "delivery", "expired", "epoch", "new-mention", "debounce"} {
		t.Run(phase, func(t *testing.T) {
			f := setup(t, true)
			b := f.installRunner()
			seq := f.msg(false)
			f.poll()
			id := f.runtime().PendingWak
			recall := func() {
				if err := f.flag(seq, "recalled_at", store.Ms(f.clock.Now())); err != nil {
					t.Error(err)
				}
			}
			switch phase {
			case "start":
				recall()
			case "delivery":
				b.before = recall
			case "new-mention":
				newSeq := f.msg(false)
				f.must(f.flag(newSeq, "at_me", true))
			case "debounce":
				f.HasPendingDebounce = func(chat core.ChatKey) bool { return chat == f.chat }
			default:
				w, _, err := store.Get[store.Wake](f.ctx, f.DB, "wak_id = ?", id)
				f.must(err)
				if phase == "expired" {
					w.Triggers[0].Deadline = store.Ms(f.clock.Now())
				} else {
					w.Triggers[0].ChatEpoch++
				}
				f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error { return store.Put(f.ctx, tx, &w) }))
			}
			w := f.runCheck()
			if b.calls.Load() != 0 || (phase == "expired" && w.EndReason != "WAKE_EXPIRED") {
				t.Fatal(w)
			}
			if phase == "start" || phase == "delivery" {
				f.reason("CHECK_NO_NEW_MSG")
				if f.runtime().EmptyStreak != 1 || f.job().DueAt.Sub(f.clock.Now()) != 2*time.Hour {
					t.Fatal(f.runtime())
				}
			}
		})
	}
}

func TestCheckDefersExplicitTriggers(t *testing.T) {
	for _, key := range []string{"at_me", "reply_to_me", "name_mention"} {
		f := setup(t, true)
		f.must(f.flag(f.msg(false), key, true))
		f.poll()
		if f.runtime().PendingWak != "" {
			t.Fatal(key)
		}
		f.reason("WAKE_DEFERRED")
	}
}

func TestCheckRouterDebounce(t *testing.T) {
	for _, phase := range []string{"due", "publish-first", "enqueue-first"} {
		t.Run(phase, func(t *testing.T) {
			f := setup(t, true)
			b := f.installRunner()
			seq := f.msg(false)
			cfg := router.DefaultConfig()
			cfg.InputDebounce = time.Hour
			rt := router.New(f.DB, f.Wake, core.Identity{MaintainerQQ: 12345}, cfg, f.clock, nil)
			defer rt.Stop()
			f.HasPendingDebounce = rt.HasPendingDebounce
			// 模拟范围内的普通消息补齐为明确触发。Resubmit 同步模拟防抖到期。
			trigger := func() {
				if err := f.flag(seq, "at_me", true); err != nil {
					t.Error(err)
				}
				rt.OnMessage(f.ctx, seq)
				if !rt.HasPendingDebounce(f.chat) {
					t.Error("missing debounce")
				}
			}
			flush := func() {
				rt.Stop()
				rt.Resubmit(f.ctx, seq)
			}
			if phase == "due" {
				trigger()
				f.poll()
				if f.runtime().PendingWak != "" {
					t.Fatal("check admitted during debounce")
				}
			} else {
				f.poll()
				b.after = func() {
					trigger()
					if phase == "enqueue-first" {
						flush()
					}
				}
				f.runCheck()
				if b.calls.Load() != 1 {
					t.Fatal("did not reach publication")
				}
			}
			if phase != "enqueue-first" {
				flush()
			}
			cs, _, err := store.Get[store.ChatState](f.ctx, f.DB, "chat = ?", f.chat)
			f.must(err)
			p, ok, err := store.Get[store.Wake](f.ctx, f.DB, "kind = ? AND state = ?", wake.KindMention.Name, wake.StateQueued)
			f.must(err)
			if cs.ProcessedSeq >= seq || !ok || len(p.Triggers) != 1 || p.Triggers[0].MsgSeq != seq {
				t.Fatal(cs, p)
			}
		})
	}
}
