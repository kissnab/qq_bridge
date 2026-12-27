package scheduler

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func setup(t *testing.T) (*Scheduler, *store.DB, *clock, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := &clock{t: time.Date(2026, 11, 8, 6, 0, 0, 0, time.Local)}
	return New(db, c, nil), db, c, ctx
}

func pending(t *testing.T, db *store.DB, key string) []store.Job {
	js, _ := store.List[store.Job](context.Background(), db, "", 0, "dedupe_key = ? AND state IN ?", key, []string{"pending", "running"})
	return js
}

// AC-09-01、AC-09-02
func TestDedupePolicies(t *testing.T) {
	s, db, c, ctx := setup(t)
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", DueAt: c.Now().Add(5 * time.Minute)})
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", DueAt: c.Now().Add(time.Minute)})
	js := pending(t, db, "a")
	if len(js) != 1 || !js[0].DueAt.Equal(c.Now().Add(5*time.Minute)) {
		t.Fatalf("keep: %+v", js)
	}
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", OnExists: Earlier, DueAt: c.Now().Add(2 * time.Minute), Payload: map[string]int{"v": 2}})
	js = pending(t, db, "a")
	if len(js) != 1 || !js[0].DueAt.Equal(c.Now().Add(2*time.Minute)) || string(js[0].Payload) != `{"v":2}` {
		t.Fatalf("earlier: %+v %s", js, js[0].Payload)
	}
}

// AC-09-04：创建任务的事务回滚，任务不存在
func TestRollback(t *testing.T) {
	s, db, c, ctx := setup(t)
	_ = db.Write(ctx, func(tx *store.Tx) error {
		s.Schedule(ctx, tx, JobSpec{Kind: "k", DedupeKey: "a", DueAt: c.Now()})
		return errors.New("rollback")
	})
	if len(pending(t, db, "a")) != 0 {
		t.Fatal("job exists after rollback")
	}
}

// AC-09-03、AC-09-13：执行中被更新，结束时在同一个事务中建立接续任务，恰好一份
func TestFollowupWhileRunning(t *testing.T) {
	s, db, c, ctx := setup(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	s.Register(Handler{Kind: "k", Run: func(context.Context, store.Job) error {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}})
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", DueAt: c.Now()})
	go s.Run(ctx)
	<-started
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", OnExists: Replace, DueAt: c.Now().Add(time.Hour), Payload: map[string]int{"v": 1}})
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", OnExists: Replace, DueAt: c.Now().Add(2 * time.Hour), Payload: map[string]int{"v": 2}})
	close(release)
	time.Sleep(300 * time.Millisecond)
	js := pending(t, db, "a")
	if len(js) != 1 || js[0].State != "pending" || string(js[0].Payload) != `{"v":2}` {
		t.Fatalf("%+v", js)
	}
}

// AC-09-14：执行中连续两次 Earlier 更新，随后重启：合并到任务自身，最早的时间、最新的内容
func TestRestartMergesFollowup(t *testing.T) {
	s, db, c, ctx := setup(t)
	id, _ := s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", DueAt: c.Now()})
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "running"}, "job_id = ?", id)
		return err
	})
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", OnExists: Earlier, DueAt: c.Now().Add(10 * time.Minute), Payload: map[string]int{"v": 1}})
	s.ScheduleNow(ctx, JobSpec{Kind: "k", DedupeKey: "a", OnExists: Earlier, DueAt: c.Now().Add(20 * time.Minute), Payload: map[string]int{"v": 2}})
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	js := pending(t, db, "a")
	if len(js) != 1 || js[0].ID != id || !js[0].DueAt.Equal(c.Now().Add(10*time.Minute)) || string(js[0].Payload) != `{"v":2}` {
		t.Fatalf("%+v", js)
	}
}

// AC-09-05、AC-09-06：周期任务错过的执行合并为一次；每天的任务当天已执行过就等第二天
func TestPeriodic(t *testing.T) {
	s, db, c, ctx := setup(t)
	var n atomic.Int32
	s.Register(Handler{Kind: "sweep", Every: 5 * time.Minute, Run: func(context.Context, store.Job) error { n.Add(1); return nil }})
	s.Register(Handler{Kind: "retention", DailyAt: "04:30", Run: func(context.Context, store.Job) error { return nil }})
	// 今天 04:30 已执行过
	_ = db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Job{ID: "job_old", Kind: "retention", State: "done", DueAt: c.Now(), CreatedAt: c.Now(),
			EndedAt: time.Date(2026, 11, 8, 4, 31, 0, 0, time.Local), Payload: []byte(`{}`)})
	})
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	r := pending(t, db, "periodic:retention")
	if len(r) != 1 || !r[0].DueAt.Equal(time.Date(2026, 11, 9, 4, 30, 0, 0, time.Local)) {
		t.Fatalf("retention %+v", r)
	}
	go s.Run(ctx)
	time.Sleep(300 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatalf("sweep ran %d", n.Load())
	}
	sw := pending(t, db, "periodic:sweep")
	if len(sw) != 1 || !sw[0].DueAt.Equal(c.Now().Add(5*time.Minute)) {
		t.Fatalf("next sweep %+v", sw)
	}
}

// AC-09-08、AC-09-09、AC-09-10
func TestFailExpireNoHandler(t *testing.T) {
	s, db, c, ctx := setup(t)
	s.backoff = []time.Duration{0}
	s.Register(Handler{Kind: "bad", MaxAttempts: 2, Run: func(context.Context, store.Job) error { return errors.New("boom") }})
	s.Register(Handler{Kind: "ok", Run: func(context.Context, store.Job) error { return nil }})
	b, _ := s.ScheduleNow(ctx, JobSpec{Kind: "bad", DueAt: c.Now()})
	e, _ := s.ScheduleNow(ctx, JobSpec{Kind: "ok", DueAt: c.Now(), ExpiresAt: c.Now().Add(-time.Minute)})
	u, _ := s.ScheduleNow(ctx, JobSpec{Kind: "unknown", DueAt: c.Now()})
	go s.Run(ctx)
	time.Sleep(500 * time.Millisecond)
	get := func(id string) string { j, _, _ := store.Get[store.Job](ctx, db, "job_id = ?", id); return j.State }
	if get(b) != "failed" || get(e) != "expired" || get(u) != "failed" {
		t.Fatalf("%s %s %s", get(b), get(e), get(u))
	}
}

func TestPeriodicReadsCurrentConfigAtFinish(t *testing.T) {
	s, db, c, ctx := setup(t)
	every := time.Duration(0)
	const key = "periodic:dynamic"
	h := Handler{Kind: "dynamic", Timeout: time.Minute, Periodic: func() (time.Duration, string) {
		return every, ""
	}, Run: func(context.Context, store.Job) error {
		every /= 2
		return nil
	}}
	s.Register(h)
	if err := s.Recover(ctx); err != nil || len(pending(t, db, key)) != 0 {
		t.Fatal("disabled on recovery", err)
	}
	every = 10 * time.Minute
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.RunInline(ctx, key, h); err != nil {
		t.Fatal(err)
	}
	if jobs := pending(t, db, key); len(jobs) != 1 || !jobs[0].DueAt.Equal(c.Now().Add(5*time.Minute)) {
		t.Fatal(jobs)
	}
	c.add(5 * time.Minute)
	h.Run = func(context.Context, store.Job) error {
		every = 0
		return nil
	}
	if err := s.RunInline(ctx, key, h); err != nil || len(pending(t, db, key)) != 0 {
		t.Fatal("disabled during execution", err)
	}
}

func TestHotChangeWhileDeferring(t *testing.T) {
	s, db, c, ctx := setup(t)
	const key = "periodic:free_time"
	spec := JobSpec{Kind: "free_time", DedupeKey: key, OnExists: Replace, DueAt: c.Now()}
	if _, err := s.ScheduleNow(ctx, spec); err != nil {
		t.Fatal(err)
	}
	j := pending(t, db, key)[0]
	if !s.claim(ctx, j, time.Minute) {
		t.Fatal("claim")
	}
	spec.DueAt = c.Now().Add(2 * time.Hour)
	if _, err := s.ScheduleNow(ctx, spec); err != nil {
		t.Fatal(err)
	}
	deferOld := func() {
		t.Helper()
		if err := db.Write(ctx, func(tx *store.Tx) error {
			return s.backToPending(ctx, tx, j, c.Now().Add(time.Minute), false)
		}); err != nil {
			t.Fatal(err)
		}
	}
	deferOld()
	if got := pending(t, db, key); len(got) != 1 || !got[0].DueAt.Equal(spec.DueAt) {
		t.Fatal(got)
	}
	c.add(2 * time.Hour)
	j = pending(t, db, key)[0]
	if !s.claim(ctx, j, time.Minute) {
		t.Fatal("claim again")
	}
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return s.CancelPeriodic(ctx, tx, spec.Kind)
	}); err != nil {
		t.Fatal(err)
	}
	deferOld()
	if got := pending(t, db, key); len(got) != 0 {
		t.Fatal(got)
	}
}
