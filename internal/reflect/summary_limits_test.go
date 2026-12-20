package reflect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type summaryRunner struct {
	class brain.ErrorClass
	calls int
	text  string
	reg   *brain.Registry
}

func (r *summaryRunner) Registry() *brain.Registry { return r.reg }

func (r *summaryRunner) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	r.calls++
	txt := r.text
	if txt == "" {
		txt = `{"summary":"摘要"}`
	}
	return brain.Result{OK: r.class == brain.ErrNone, ErrorClass: r.class, Text: txt}
}

func summaryFixture(t *testing.T, limit int64) (*Service, *fake, *summaryRunner) {
	t.Helper()
	s, f := setup(t)
	s.Config.Reflect.MinEpisodeMsgs = 1
	cfg := usage.DefaultConfig()
	cfg.Limits[usage.ScopeDigest] = limit
	r := &summaryRunner{reg: brain.NewRegistry(fakeSoftDriver{name: "claude", hardCap: true}, fakeSoftDriver{name: "antigravity", hardCap: false})}
	s.Digest = digest.New(s.DB, r, usage.New(s.DB, cfg, f, nil), digest.DefaultConfig(), f, nil)
	return s, f, r
}

func addSummarySession(t *testing.T, s *Service, id string) {
	t.Helper()
	g := core.GroupChat(1)
	at := s.Clock.Now().Add(-time.Hour)
	put(t, s, store.Session{ID: id, Chat: g, State: "closed", LastUsedAt: at,
		SystemParts: json.RawMessage(`{}`), ModelUsage: json.RawMessage(`{}`)})
	put(t, s, store.Manifest{ID: id, SesID: id, Chat: g, Delivery: "succeeded"})
	seq := message(t, s, g, "一条消息", at)
	put(t, s, store.ManifestItem{ManifestID: id, Kind: "msg", Key: fmt.Sprint(seq), Outcome: "included", DeliveryVerified: true})
}

func runSummary(t *testing.T, s *Service, id string) store.Job {
	t.Helper()
	ctx := t.Context()
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error { return s.ScheduleSummary(ctx, tx, id) }))
	check(t, s.Scheduler.RunInline(ctx, "summarize:"+id, s.SummaryHandler()))
	return get[store.Job](t, s, "dedupe_key=?", "summarize:"+id)
}

func TestSummaryBudgetDefersLastAttempt(t *testing.T) {
	s, f, r := summaryFixture(t, 1)
	ctx := t.Context()
	f.now = time.Date(2026, 12, 31, 17, 30, 0, 0, time.UTC)
	addSummarySession(t, s, "a")
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		if err := s.ScheduleSummary(ctx, tx, "a"); err != nil {
			return err
		}
		if _, err := store.Update[store.Session](ctx, tx, map[string]any{"summary_attempts": 3}, "ses_id=?", "a"); err != nil {
			return err
		}
		_, err := store.Update[store.Job](ctx, tx, map[string]any{"attempts": 3}, "dedupe_key=?", "summarize:a")
		return err
	}))
	j := runSummary(t, s, "a")
	midnight := time.Date(2027, 1, 2, 0, 0, 0, 0, zone)
	if j.State != "pending" || j.Attempts != 3 || j.DueAt.Before(midnight.Add(time.Minute)) || j.DueAt.After(midnight.Add(5*time.Minute)) {
		t.Fatal(j)
	}
	n, err := store.Count[store.Decision](ctx, s.DB, "reason_code='EPISODE_FAILED'")
	check(t, err)
	if n != 0 || r.calls != 0 || get[store.Session](t, s, "ses_id=?", "a").SummaryAttempts != 3 {
		t.Fatal("预算拒绝消耗了尝试或永久标记失败")
	}
}

func TestSummaryServerCooldown(t *testing.T) {
	s, f, r := summaryFixture(t, 300_000)
	r.class = brain.ErrServer
	for _, id := range []string{"a", "b", "c", "d"} {
		addSummarySession(t, s, id)
	}
	for _, id := range []string{"a", "b"} {
		if j := runSummary(t, s, id); j.Attempts != 1 {
			t.Fatal(j)
		}
	}
	assertDeferred := func(id string, calls int) {
		t.Helper()
		j := runSummary(t, s, id)
		if j.State != "pending" || !j.DueAt.Equal(f.now.Add(5*time.Minute)) || j.Attempts != 0 {
			t.Fatal(j)
		}
		n, err := store.Count[store.Reservation](t.Context(), s.DB, "scope='digest'")
		check(t, err)
		if n != int64(calls) || r.calls != calls || get[store.Session](t, s, "ses_id=?", id).SummaryAttempts != 0 {
			t.Fatalf("冷却中预留 %d，调用 %d", n, r.calls)
		}
	}
	assertDeferred("c", 2)
	f.now = f.now.Add(5 * time.Minute)
	runSummary(t, s, "c")
	assertDeferred("d", 3)
	f.now = f.now.Add(5 * time.Minute)
	r.class = brain.ErrNone
	if j := runSummary(t, s, "d"); j.State != "done" || r.calls != 4 {
		t.Fatal(j)
	}
	r.class = brain.ErrServer
	runSummary(t, s, "a")
	runSummary(t, s, "b")
	if r.calls != 6 || get[store.Session](t, s, "ses_id=?", "a").SummaryAttempts != 2 {
		t.Fatal("探测成功后未清零")
	}
}

func TestCatchUpBatchLimit(t *testing.T) {
	s, f, r := summaryFixture(t, 1)
	for i := range 12 {
		addSummarySession(t, s, fmt.Sprint(i))
	}
	check(t, s.catchUp(t.Context(), &store.ReflectionRun{CutoffAt: f.now}))
	n, err := store.Count[store.Job](t.Context(), s.DB, "kind=? AND state='pending'", core.JobSummarize)
	check(t, err)
	if n != 8 || r.calls != 0 {
		t.Fatalf("jobs=%d calls=%d", n, r.calls)
	}
}

func TestSummaryBlockedStopsRetries(t *testing.T) {
	s, f, r := summaryFixture(t, 300_000)
	addSummarySession(t, s, "blocked")
	r.class = brain.ErrContentBlocked
	if j := runSummary(t, s, "blocked"); j.State != "done" {
		t.Fatal(j)
	}
	check(t, s.catchUp(t.Context(), &store.ReflectionRun{CutoffAt: f.now}))
	if r.calls != 1 {
		t.Fatalf("blocked requests=%d", r.calls)
	}
}

func TestConcurrentSummaryProbeIsSingleAndModelScoped(t *testing.T) {
	s, f, r := summaryFixture(t, 300_000)
	r.class = brain.ErrServer
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		addSummarySession(t, s, id)
	}
	runSummary(t, s, "a")
	runSummary(t, s, "b")
	original := s.Config.Brain.DigestModel
	s.Config.Brain.DigestModel = "another-model"
	runSummary(t, s, "e")
	s.Config.Brain.DigestModel = original
	if r.calls != 3 {
		t.Fatal("冷却影响了其他模型")
	}
	f.now = f.now.Add(5 * time.Minute)
	ctx := t.Context()
	results := make(chan error, 2)
	for _, id := range []string{"c", "d"} {
		go func() { results <- s.Summarize(ctx, id) }()
	}
	first, second := <-results, <-results
	var deferred *scheduler.DeferError
	if r.calls != 4 || errors.As(first, &deferred) == errors.As(second, &deferred) || !deferred.Until.Equal(f.now.Add(5*time.Minute)) {
		t.Fatalf("calls=%d errors=(%v, %v)", r.calls, first, second)
	}
}

type fakeSoftDriver struct {
	name    string
	hardCap bool
}

func (d fakeSoftDriver) Name() string { return d.name }
func (d fakeSoftDriver) Capabilities() brain.Capabilities {
	return brain.Capabilities{SupportsHardOutCap: d.hardCap}
}
func (d fakeSoftDriver) ReadyCheck() error                { return nil }
func (d fakeSoftDriver) CheckHealth(context.Context) error { return nil }
func (d fakeSoftDriver) Invoke(context.Context, brain.InvokeRequest, brain.InvokeSink) brain.InvokeResult {
	return brain.InvokeResult{}
}

func TestSummaryCompatibleWithAntigravityAndFencedJSON(t *testing.T) {
	s, _, r := summaryFixture(t, 300_000)
	s.Config.Brain.Provider = "antigravity"
	s.Config.Brain.DigestProvider = ""
	s.Config.Brain.Antigravity.ModelDigest = "gemini-4-hydrogen-low"
	r.text = "```json\n{\"summary\":\"聊了周末安排\",\"topics\":[\"周末\"]}\n```"
	addSummarySession(t, s, "agy_ses")
	if j := runSummary(t, s, "agy_ses"); j.State != "done" || r.calls != 1 {
		t.Fatalf("job=%+v calls=%d", j, r.calls)
	}
	ep := get[store.Episode](t, s, "ses_id=?", "agy_ses")
	if ep.Summary != "聊了周末安排" || len(ep.Topics) != 1 || ep.Topics[0] != "周末" {
		t.Fatalf("unexpected episode: %+v", ep)
	}
}
