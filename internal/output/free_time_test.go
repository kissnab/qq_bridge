package output

import (
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestFreeTimeStageBlockedEvenOnRollback(t *testing.T) {
	e := newEnv(t, nil)
	for _, kind := range []string{"", core.JobFreeTime} {
		ctx := e.ctx
		if kind == "" {
			ctx = core.WithoutQQ(ctx)
		}
		err := e.db.Write(ctx, func(tx *store.Tx) error {
			_, err := e.s.Stage(ctx, tx, wake.StageInput{Kind: kind, Wak: "blocked", Chat: core.PrivateChat(maintQQ)})
			return err
		})
		if err == nil {
			t.Fatal("未拦截")
		}
	}
	ds, err := e.db.DecisionsByReason(e.ctx, "FREE_TIME_EGRESS_BLOCKED")
	if err != nil || len(ds) != 2 {
		t.Fatal(ds, err)
	}
	if n, err := store.Count[store.Outbox](e.ctx, e.db, "1=1"); err != nil || n != 0 ||
		len(e.fake.Calls("send_private_msg")) != 0 || len(e.fake.Calls("send_group_msg")) != 0 {
		t.Fatal(n, err)
	}
}
