package reflect

import (
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
)

func TestPlanSnapshotCutoffAndRetry(t *testing.T) {
	s, f := setup(t)
	s.Config.Autonomy.Enabled = true
	s.Config.Autonomy.PlansEnabled = true
	r := store.ReflectionRun{RunID: "r", TriggerKind: "manual", CutoffAt: f.now, PrevCutoffAt: f.now.Add(-24*time.Hour), InputSnapshot: []byte("{}")}
	put(t, s, r)
	publish := func(id string, at time.Time) {
		put(t, s, store.PlanVersion{PlanID: "p", VerID: id, Note: id, State: "scheduled", CreatedAt: at})
		put(t, s, store.EntityPublish{EntityType: "plan", EntityID: "p", VerID: id, BatID: id, Op: "update", PublishedAt: at})
	}
	publish("before", f.now.Add(-time.Hour))
	publish("after", f.now)
	for range 2 {
		x, err := s.prepare(t.Context(), &r)
		check(t, err)
		if len(x.Plans) != 1 || x.Plans[0].VerID != "before" {
			t.Fatal(x.Plans)
		}
		if x.Plans[0].Note != "before" {
			t.Fatal("wrong note")
		}
		r = get[store.ReflectionRun](t, s, "run_id='r'")
		if !r.SnapshotFrozen {
			t.Fatal("not frozen")
		}
		r.CutoffAt = f.now.Add(time.Hour)
	}
}
