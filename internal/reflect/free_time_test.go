package reflect

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type freeBrain func(context.Context, brain.RunSpec) brain.Result

func (fn freeBrain) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	return fn(ctx, spec)
}

func TestFreeTimeSlotsAndFences(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.Autonomy.Enabled = true
	check(t, s.RecoverFreeTime(ctx))
	check(t, s.FreeTime(ctx, store.Job{}))
	if n, err := store.Count[store.Job](ctx, s.DB, "kind='free_time'"); err != nil || n != 0 || f.open.Att != "" {
		t.Fatal(n, err, f.open)
	}
	s.Config.Autonomy.FreeTimeEnabled = true
	s.Config.Schedule.Enabled = true
	f.now = time.Date(2026, 12, 10, 22, 0, 0, 0, zone)
	check(t, s.RecoverFreeTime(ctx))
	check(t, s.RecoverFreeTime(ctx))
	j := get[store.Job](t, s, "dedupe_key=?", freeKey)
	f.now = f.now.Add(3*time.Hour)
	var deferred *scheduler.DeferError
	if !errors.As(s.FreeTime(ctx, j), &deferred) || deferred.Until.In(zone).Format("15:04") != "07:30" || f.open.Att != "" {
		t.Fatal(deferred)
	}
	f.now = deferred.Until
	calls := 0
	s.Brain = freeBrain(func(c context.Context, spec brain.RunSpec) brain.Result {
		calls++
		if !core.QQForbidden(c) || !spec.NoPersist || !spec.Raw || !slices.Equal(spec.Tools, []string{"memory_search", "note_save", "mind_write"}) {
			t.Fatal(spec)
		}
		call := tool(t, s, f.open)
		for _, pair := range [][2]string{{"self", "append"}, {"overview", "append"}, {"diary", "replace"}} {
			if err := s.WriteMind(c, call, MindWriteArgs{Doc: pair[0], Op: pair[1], Content: "越权"}); !errors.Is(err, memory.ErrWriteFenced) {
				t.Fatal(pair, err)
			}
		}
		check(t, s.WriteMind(c, call, MindWriteArgs{Doc: "diary", Op: "append", Content: "日记"}))
		finish(t, s, call)
		return brain.Result{OK: true, Text: "禁止外发", Runs: []brain.RunRecord{{Delivered: true}}}
	})
	check(t, s.FreeTime(ctx, j))
	d := get[store.Decision](t, s, "reason_code='FREE_TIME_MISSED'")
	next := get[store.Job](t, s, "dedupe_key=?", freeKey)
	if calls != 1 || d.Detail["missed"] != float64(2) || !next.DueAt.Equal(f.now.Add(3*time.Hour)) {
		t.Fatal(calls, d, next)
	}
	get[store.MindDoc](t, s, "doc_id='diary:2026-12-11' AND content='日记'")
	get[store.AttemptExposure](t, s, "att_id=? AND exposure_complete=1", f.open.Att)
	if n, err := store.Count[store.Outbox](ctx, s.DB, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestFreeTimeNotifications(t *testing.T) {
	s, f := setup(t)
	s.Config.Autonomy.Enabled, s.Config.Autonomy.FreeTimeEnabled, s.Config.Autonomy.PlansEnabled = true, true, true
	ctx := t.Context()
	for _, state := range []string{"invalid", "expired"} {
		put(t, s, store.Plan{PlanID: state, VerID: state, State: state, Note: "待通知", FinishedAt: f.now})
		put(t, s, store.PlanVersion{PlanID: state, VerID: state, State: state, ExposureComplete: true})
		put(t, s, store.PlanContactItem{PlanID: state, VerID: state, SourceType: "message", SourceRef: state})
	}
	put(t, s, store.PlanNotification{PlanID: "expired", VerID: "expired", Kind: "expired"})
	for step := range 4 {
		s.Brain = freeBrain(func(c context.Context, spec brain.RunSpec) brain.Result {
			if strings.Count(string(spec.Prompt), "待通知") != 2 {
				t.Fatal(string(spec.Prompt))
			}
			if n, err := store.Count[store.SessionExposure](c, s.DB, "ses_id=? AND source_type='message'", "att:"+spec.Att); err != nil || n != 2 {
				t.Fatal(n, err)
			}
			return brain.Result{OK: step != 0, Runs: []brain.RunRecord{{Delivered: step != 1}}}
		})
		s.Memory.OnPublished = func(context.Context, *store.Tx) error {
			if step == 2 {
				return errors.New("模拟发布失败")
			}
			return nil
		}
		err := s.FreeTime(ctx, store.Job{})
		if (err == nil) != (step == 3) {
			t.Fatal(step, err)
		}
		want := int64(0)
		if step == 3 {
			want = 2
		}
		if n, err := store.Count[store.PlanNotification](ctx, s.DB, "notified_at>0 AND free_time_wak<>''"); err != nil || n != want {
			t.Fatal(step, n, err)
		}
	}
}

func TestFreeTimeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		reason core.ReasonCode
	}{
		{"limit", "BUDGET_DEFERRED"}, {"guard", "BUDGET_PRIORITY_RESERVED"},
		{"pro", "WAKE_PRO_BRAKE"}, {"rejected", "WAKE_PRO_BRAKE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := setup(t)
			s.Config.Autonomy.Enabled, s.Config.Autonomy.FreeTimeEnabled = true, true
			cfg := usage.DefaultConfig()
			cfg.PriorityGuardEnabled = true
			if tc.name == "guard" {
				cfg.Limits[usage.ScopeTotal] = 65000
			}
			if tc.name == "limit" {
				cfg.Limits[usage.ScopeFreeTime] = 1
			}
			s.Ledger = usage.New(s.DB, cfg, f, nil)
			if tc.name == "pro" || tc.name == "rejected" {
				util, status := .60, "allowed"
				if tc.name == "rejected" {
					util, status = .1, "rejected"
				}
				s.Ledger.SaveRateLimitReport(t.Context(), "claude", "limit", brain.RateLimitReport{
					WindowName: "five_hour", Status: status, Utilization: &util, ResetsAt: f.now.Add(time.Hour)})
			}
			check(t, s.FreeTime(t.Context(), store.Job{}))
			get[store.Decision](t, s, "reason_code=?", tc.reason)
			if f.open.Att != "" {
				t.Fatal("模型不应启动")
			}
		})
	}
}

func TestDailyBriefEnqueuedOnlyByDailyPublish(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.Autonomy.Enabled = true
	s.Config.Reflect.DailyBriefToMaintainer = true
	id, err := s.ScheduleNow(ctx)
	check(t, err)
	check(t, s.RunJob(ctx, get[store.Job](t, s, "job_id=?", id)))
	if n, err := store.Count[store.Job](ctx, s.DB, "kind='daily_brief'"); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	check(t, s.Daily(ctx, store.Job{}))
	day := f.now.AddDate(0, 0, -1).Format(time.DateOnly)
	check(t, s.Run(ctx, day))
	get[store.Job](t, s, "kind='daily_brief' AND dedupe_key=?", "daily_brief:"+day)
	if n, err := store.Count[store.Outbox](ctx, s.DB, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestFreeInputExposure(t *testing.T) {
	s, f := setup(t)
	s.Config.Autonomy.Enabled, s.Config.Autonomy.FreeTimeEnabled, s.Config.Autonomy.AttentionEnabled = true, true, true
	chat := core.GroupChat(8)
	put(t, s, store.Episode{EpID: "e", VerID: "ep", Chat: chat, Summary: "近期摘要", Topics: []string{}, Speakers: []string{}})
	put(t, s, store.EpisodeVersion{EpID: "e", VerID: "ep", Chat: chat, Summary: "近期摘要", Topics: []string{}, Speakers: []string{}})
	put(t, s, store.SelfNote{NoteID: "n", VerID: "note", Status: "open", Content: "活跃便签"})
	put(t, s, store.SelfNoteVersion{NoteID: "n", VerID: "note", Status: "open", Content: "活跃便签"})
	s.AttentionList = func(ctx context.Context, q store.Querier, kind string) ([]store.AttentionState, error) {
		return []store.AttentionState{{Chat: chat, VerID: "missing", Note: "注意力备注"}}, nil
	}
	s.Brain = freeBrain(func(c context.Context, spec brain.RunSpec) brain.Result {
		if !strings.Contains(string(spec.SystemPrompt), "attention_set") || !slices.Contains(spec.Tools, "attention_set") {
			t.Fatal("自由时间缺少注意力引导或工具")
		}
		for _, text := range []string{"近期摘要", "活跃便签", "注意力备注"} {
			if !strings.Contains(string(spec.Prompt), text) {
				t.Fatal(text)
			}
		}
		return brain.Result{OK: true, Runs: []brain.RunRecord{{Delivered: true}}}
	})
	check(t, s.FreeTime(t.Context(), store.Job{}))
	get[store.AttemptExposure](t, s, "att_id=? AND exposure_complete=0", f.open.Att)
	for _, kind := range []string{"episode", "note", "attention"} {
		get[store.SessionExposure](t, s, "att_id=? AND ses_id=? AND source_type=?", f.open.Att, "att:"+f.open.Att, kind)
	}
}

func TestSyncFreeTimeUsesFutureSlots(t *testing.T) {
	s, f := setup(t)
	ctx := t.Context()
	s.Config.Autonomy.Enabled, s.Config.Autonomy.FreeTimeEnabled = true, true
	s.Config.Schedule.FreeTimeSlots = []string{"04:00", "08:30", "07:00"}
	checkNext := func(want time.Time) {
		t.Helper()
		check(t, s.SyncFreeTime(ctx))
		jobs, err := store.List[store.Job](ctx, s.DB, "", 0, "dedupe_key=? AND state='pending'", freeKey)
		check(t, err)
		if want.IsZero() {
			if len(jobs) != 0 {
				t.Fatal(jobs)
			}
			return
		}
		if len(jobs) != 1 || !jobs[0].DueAt.Equal(want) || !freeCursor(jobs[0]).Equal(want) {
			t.Fatal(want, jobs)
		}
	}
	checkNext(f.now.Add(2 * time.Hour))
	f.now = f.now.Add(4 * time.Hour)
	s.Config.Schedule.FreeTimeSlots = []string{"08:00"}
	checkNext(f.now.Add(23 * time.Hour))
	s.Config.Autonomy.FreeTimeEnabled = false
	checkNext(time.Time{})
	s.Config.Autonomy.FreeTimeEnabled = true
	checkNext(f.now.Add(23 * time.Hour))
	s.Config.Schedule.FreeTimeSlots = nil
	checkNext(time.Time{})
}
