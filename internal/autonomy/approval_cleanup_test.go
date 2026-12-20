package autonomy

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/store"
)

type friendSnapshot struct{}

func (friendSnapshot) Do(context.Context, string, any) (onebot.Response, error) {
	return onebot.Response{Status: "ok", Data: json.RawMessage(`[{"user_id":777}]`)}, nil
}

func (friendSnapshot) DoLate(context.Context, string, any, func(onebot.Response)) (onebot.Response, error) {
	panic("friend sync must be read only")
}

func TestApprovalDeactivationInvalidatesPlans(t *testing.T) {
	for _, group := range []bool{true, false} {
		f := planFixture(t)
		f.Config.Autonomy.ApprovalEnabled = true
		f.Config.Identity.SelfQQ = 123
		p := ingest.New(ingest.Deps{DB: f.DB, Config: f.Config, Clock: f.clock,
			Identity: f.Config.IdentityInfo(), OnEpochChanged: f.OnEpochChanged})
		chat, want := f.chat, store.ChatLeft
		if !group {
			chat, want = core.PrivateChat(12345), store.ChatDisabled
			f.admit(chat)
			f.must(f.DB.Write(f.ctx, func(tx *store.Tx) error {
				friend := true
				return tx.TouchPerson(f.ctx, core.QQPerson(12345), "", &friend, f.clock.Now())
			}))
		}
		id := f.createPlan(f.planCall(), chat, time.Hour)
		old := f.plan(id)
		f.due(id)
		if group {
			f.job()
			p.Handle(f.ctx, onebot.Event{PostType: "notice", NoticeType: "group_decrease",
				SubType: "kick_me", UserID: 123, GroupID: 10001})
		} else {
			s := ingest.Approvals{Processor: p, Client: friendSnapshot{}, Sched: f.Sched}
			f.must(s.SyncFriends(f.ctx, store.Job{}))
		}
		c, ok, err := f.DB.GetChat(f.ctx, chat)
		f.must(err)
		if !ok || c.Status != want || c.ChatEpoch <= old.TargetEpoch {
			t.Fatal(c)
		}
		if plan := f.plan(id); plan.State != "invalid" || plan.FinishReason != "PLAN_INVALIDATED" {
			t.Fatal(plan.State, plan.FinishReason)
		}
		f.reason("PLAN_INVALIDATED")
		n, err := store.Count[store.Job](f.ctx, f.DB,
			"chat=? AND kind IN ('chat_check','plan_due') AND state IN ('pending','running')", chat)
		f.must(err)
		if n != 0 {
			t.Fatal(n)
		}
	}
}
