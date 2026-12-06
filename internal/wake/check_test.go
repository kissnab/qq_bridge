package wake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

func (f *fx) report(state string) {
	f.t.Helper()
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error { return f.o.brain.Report(f.ctx, tx, state, "x", time.Time{}) }); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) refused(want string) {
	f.t.Helper()
	_, err := f.o.StartCheck(f.ctx)
	var r CheckRefused
	if !errors.As(err, &r) || !strings.Contains(r.Msg, want) {
		f.t.Fatalf("want refused %q, got %v", want, err)
	}
}

// AC-12-15：auth_failed 时检查成功，恢复 healthy；运行是 haiku、无工具、不保留会话、不解析格式
func TestCheckRecoversAuth(t *testing.T) {
	f := setup(t, brain.Result{OK: true})
	f.report(BrainAuthFailed)
	c, err := f.o.StartCheck(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if bs, _ := f.o.brain.Get(f.ctx); bs.CheckAtt != c.att {
		t.Fatalf("lease %+v", bs)
	}
	f.refused("已有检查或探测在进行") // 互斥
	out := c.Run(f.ctx)
	bs, _ := f.o.brain.Get(f.ctx)
	if bs.State != BrainHealthy || bs.CheckAtt != "" || !strings.Contains(out, "恢复为 healthy") {
		t.Fatalf("%+v %s", bs, out)
	}
	s := f.brain.specs[0]
	if s.Model != f.o.rt.Snapshot().ModelCheck || !s.Raw || !s.NoPersist || len(s.Tools) != 0 || s.ResumeID != "" || s.MaxTurns != 1 {
		t.Fatalf("spec %+v", s)
	}
	a, _, _ := store.Get[store.Attempt](f.ctx, f.db, "att_id = ?", c.att)
	if a.State != "succeeded" || a.Delivery != "intended" {
		t.Fatalf("attempt %+v", a)
	}
	if _, ok, _ := f.db.GetSettlement(f.ctx, c.att); !ok {
		t.Fatal("not settled")
	}
}

// AC-12-16：limited 等状态不调用模型
func TestCheckRefusedStates(t *testing.T) {
	for _, st := range []string{BrainLimited, BrainProxyDown, BrainConfigError} {
		f := setup(t)
		f.report(st)
		f.refused("大脑状态是 " + st)
		if f.brain.calls() != 0 {
			t.Fatal("model called")
		}
		if n, _ := store.Count[store.Reservation](f.ctx, f.db, ""); n != 0 {
			t.Fatal("reservation left behind")
		}
	}
}

// 探测进行中、Pro 使用率 0.9、每天 10 次：都不调用，准入整体回滚
func TestCheckAdmission(t *testing.T) {
	f := setup(t)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		if err := store.Insert(f.ctx, tx, &store.BrainProviderState{Provider: "claude", State: BrainHealthy, Since: time.Now(), ProbeAtt: "att_x"}); err != nil {
			return err
		}
		return nil
	})
	f.refused("已有检查或探测在进行")
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"probe_att": ""}, "provider = ?", "claude")
		return err
	})
	u := 0.92
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		return tx.UpsertProWindow(f.ctx, store.ProWindow{Name: "five_hour", Utilization: &u, Status: "allowed_warning", ObservedAt: time.Now(), ResetsAt: time.Now().Add(time.Hour)})
	})
	f.refused("Pro 使用率 92%")
	u = 0.1
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		return tx.UpsertProWindow(f.ctx, store.ProWindow{Name: "five_hour", Utilization: &u, Status: "allowed", ObservedAt: time.Now(), ResetsAt: time.Now().Add(time.Hour)})
	})
	for range CheckPerDay {
		c, err := f.o.StartCheck(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		c.Run(f.ctx)
	}
	f.refused("今天已经检查了 10 次")
	if n, _ := f.o.d.Ledger.CountToday(f.ctx, f.db, usage.ScopeMaintenance); n != CheckPerDay {
		t.Fatalf("count %d", n)
	}
}

// 检查失败：按错误分类更新状态；auth 失败保持 auth_failed，租约释放
func TestCheckFailure(t *testing.T) {
	f := setup(t, fail(brain.ErrAuth))
	c, err := f.o.StartCheck(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := c.Run(f.ctx)
	bs, _ := f.o.brain.Get(f.ctx)
	if bs.State != BrainAuthFailed || bs.CheckAtt != "" || !strings.Contains(out, "setup-token") {
		t.Fatalf("%+v %s", bs, out)
	}
}

// 检查期间别的槽位报告了更严重的故障：成功也不恢复
func TestCheckNoRecoverAfterWorse(t *testing.T) {
	f := setup(t, brain.Result{OK: true})
	f.report(BrainAuthFailed)
	c, err := f.o.StartCheck(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.report(BrainConfigError)
	out := c.Run(f.ctx)
	if bs, _ := f.o.brain.Get(f.ctx); bs.State != BrainConfigError || bs.CheckAtt != "" || !strings.Contains(out, "没有恢复") {
		t.Fatalf("%+v %s", bs, out)
	}
}

// 重启：检查中途停止，启动恢复清空租约、结束尝试
func TestCheckRecover(t *testing.T) {
	f := setup(t)
	c, err := f.o.StartCheck(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.o.Recover(f.ctx); err != nil {
		t.Fatal(err)
	}
	bs, _ := f.o.brain.Get(f.ctx)
	a, _, _ := store.Get[store.Attempt](f.ctx, f.db, "att_id = ?", c.att)
	if bs.CheckAtt != "" || a.State == "running" {
		t.Fatalf("%+v %+v", bs, a)
	}
}

// 会话中带过的关系网条目被删除：下一次唤醒关闭会话、新建（03 §6.2 relations_revoked）；只是改了内容则恢复同一个会话
func TestRelationsRevokedNewSession(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "people"), 0o700)
	p := filepath.Join(dir, "people", "10002.md")
	os.WriteFile(p, []byte("---\nqq: 10002\n---\n是维护者\n"), 0o600)
	f.o.d.Builder.SetRelations(relations.New(dir, nil, nil))
	f.runNow(f.enqueue(f.msg("一")).Wake)
	os.WriteFile(p, []byte("---\nqq: 10002\n---\n改过了\n"), 0o600)
	f.runNow(f.enqueue(f.msg("二")).Wake)
	if n, _ := store.Count[store.Session](f.ctx, f.db, ""); n != 1 {
		t.Fatalf("edit should resume, sessions %d", n)
	}
	os.Remove(p)
	f.runNow(f.enqueue(f.msg("三")).Wake)
	ss, _ := store.List[store.Session](f.ctx, f.db, "opened_at", 0, "")
	if len(ss) != 2 || ss[0].CloseReason != "relations_revoked" {
		t.Fatalf("%+v", ss)
	}
}

// 03 §5.1：校正之前暂停了：fixGate 不通过；gated 的尝试不计次数，唤醒回到 deferred
func TestFixGate(t *testing.T) {
	f := setup(t, brain.Result{ErrorClass: brain.ErrGated, Runs: []brain.RunRecord{{Delivered: true, ResultJSON: []byte(`{}`)}}})
	if err := f.o.fixGateFor(f.ctx, "claude", "att_x"); err != nil {
		t.Fatal(err)
	}
	f.o.Pause(f.ctx, time.Now().Add(time.Hour), "t")
	if err := f.o.fixGateFor(f.ctx, "claude", "att_x"); err == nil {
		t.Fatal("paused but passed")
	}
	f.o.Resume(f.ctx, "t")
	f.report(BrainLimited)
	if err := f.o.fixGateFor(f.ctx, "claude", "att_x"); err == nil {
		t.Fatal("limited without lease passed")
	}
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"probe_att": "att_x"}, "provider = ?", "claude")
		return err
	})
	if err := f.o.fixGateFor(f.ctx, "claude", "att_x"); err != nil {
		t.Fatal("lease holder blocked")
	}
	// gated 的结果：不计次数，deferred
	f2 := setup(t, brain.Result{ErrorClass: brain.ErrGated, Runs: []brain.RunRecord{{Delivered: true, ResultJSON: []byte(`{}`)}}})
	w := f2.runNow(f2.enqueue(f2.msg("在吗")).Wake)
	if w.State != StateDeferred || w.AttemptsCounted != 0 {
		t.Fatalf("%+v", w)
	}
	if s := f2.brain.specs[0]; s.BeforeFix == nil {
		t.Fatal("BeforeFix not set")
	}
}

// 评审 C-13：gateway_down 由自检恢复；检查期间别的槽位报了更严重的故障时，按版本比较不覆盖
func TestGatewayRecovery(t *testing.T) {
	f := setup(t)
	f.report(BrainGatewayDown)
	cur, _ := f.o.brain.Get(f.ctx)
	f.o.brain.checkOnce(f.ctx, cur, RecoveryChecks{Gateway: func(context.Context) error { return errors.New("down") }})
	if bs, _ := f.o.brain.Get(f.ctx); bs.State != BrainGatewayDown {
		t.Fatal("recovered while check fails")
	}
	f.o.brain.checkOnce(f.ctx, cur, RecoveryChecks{Gateway: func(context.Context) error { f.report(BrainConfigError); return nil }})
	if bs, _ := f.o.brain.Get(f.ctx); bs.State != BrainConfigError {
		t.Fatalf("worse fault overwritten: %s", bs.State)
	}
	f2 := setup(t)
	f2.report(BrainGatewayDown)
	cur, _ = f2.o.brain.Get(f2.ctx)
	f2.o.brain.checkOnce(f2.ctx, cur, RecoveryChecks{Gateway: func(context.Context) error { return nil }})
	if bs, _ := f2.o.brain.Get(f2.ctx); bs.State != BrainHealthy {
		t.Fatalf("not recovered: %s", bs.State)
	}
}

// 评审 R2：持有探测租约要求尝试编号非空。healthy 放行；limited 时空编号、别人的租约都拒绝；自己持有租约时放行
func TestFixGateLease(t *testing.T) {
	f := setup(t)
	if err := f.o.FixGate(f.ctx); err != nil {
		t.Fatal("healthy blocked")
	}
	f.report(BrainLimited)
	if err := f.o.FixGate(f.ctx); err == nil {
		t.Fatal("limited + empty lease passed for replay")
	}
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainProviderState](f.ctx, tx, map[string]any{"probe_att": "att_other"}, "provider = ?", "claude")
		return err
	})
	if err := f.o.fixGateFor(f.ctx, "claude", "att_me"); err == nil {
		t.Fatal("someone else's lease passed")
	}
	if err := f.o.FixGate(f.ctx); err == nil {
		t.Fatal("replay passed while another attempt probes")
	}
	if err := f.o.fixGateFor(f.ctx, "claude", "att_other"); err != nil {
		t.Fatal("lease holder blocked")
	}
}
