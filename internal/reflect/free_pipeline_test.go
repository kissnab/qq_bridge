package reflect_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestFreeTimePrivateMemoryPlan(t *testing.T) {
	ctx, p := t.Context(), newPipeline(t, func(cfg *config.Config) {
		cfg.Autonomy.Enabled, cfg.Autonomy.PlansEnabled, cfg.Autonomy.FreeTimeEnabled = true, true, true
	})
	a := &autonomy.Service{DB: p.DB, Clock: p, Config: p.Config, Sched: p.Scheduler}
	p.g.Register(tools.Plans{Service: a})
	p.Memory.PublishPlanTx = a.PublishPlanTx
	p.FreeSlot = p.o.FreeTimeSlot
	// 四轮工具追加预留使用较小的输出上限。
	cfg := usage.DefaultConfig()
	cfg.OutCap = 1000
	p.Ledger = usage.New(p.DB, cfg, p, nil)
	target, source := core.PrivateChat(33333), core.PrivateChat(12345)
	insert(t, p, store.Chat{Key: target, Type: core.ChatPrivate, Status: store.ChatActive, ChatEpoch: 1})
	const secret = "淡蓝色小夜灯"
	seq := p.msg(t, source, "text", secret, p.now.Add(-time.Hour))
	insert(t, p, store.Batch{ID: "seed", State: "open", CreatedAt: p.now})
	m, err := p.Memory.SaveMemory(ctx, memory.SaveMemoryRequest{BatID: "seed", Op: "create",
		Audience: visibility.Audience{Kind: "private", Chat: source}, Category: "fact", EvidenceKind: "self_report",
		Content: secret, SourceRefs: []string{fmt.Sprintf("m%d", seq)}})
	must(t, err)
	must(t, p.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := p.Memory.PublishBatchTx(ctx, tx, "seed", p.now)
		return err
	}))
	var att string
	p.model = func(spec brain.RunSpec) brain.Result {
		att = spec.Att
		if !slices.Equal(spec.Tools, []string{"memory_search", "note_save", "mind_write", "plan_create", "plan_update", "plan_cancel", "plan_list"}) {
			t.Fatal(spec.Tools)
		}
		cs, err := p.connect(ctx, spec.Token)
		must(t, err)
		defer cs.Close()
		if got := call(t, cs, "memory_search", map[string]any{"query": secret}, false); !strings.Contains(got, secret) {
			t.Fatal(got)
		}
		call(t, cs, "plan_create", map[string]any{"target_chat": string(target), "note": secret,
			"due_at": p.now.Add(time.Hour).Format(time.RFC3339)}, false)
		call(t, cs, "note_save", map[string]any{"content": "便签"}, false)
		call(t, cs, "mind_write", map[string]any{"doc": "diary", "op": "append", "content": "日记"}, false)
		return brain.Result{OK: true, Runs: []brain.RunRecord{{Delivered: true}}}
	}
	must(t, p.FreeTime(ctx, store.Job{}))
	read[store.SessionExposure](t, p, "ses_id=? AND source_type='memory' AND source_ref=?", "att:"+att, m.MemID)
	plan := read[store.Plan](t, p, "target_chat=?", target)
	read[store.PlanContactItem](t, p, "plan_id=? AND ver_id=? AND source_ref=?", plan.PlanID, plan.VerID, m.MemID)
	if !plan.ExposureComplete || visibility.PlanVisible(ctx, p.DB, plan.PlanID, plan.VerID, plan.ExposureComplete, target) {
		t.Fatal(plan)
	}
	read[store.SelfNote](t, p, "content='便签'")
	read[store.MindDoc](t, p, "content='日记'")
	read[store.Reservation](t, p, "att_id=? AND scope='free_time' AND state='settled'", att)
	if n, err := store.Count[store.Outbox](ctx, p.DB, "1=1"); n != 0 || err != nil {
		t.Fatal(n, err)
	}
}
