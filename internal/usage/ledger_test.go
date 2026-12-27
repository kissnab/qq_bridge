package usage

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/store"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time { return c.t }

func setup(t *testing.T, limits map[Scope]int64) (*Ledger, *store.DB, *clock) {
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := DefaultConfig()
	cfg.WIn, cfg.WCW, cfg.WCR, cfg.WOut = 1, 1, 1, 1 // 00 §6.4 的核对按各权重都为 1
	cfg.NewSessionExtraIn, cfg.NewSessionExtraOut, cfg.OverrunFraction = 0, 0, 0
	if limits != nil {
		cfg.Limits = limits
	}
	c := &clock{time.Date(2026, 11, 8, 12, 0, 0, 0, time.Local)}
	return New(db, cfg, c, nil), db, c
}

func reservation(t *testing.T, db *store.DB, att string) store.Reservation {
	var r store.Reservation
	_ = db.Write(context.Background(), func(tx *store.Tx) error {
		r, _, _ = tx.GetReservation(context.Background(), att)
		return nil
	})
	return r
}

// 00 §6.4 的数字核对：上一次输入 8,000，上一次输出按上限 4,000，工具结果 1,000，余量 500 → I_next 13,500，R_next 17,500
func TestToolResultBound(t *testing.T) {
	l, db, _ := setup(t, nil)
	ctx := context.Background()
	tr, err := l.Begin(ctx, "att_1", ScopeMention, 8000, false)
	if err != nil {
		t.Fatal(err)
	}
	r0 := reservation(t, db, "att_1")
	if r0.Total != 2*(8000+4000) || r0.Closing != 12000 {
		t.Fatalf("begin %+v", r0)
	}
	if err := tr.ToolResult(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	r1 := reservation(t, db, "att_1")
	// 追加 17,500，并把收尾余量从 12,000 补足到 17,500
	if r1.Total != r0.Total+17500+5500 || r1.Closing != 17500 || r1.LastInput != 13500 {
		t.Fatalf("after tool %+v", r1)
	}
}

func TestRequestDedupAndOverBudget(t *testing.T) {
	l, _, _ := setup(t, nil)
	ctx := context.Background()
	tr, _ := l.Begin(ctx, "att_1", ScopeMention, 1000, false) // 总额 2×(1000+4000)=10,000
	u := brain.Tokens{Input: 1000, Output: 10}
	if err := tr.Request(ctx, 0, "m", "a", u); err != nil {
		t.Fatal(err)
	}
	if err := tr.Request(ctx, 0, "m", "a", u); err != nil { // 同一 message.id 不重复计入
		t.Fatal(err)
	}
	if err := tr.Request(ctx, 0, "m", "b", brain.Tokens{Input: 2000}); !errors.Is(err, brain.ErrOverBudgetSignal) {
		t.Fatalf("expected over budget, got %v", err)
	}
}

func TestRunEndCorrectsAndAddsHiddenModel(t *testing.T) {
	l, db, _ := setup(t, nil)
	ctx := context.Background()
	tr, _ := l.Begin(ctx, "att_1", ScopeMention, 1000, true)
	_ = tr.MarkDelivering(ctx, 0)
	_ = tr.Request(ctx, 0, "opus", "a", brain.Tokens{Input: 100})
	_ = tr.Request(ctx, 0, "opus", "b", brain.Tokens{Input: 200})
	_ = tr.RunEnd(ctx, 0, brain.Tokens{Input: 300, Output: 50}, brain.ModelUsage{"opus": {Input: 300, Output: 50}, "haiku": {Input: 1200, Output: 20}}, true)
	var used int64
	_ = db.Write(ctx, func(tx *store.Tx) error { used, _ = tx.AttemptUsed(ctx, "att_1"); return nil })
	if used != 300+50+1200+20 {
		t.Fatalf("used %d", used)
	}
	if err := tr.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := tr.Settle(ctx); err != nil { // 只结算一次
		t.Fatal(err)
	}
	s, ok, _ := db.GetSettlement(ctx, "att_1")
	if !ok || s.Weighted != used {
		t.Fatalf("%+v", s)
	}
}

func TestSettleUnknownUsesReservation(t *testing.T) {
	l, db, _ := setup(t, nil)
	ctx := context.Background()
	tr, _ := l.Begin(ctx, "att_1", ScopeMention, 1000, false)
	_ = tr.MarkDelivering(ctx, 0)
	_ = tr.Request(ctx, 0, "opus", "a", brain.Tokens{Input: 100})
	_ = tr.Settle(ctx)
	s, _, _ := db.GetSettlement(ctx, "att_1")
	if s.Weighted != 10000 || !s.Unknown {
		t.Fatalf("%+v", s)
	}
}

func TestRunEndTotalAndProviderWindows(t *testing.T) {
	l, db, c := setup(t, nil)
	ctx := context.Background()
	tr, _ := l.BeginFor(ctx, "antigravity", "att_ag", ScopeMention, 1000, true)
	_ = tr.MarkDelivering(ctx, 0)
	if err := tr.RunEndTotal(ctx, 0, "gemini-2.5-pro", brain.Tokens{Input: 200, Output: 40}, true); err != nil {
		t.Fatal(err)
	}
	if err := tr.Settle(ctx); err != nil {
		t.Fatal(err)
	}
	s, ok, _ := db.GetSettlement(ctx, "att_ag")
	if !ok || s.Unknown || s.Weighted != 240 {
		t.Fatalf("settled=%+v ok=%v", s, ok)
	}

	// Claude 窗口拒绝不影响 antigravity
	l.SaveRateLimitReport(ctx, "claude", "att_c", brain.RateLimitReport{WindowName: "five_hour", Status: "rejected", ResetsAt: c.t.Add(time.Hour)})
	pc, _ := l.Pro(ctx, "claude")
	pa, _ := l.Pro(ctx, "antigravity")
	if !pc.Rejected || pa.Rejected {
		t.Fatalf("pc=%+v pa=%+v", pc, pa)
	}
}

// 两次尝试同时逼近总上限：只有一个能预留（00 §11.3 并发测试）
func TestConcurrentBeginNearLimit(t *testing.T) {
	l, _, _ := setup(t, map[Scope]int64{ScopeTotal: 15000, ScopeMention: 15000})
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	okN := 0
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := l.Begin(ctx, "att_"+string(rune('a'+i)), ScopeMention, 1000, false); err == nil {
				mu.Lock()
				okN++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if okN != 1 {
		t.Fatalf("ok=%d", okN)
	}
}

func TestProWindows(t *testing.T) {
	l, _, c := setup(t, nil)
	ctx := context.Background()
	ev := func(status, typ string, u5, u7 *float64, r5, r7 int64) json.RawMessage {
		w := map[string]any{}
		if u5 != nil || r5 != 0 {
			w["five_hour"] = map[string]any{"utilization": u5, "resetsAt": r5}
		}
		if u7 != nil || r7 != 0 {
			w["seven_day"] = map[string]any{"utilization": u7, "resetsAt": r7}
		}
		b, _ := json.Marshal(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": status, "rateLimitType": typ, "unifiedWindows": w}})
		return b
	}
	f := func(v float64) *float64 { return &v }
	now := c.t.Unix()
	l.SaveRateLimit(ctx, "att_1", ev("allowed", "five_hour", f(0.5), f(0.92), now+3600, now+86400))
	s, _ := l.Pro(ctx)
	if Tier(s.Utilization) != 0.9 {
		t.Fatalf("%+v", s)
	}
	// 5 小时窗口到期、7 天窗口仍超限：刹车不解除（00 §11.3）
	c.t = c.t.Add(2 * time.Hour)
	s, _ = l.Pro(ctx)
	if Tier(s.Utilization) != 0.9 {
		t.Fatalf("%+v", s)
	}
	// 没有使用率的事件不把已有使用率当作 0
	l.SaveRateLimit(ctx, "att_2", ev("rejected", "seven_day", nil, nil, 0, c.t.Unix()+86400))
	s, _ = l.Pro(ctx)
	if !s.Rejected || Tier(s.Utilization) != 0.9 {
		t.Fatalf("%+v", s)
	}
	// 7 天窗口到期后作废
	c.t = c.t.Add(25 * time.Hour)
	s, _ = l.Pro(ctx)
	if s.Rejected || s.Utilization != 0 {
		t.Fatalf("%+v", s)
	}
}

// 05 §6.5：预留带自己的输出上限（积压概要 800）：首次预留、过程中的暂记和追加都按它算；同时存在的聊天预留仍按 4,000
func TestCappedReservation(t *testing.T) {
	l, db, _ := setup(t, nil)
	ctx := context.Background()
	dg, err := l.BeginCapped(ctx, "dig_1", ScopeDigest, 5000, 800)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := l.Begin(ctx, "att_1", ScopeMention, 5000, false)
	if err != nil {
		t.Fatal(err)
	}
	rd, rc := reservation(t, db, "dig_1"), reservation(t, db, "att_1")
	if rd.Total != 2*(5000+800) || rd.OutCap != 800 || rc.Total != 2*(5000+4000) || rc.OutCap != 0 {
		t.Fatalf("%+v %+v", rd, rc)
	}
	if err := dg.Request(ctx, 0, "claude-haiku-5-5", "m1", brain.Tokens{Input: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := chat.Request(ctx, 0, "claude-opus-5-5", "m2", brain.Tokens{Input: 5000}); err != nil {
		t.Fatal(err)
	}
	var ud, uc int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		ud, _ = tx.AttemptUsed(ctx, "dig_1")
		uc, _ = tx.AttemptUsed(ctx, "att_1")
		return nil
	})
	if ud != 5800 || uc != 9000 { // 暂记：输入加各自的输出上限
		t.Fatalf("provisional %d %d", ud, uc)
	}
	if err := dg.Retry(ctx, 0); err != nil {
		t.Fatal(err)
	}
	// 追加：下一次输入 5000+800+500=6300，上界 6300+800=7100；收尾余量从 5800 补到 7100
	if r := reservation(t, db, "dig_1"); r.Total != rd.Total+7100+1300 || r.Closing != 7100 {
		t.Fatalf("after retry %+v", r)
	}
}

func TestPriorityGuards(t *testing.T) {
	ctx := context.Background()
	l, db, c := setup(t, map[Scope]int64{ScopeTotal: 1_000_000, ScopeReflection: 100_000})
	l.SetPriorityGuardEnabled(true)
	// 预留 730000，恰好剩 200000 + 70000。已登记的实耗不能重复扣减。
	tr, err := l.Begin(ctx, "check", ScopeCheck, 361_000, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Request(ctx, 0, "model", "msg", brain.Tokens{Input: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := tr.ToolResult(ctx, 10); !errors.Is(err, ErrPriorityReserved) {
		t.Fatalf("append: %v", err)
	}
	check := func() error {
		return db.Write(ctx, func(tx *store.Tx) error {
			return l.CheckInitialTx(ctx, tx, ScopeCheckFloor, 1000)
		})
	}
	if _, err := l.Begin(ctx, "blocked", ScopeCheck, 1000, false); !errors.Is(err, ErrPriorityReserved) {
		t.Fatalf("check: %v", err)
	}
	l.SetPriorityGuardEnabled(false)
	if err := check(); err != nil {
		t.Fatal("disable priority guard", err)
	}
	l.SetPriorityGuardEnabled(true)
	if _, err := l.BeginMaintainerFor(ctx, "claude", "direct", 1000, false); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"manual", "daily"} {
		if err := db.Write(ctx, func(tx *store.Tx) error {
			return store.Insert(ctx, tx, &store.ReflectionRun{RunID: kind, TriggerKind: kind,
				BusinessDay: l.windowKey(c.Now()), CutoffAt: c.Now(), State: "succeeded", InputSnapshot: json.RawMessage("{}")})
		}); err != nil {
			t.Fatal(err)
		}
		err := check()
		if (kind == "manual" && !errors.Is(err, ErrPriorityReserved)) || (kind == "daily" && err != nil) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

func TestPriorityEmergencyAndHardLimit(t *testing.T) {
	l, _, _ := setup(t, map[Scope]int64{ScopeTotal: 100_000})
	ctx := context.Background()
	if _, err := l.Begin(ctx, "old", ScopeCheck, 41_000, false); err != nil {
		t.Fatal(err)
	}
	l.SetPriorityGuardEnabled(true)
	if _, err := l.Begin(ctx, "ordinary", ScopePrivate, 1000, false); !errors.Is(err, ErrPriorityReserved) {
		t.Fatal(err)
	}
	if _, err := l.BeginMaintainerFor(ctx, "claude", "last", 1000, false); err != nil {
		t.Fatal(err)
	}
	var insufficient *ErrInsufficient
	if _, err := l.BeginMaintainerFor(ctx, "claude", "extra", 1000, false); !errors.As(err, &insufficient) {
		t.Fatal(err)
	}
}
