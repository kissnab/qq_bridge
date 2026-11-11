package replay

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/store"
)

func runOnePoint(t *testing.T, f *fx, id string) string {
	t.Helper()
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.SamplePoint](f.ctx, tx, "smp_id = ?", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Point(f.ctx, id, 15, false); err != nil {
		t.Fatal(err)
	}
	out, err := f.s.StartRun(f.ctx, []string{id}, []string{"sonnet"}, nil, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	return out[len("回放 "):strings.Index(out, "：")]
}

func TestPersistentInfraInterruptsRun(t *testing.T) {
	f := setup(t)
	id := f.approved(30)
	for i := 0; i < 4; i++ {
		f.br.results = append(f.br.results, brain.Result{ErrorClass: brain.ErrAuth})
	}
	rpl := runOnePoint(t, f, id)
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "", 0, "rpl_id = ?", rpl)
	for _, it := range its {
		if it.State != "pending" {
			t.Fatalf("持续认证失败被记为候选结果：state=%s class=%s", it.State, it.ErrorClass)
		}
	}
	run, _, _ := store.Get[store.ReplayRun](f.ctx, f.db, "rpl_id = ?", rpl)
	if run.State != "interrupted" || !strings.Contains(run.Reason, "auth") {
		t.Fatalf("%+v", run)
	}
}

func TestRepeatedExportIsStable(t *testing.T) {
	f := setup(t)
	id := f.approved(30)
	rpl := runOnePoint(t, f, id)
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		return store.Insert(f.ctx, tx, &store.SampleBaseline{SmpID: id, Seq: 15, Outcome: "replied_sent", Reply: "唯一的实际回复"})
	}); err != nil {
		t.Fatal(err)
	}
	var labels []string
	for i := 0; i < 2; i++ {
		if _, err := f.s.Export(f.ctx, rpl); err != nil {
			t.Fatal(err)
		}
		its, _ := store.List[store.ReplayItem](f.ctx, f.db, "candidate", 0, "rpl_id = ?", rpl)
		var ls []string
		for _, it := range its {
			ls = append(ls, it.Candidate+"="+it.Label)
		}
		labels = append(labels, strings.Join(ls, ","))
	}
	if labels[0] != labels[1] { // 标签固定：旧页面的评分仍对应原来的候选
		t.Fatalf("labels changed: %v", labels)
	}
	p, err := os.ReadFile(filepath.Join(f.dir, "replay", rpl, "review.html"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(p), "唯一的实际回复"); n != 1 {
		t.Fatalf("连续导出两次后 actual 答案出现 %d 次，应该恰好一次", n)
	}
}

// 评审 C-14：回放的格式校正之前也检查全局暂停和大脑状态
func TestReplayPassesFixGate(t *testing.T) {
	f := setup(t)
	called := false
	f.s.run.FixGate = func(context.Context) error { called = true; return nil }
	id := f.approved(30)
	runOnePoint(t, f, id)
	if len(f.br.specs) == 0 || f.br.specs[0].BeforeFix == nil {
		t.Fatal("BeforeFix not passed")
	}
	_ = f.br.specs[0].BeforeFix(context.Background())
	if !called {
		t.Fatal("FixGate not used")
	}
}
