package reflect

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

func seedBacklog(t *testing.T, s *Service, at time.Time, count int) []string {
	t.Helper()
	ctx := t.Context()
	var ids []string
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("v%04d", i)
			mem := fmt.Sprintf("m%04d", count-i)
			v := store.MemoryVersion{MemID: mem, VerID: id, Op: "create", Visibility: "private",
				Content: strings.Repeat("积", 500), Tags: []string{}, Subjects: []string{},
				Scope: json.RawMessage("[]"), MergedFrom: []store.MergedRef{}, CreatedAt: at}
			if err := store.Insert(ctx, tx, &v); err != nil {
				return err
			}
			pub := store.EntityPublish{EntityType: "memory", EntityID: mem, VerID: id, BatID: "bat-" + id, Op: v.Op, PublishedAt: at}
			if err := store.Insert(ctx, tx, &pub); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}))
	return ids
}

func TestMemoryBacklogAcrossDays(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	want := seedBacklog(t, s, f.now.Add(-2*time.Hour), 75)
	var got []string
	f.run = func(spec brain.RunSpec) bool {
		if f.open.Kind == "reflection_main" {
			for line := range strings.SplitSeq(string(spec.Prompt), "\n") {
				if strings.HasPrefix(line, "记忆 ") {
					got = append(got, strings.Fields(line)[2])
				}
			}
		}
		return true
	}
	for i := 0; i < 4; i++ {
		day := f.now.AddDate(0, 0, -1).Format(time.DateOnly)
		check(t, s.Daily(ctx, store.Job{}))
		before := len(got)
		check(t, s.Run(ctx, day))
		run := get[store.ReflectionRun](t, s, "run_id=?", day)
		if run.State != "succeeded" || run.MemoriesConsumed != len(got)-before || (i == 0 && (len(got) == 0 || len(got) >= len(want))) {
			t.Fatalf("第 %d 天消费异常：%d，累计交付 %d", i+1, run.MemoriesConsumed, len(got))
		}
		f.now = f.now.AddDate(0, 0, 1)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("积压记忆遗漏、重复或乱序：%v", got)
	}
}

func TestFrozenRetryTightensCompactBudget(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	ids := seedBacklog(t, s, f.now.Add(-2*time.Hour), 20)
	const day = "2026-12-09"
	check(t, s.Daily(ctx, store.Job{}))
	var full, compact string
	f.run = func(spec brain.RunSpec) bool {
		full = string(spec.Prompt)
		return false
	}
	if err := s.Run(ctx, day); err == nil || len(full) < 8000 {
		t.Fatal("首次 full 未按预期失败", err, len(full))
	}
	first := get[store.ReflectionRun](t, s, "run_id=?", day)
	cfg := usage.DefaultConfig()
	cfg.Limits[usage.ScopeReflection] = 250000
	s.Ledger = usage.New(s.DB, cfg, f, nil)
	f.run = func(spec brain.RunSpec) bool {
		if f.open.Kind == "reflection_main" {
			compact = string(spec.Prompt)
		}
		return true
	}
	check(t, s.Run(ctx, day))
	retry := get[store.ReflectionRun](t, s, "run_id=?", day)
	if retry.State != "succeeded" || retry.Scale != "compact" || string(first.InputSnapshot) != string(retry.InputSnapshot) {
		t.Fatal("降级未复用快照", retry.State, retry.Scale)
	}
	n := retry.MemoriesConsumed
	start := strings.Index(compact, "\n记忆 ")
	if n <= 0 || n >= len(ids) || !strings.HasPrefix(full, compact) || start < 0 || len(compact)-start > 8000 || strings.Count(compact, "\n记忆 ") != n {
		t.Fatal("降级交付与消费不符", n, len(compact))
	}
	next, err := freeze(ctx, s.DB, store.ReflectionRun{PrevCutoffAt: retry.CutoffAt, CutoffAt: retry.CutoffAt.AddDate(0, 0, 1)})
	check(t, err)
	if !slices.Equal(next.Memories, ids[n:]) {
		t.Fatal("降级后遗漏待补偿记忆", next.Memories)
	}
}

func TestDailyStatsAcrossUsageSettlement(t *testing.T) {
	ctx := t.Context()
	s, f := setup(t)
	cut := f.now.Add(-time.Hour)
	f.now = cut.Add(-time.Second)
	message(t, s, core.GroupChat(1), "截止前", f.now)
	l := usage.New(s.DB, usage.DefaultConfig(), f, nil)
	tr, err := l.Begin(ctx, "cross", usage.ScopePrivate, 100, false)
	check(t, err)
	check(t, tr.MarkDelivering(ctx, 1))
	tokens := brain.Tokens{Input: 11, CacheWrite: 13, CacheRead: 17, Output: 19}
	check(t, tr.Request(ctx, 1, "model", "request", tokens))
	f.now = cut
	check(t, s.Daily(ctx, store.Job{}))
	check(t, s.Run(ctx, "2026-12-09"))
	first := get[store.DailyStat](t, s, "day=?", "2026-12-09")
	if first.MsgsReceived != 1 || first.MsgsSent != 0 || first.InputTokens != 0 || first.OutputTokens != 0 {
		t.Fatal("首日误计暂记用量", first)
	}
	message(t, s, core.GroupChat(1), "截止点", f.now)
	f.now = cut.Add(10 * time.Second)
	check(t, tr.RunEnd(ctx, 1, tokens, nil, true))
	check(t, tr.Settle(ctx))
	put(t, s, store.Outbox{ID: "reply", Source: "reply", State: "sent", SentAt: f.now, Chat: core.GroupChat(1)})
	req := get[store.UsageRequest](t, s, "att_id=?", "cross")
	if req.Provisional || !req.At.Equal(cut.Add(-time.Second)) || !req.SettledAt.Equal(f.now) {
		t.Fatal(req)
	}
	old, err := stats(ctx, s.DB, get[store.ReflectionRun](t, s, "run_id=?", first.Day))
	check(t, err)
	if old.InputTokens != 0 || old.OutputTokens != 0 {
		t.Fatal("重算首日重复计入", old)
	}
	f.now = cut.AddDate(0, 0, 1)
	check(t, s.Daily(ctx, store.Job{}))
	check(t, s.Run(ctx, "2026-12-10"))
	second := get[store.DailyStat](t, s, "day=?", "2026-12-10")
	if second.MsgsReceived != 1 || second.MsgsSent != 1 || second.InputTokens != 41 || second.OutputTokens != 19 {
		t.Fatal("次日跨截止结算统计异常", second)
	}
}
