// Package scheduler 是定时任务（09）：任务表、到期执行、去重、重试、过期、周期任务、重启恢复。
// 它本身不做业务判断，也不运行模型：需要她思考的任务只提交唤醒请求（09 §1）。
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// ExistsPolicy 是同一个 dedupe_key 已有未结束的任务时的处理（09 §3.2）。
type ExistsPolicy string

const (
	Keep    ExistsPolicy = "keep"    // 不改，返回已有的任务（周期任务）
	Replace ExistsPolicy = "replace" // 更新时间和内容
	Earlier ExistsPolicy = "earlier" // 取较早的时间，内容用新的
)

// JobSpec 是创建任务的参数（09 §2）。
type JobSpec struct {
	Kind      string
	DedupeKey string
	OnExists  ExistsPolicy
	Chat      core.ChatKey
	Payload   any
	DueAt     time.Time
	ExpiresAt time.Time
	CreatedBy string
}

// followup 是执行中收到的更新（09 §3.2）。
type followup struct {
	Policy    ExistsPolicy    `json:"policy"`
	DueAt     int64           `json:"due_at"`
	ExpiresAt int64           `json:"expires_at"`
	Payload   json.RawMessage `json:"payload"`
	CreatedBy string          `json:"created_by"`
}

// Handler 是一种任务的处理器（09 §2）。Run 必须幂等。
type Handler struct {
	Kind        string
	Run         func(ctx context.Context, j store.Job) error
	Timeout     time.Duration // 默认 60 秒
	MaxAttempts int           // 默认 3 次
	Every       time.Duration // 周期任务：每隔多久
	DailyAt     string        // 周期任务：每天本地时间几点，例如 "04:30"
	AlertOnFail bool
	// Periodic 在恢复和续排时读取当前周期，返回两个零值表示停排。
	Periodic func() (every time.Duration, dailyAt string)
}

func (h *Handler) periodic() *Handler {
	if h == nil || h.Periodic == nil {
		return h
	}
	current := *h
	current.Every, current.DailyAt = h.Periodic()
	return &current
}

// Scheduler 是调度器。
type Scheduler struct {
	db       *store.DB
	clock    core.Clock
	log      *slog.Logger
	mu       sync.Mutex
	handlers map[string]*Handler
	running  map[string]bool // 每种任务默认同时只运行一个
	kick     chan struct{}
	workers  chan struct{}
	wg       sync.WaitGroup
	backoff  []time.Duration
}

// New 创建调度器。
func New(db *store.DB, clock core.Clock, log *slog.Logger) *Scheduler {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{db: db, clock: clock, log: log.With("module", "09"), handlers: map[string]*Handler{}, running: map[string]bool{},
		kick: make(chan struct{}, 1), workers: make(chan struct{}, 4), backoff: []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}}
}

// Register 注册处理器（00 §12）。必须在 Run 之前调用。
func (s *Scheduler) Register(h Handler) {
	if h.Timeout == 0 {
		h.Timeout = 60 * time.Second
	}
	if h.MaxAttempts == 0 {
		h.MaxAttempts = 3
	}
	s.mu.Lock()
	s.handlers[h.Kind] = &h
	s.mu.Unlock()
}

func (s *Scheduler) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Scheduler) decide(ctx context.Context, tx *store.Tx, j store.Job, outcome string, reason core.ReasonCode, detail map[string]any) error {
	return tx.InsertDecision(ctx, store.Decision{At: s.clock.Now(), Module: "09", SubjectType: "job", SubjectID: j.ID, Outcome: outcome, Reason: reason,
		Detail: map[string]any{"kind": j.Kind, "detail": detail}})
}

// Schedule 在调用方的事务中创建任务（09 §2）：和产生它的业务修改一起提交或回滚。
func (s *Scheduler) Schedule(ctx context.Context, tx *store.Tx, spec JobSpec) (string, error) {
	payload, err := json.Marshal(spec.Payload)
	if err != nil {
		return "", err
	}
	if spec.Payload == nil {
		payload = []byte(`{}`)
	}
	if spec.OnExists == "" {
		spec.OnExists = Keep
	}
	if spec.DedupeKey != "" {
		cur, ok, err := store.Get[store.Job](ctx, tx, "dedupe_key = ? AND state IN ?", spec.DedupeKey, []string{"pending", "running"})
		if err != nil {
			return "", err
		}
		if ok {
			if spec.OnExists == Keep {
				return cur.ID, nil
			}
			if cur.State == "running" { // 不改动执行中的任务：记在 followup_spec，结束时落地
				f := mergeFollowup(cur.FollowupSpec, followup{Policy: spec.OnExists, DueAt: core.Millis(spec.DueAt), ExpiresAt: core.Millis(spec.ExpiresAt), Payload: payload, CreatedBy: spec.CreatedBy})
				_, err := store.Update[store.Job](ctx, tx, map[string]any{"followup_spec": f}, "job_id = ?", cur.ID)
				return cur.ID, err
			}
			due := spec.DueAt
			if spec.OnExists == Earlier && cur.DueAt.Before(due) {
				due = cur.DueAt
			}
			_, err := store.Update[store.Job](ctx, tx, map[string]any{"due_at": store.Ms(due), "payload_json": string(payload), "expires_at": store.Ms(spec.ExpiresAt)},
				"job_id = ? AND state = ?", cur.ID, "pending")
			s.wake()
			return cur.ID, err
		}
	}
	j := store.Job{ID: core.NewID("job"), Kind: spec.Kind, DedupeKey: spec.DedupeKey, Chat: spec.Chat, Payload: payload, State: "pending",
		DueAt: spec.DueAt, ExpiresAt: spec.ExpiresAt, CreatedBy: spec.CreatedBy, CreatedAt: s.clock.Now()}
	if err := store.Insert(ctx, tx, &j); err != nil {
		return "", err
	}
	s.wake()
	return j.ID, nil
}

// ScheduleNow 在单独的事务中创建任务。
func (s *Scheduler) ScheduleNow(ctx context.Context, spec JobSpec) (string, error) {
	var id string
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		id, err = s.Schedule(ctx, tx, spec)
		return err
	})
	return id, err
}

// mergeFollowup：执行中收到多次更新时合并（09 §3.2）。Replace 取最新的一次；Earlier 取最早的时间、最新的内容。
func mergeFollowup(old string, nw followup) string {
	if old != "" {
		var prev followup
		if json.Unmarshal([]byte(old), &prev) == nil && nw.Policy == Earlier && prev.DueAt != 0 && prev.DueAt < nw.DueAt {
			nw.DueAt = prev.DueAt
		}
	}
	b, _ := json.Marshal(nw)
	return string(b)
}

// CancelByKey 取消同一个 dedupe_key 的未结束任务（09 §2）。按键取消表示这件事不再需要，执行中的接续一起取消。
func (s *Scheduler) CancelByKey(ctx context.Context, tx *store.Tx, key string) error {
	_, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "cancelled", "ended_at": store.Ms(s.clock.Now()), "followup_spec": ""},
		"dedupe_key = ? AND state = ?", key, "pending")
	if err != nil {
		return err
	}
	_, err = store.Update[store.Job](ctx, tx, map[string]any{"followup_spec": ""}, "dedupe_key = ? AND state = ?", key, "running")
	return err
}

// CancelPeriodic 停用周期任务。已领取的处理器可收尾，但不能因延期或重试重新入队。
func (s *Scheduler) CancelPeriodic(ctx context.Context, tx *store.Tx, kind string) error {
	_, err := store.Update[store.Job](ctx, tx, map[string]any{
		"state": "cancelled", "ended_at": store.Ms(s.clock.Now()), "followup_spec": "",
	}, "dedupe_key=? AND state IN ('pending','running')", "periodic:"+kind)
	return err
}

// CancelByChat 取消一个会话的某种未结束任务（会话停用时，01 §5.2）。
func (s *Scheduler) CancelByChat(ctx context.Context, tx *store.Tx, kind string, chat core.ChatKey) error {
	_, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "cancelled", "ended_at": store.Ms(s.clock.Now()), "followup_spec": ""},
		"kind = ? AND chat = ? AND state = ?", kind, string(chat), "pending")
	if err != nil {
		return err
	}
	_, err = store.Update[store.Job](ctx, tx, map[string]any{"followup_spec": ""}, "kind = ? AND chat = ? AND state = ?", kind, string(chat), "running")
	return err
}

// nextPeriodic 计算周期任务的下一次时间（09 §3.4）。按 Asia/Shanghai 计算“每天几点”（00 §3.4）。
func (s *Scheduler) nextPeriodic(h *Handler, after time.Time) time.Time {
	if h.Every > 0 {
		return after.Add(h.Every)
	}
	var hh, mm int
	fmt.Sscanf(h.DailyAt, "%d:%d", &hh, &mm)
	t := after.In(time.Local)
	next := time.Date(t.Year(), t.Month(), t.Day(), hh, mm, 0, 0, time.Local)
	if !next.After(after) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// lastDaily 是今天应执行的时间（启动时判断当天是否已经错过，09 §3.4）。
func (s *Scheduler) lastDaily(h *Handler, now time.Time) time.Time {
	n := s.nextPeriodic(h, now)
	return n.AddDate(0, 0, -1)
}

// Recover 是重启恢复（09 §5），在 Run 之前调用：running 改回 pending（处理器幂等），合并执行中收到的更新；
// 过了过期时间的标为 expired；确保每种周期任务有一个未结束的实例。
func (s *Scheduler) Recover(ctx context.Context) error {
	now := s.clock.Now()
	return s.db.Write(ctx, func(tx *store.Tx) error {
		running, err := store.List[store.Job](ctx, tx, "", 0, "state = ?", "running")
		if err != nil {
			return err
		}
		for _, j := range running {
			if err := s.backToPending(ctx, tx, j, now, false); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "expired", "ended_at": store.Ms(now)},
			"state = ? AND expires_at > 0 AND expires_at < ?", "pending", store.Ms(now)); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, registered := range s.handlers {
			h := registered.periodic()
			if h.Every == 0 && h.DailyAt == "" {
				continue
			}
			due := now
			// 停机期间错过的多次合并为一次（09 §3.4、AC-09-05）：已有的实例早于上一个周期，记 JOB_COALESCED，到期后只执行一次
			if cur, ok, err := store.Get[store.Job](ctx, tx, "dedupe_key = ? AND state = ?", "periodic:"+h.Kind, "pending"); err != nil {
				return err
			} else if ok && h.Every > 0 && cur.DueAt.Before(now.Add(-h.Every)) {
				if err := s.decide(ctx, tx, cur, "coalesced", "JOB_COALESCED", map[string]any{"missed": int(now.Sub(cur.DueAt) / h.Every)}); err != nil {
					return err
				}
			}
			if h.DailyAt != "" {
				// 当天的执行时间还没到，或者今天已经执行过：等到下一次
				last := s.lastDaily(h, now)
				done, err := store.Count[store.Job](ctx, tx, "kind = ? AND state = ? AND ended_at >= ?", h.Kind, "done", store.Ms(last))
				if err != nil {
					return err
				}
				if done > 0 {
					due = s.nextPeriodic(h, now)
				}
			}
			if _, err := s.Schedule(ctx, tx, JobSpec{Kind: h.Kind, DedupeKey: "periodic:" + h.Kind, OnExists: Keep, DueAt: due, CreatedBy: "09:periodic"}); err != nil {
				return err
			}
		}
		return nil
	})
}

// backToPending 把执行中的任务改回 pending，并把 followup_spec 合并到它自身（09 §3.2）。retry 时计次。
func (s *Scheduler) backToPending(ctx context.Context, tx *store.Tx, j store.Job, due time.Time, retry bool) error {
	// 执行器读到任务后，热发布可能已经取消它或替换了续排时段。
	current, ok, err := store.Get[store.Job](ctx, tx, "job_id=? AND state='running'", j.ID)
	if err != nil || !ok {
		return err
	}
	j = current
	set := map[string]any{"state": "pending", "due_at": store.Ms(due), "lease_until": int64(0), "followup_spec": ""}
	if retry {
		set["attempts"] = j.Attempts + 1
	}
	if j.FollowupSpec != "" {
		var f followup
		if json.Unmarshal([]byte(j.FollowupSpec), &f) == nil {
			set["payload_json"] = string(f.Payload)
			set["due_at"] = f.DueAt
			set["expires_at"] = f.ExpiresAt
			set["attempts"] = 0
		}
	}
	_, err = store.Update[store.Job](ctx, tx, set, "job_id = ? AND state = ?", j.ID, "running")
	return err
}

// Run 是调度循环，直到 ctx 取消。
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second) // 兜底检查（09 §3.3）
	defer t.Stop()
	for {
		s.tick(ctx)
		next := s.nextDue(ctx)
		var timer <-chan time.Time
		if !next.IsZero() {
			d := next.Sub(s.clock.Now())
			if d < 0 {
				d = 0
			}
			timer = time.After(d)
		}
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-t.C:
		case <-s.kick:
		case <-timer:
		}
	}
}

// nextDue 是下一个未来到期的任务。已经到期、只因同类正在执行或工作者占满而没开始的任务不算：
// 工作者结束时会 wake，另有 5 秒的兜底检查；否则会以 0 间隔反复查库（评审 C-08）。
func (s *Scheduler) nextDue(ctx context.Context) time.Time {
	js, err := store.List[store.Job](ctx, s.db, "due_at", 1, "state = ? AND due_at > ?", "pending", store.Ms(s.clock.Now()))
	if err != nil || len(js) == 0 {
		return time.Time{}
	}
	return js[0].DueAt
}

func (s *Scheduler) tick(ctx context.Context) {
	now := s.clock.Now()
	due, err := store.List[store.Job](ctx, s.db, "due_at", 50, "state = ? AND due_at <= ?", "pending", store.Ms(now))
	if err != nil {
		return
	}
	for _, j := range due {
		s.mu.Lock()
		h := s.handlers[j.Kind]
		busy := s.running[j.Kind]
		s.mu.Unlock()
		if !j.ExpiresAt.IsZero() && now.After(j.ExpiresAt) {
			s.finish(ctx, j, "expired", "JOB_EXPIRED", "")
			continue
		}
		if h == nil {
			s.finish(ctx, j, "failed", "JOB_NO_HANDLER", "没有注册的种类")
			continue
		}
		if busy {
			continue
		}
		select {
		case s.workers <- struct{}{}:
		default:
			return // 全局 4 个工作者都在忙
		}
		if !s.claim(ctx, j, h.Timeout) {
			<-s.workers
			continue
		}
		s.mu.Lock()
		s.running[j.Kind] = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func(j store.Job, h *Handler) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.running, j.Kind)
				s.mu.Unlock()
				<-s.workers
				s.wake()
			}()
			s.execute(ctx, j, h)
		}(j, h)
	}
}

// ErrPending 表示业务前置条件尚未就绪，不消耗失败次数。
var ErrPending = errors.New("job prerequisite pending")

// DeferError 指定下次可运行时间，和 ErrPending 一样不消耗重试次数。
type DeferError struct{ Until time.Time }

func (e *DeferError) Error() string { return "job deferred until " + e.Until.Format(time.RFC3339) }
func (e *DeferError) Unwrap() error { return ErrPending }

func (s *Scheduler) claim(ctx context.Context, j store.Job, timeout time.Duration) bool {
	now := s.clock.Now()
	var started bool
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		n, err := store.Update[store.Job](ctx, tx, map[string]any{
			"state": "running", "started_at": store.Ms(now), "lease_until": store.Ms(now.Add(timeout)),
		}, "job_id=? AND state='pending' AND due_at<=? AND attempts=?", j.ID, store.Ms(now), j.Attempts)
		started = n == 1
		return err
	})
	return err == nil && started
}

// RunInline 与后台工作者竞争同一个到期任务。限时只约束处理器，结束事务仍能落盘。
func (s *Scheduler) RunInline(ctx context.Context, key string, h Handler) error {
	j, ok, err := store.Get[store.Job](ctx, s.db, "kind=? AND dedupe_key=? AND state='pending'", h.Kind, key)
	if err != nil || !ok || !s.claim(ctx, j, h.Timeout) {
		return err
	}
	run := h.Run
	h.Run = func(_ context.Context, job store.Job) error {
		child, cancel := context.WithTimeout(ctx, h.Timeout)
		defer cancel()
		return run(child, job)
	}
	s.execute(context.WithoutCancel(ctx), j, &h)
	return nil
}

func (s *Scheduler) execute(ctx context.Context, j store.Job, h *Handler) {
	rctx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("处理器 panic：%v", r)
			}
		}()
		return h.Run(rctx, j)
	}()
	if ctx.Err() != nil {
		return // 停止中：保持 running，重启时改回 pending（09 §5）
	}
	cur, _, _ := store.Get[store.Job](ctx, s.db, "job_id = ?", j.ID)
	if err == nil || errors.Is(err, ErrSkip) {
		s.finish(ctx, cur, "done", "JOB_DONE", "")
		return
	}
	if errors.Is(err, ErrPending) {
		now := s.clock.Now()
		due := now.Add(10 * time.Second)
		var deferred *DeferError
		if errors.As(err, &deferred) && deferred.Until.After(now) {
			due = deferred.Until
		}
		_ = s.db.Write(ctx, func(tx *store.Tx) error {
			return s.backToPending(ctx, tx, cur, due, false)
		})
		return
	}
	if cur.Attempts+1 < h.MaxAttempts {
		d := s.backoff[min(cur.Attempts, len(s.backoff)-1)]
		_ = s.db.Write(ctx, func(tx *store.Tx) error {
			if err := s.backToPending(ctx, tx, cur, s.clock.Now().Add(d), true); err != nil {
				return err
			}
			return s.decide(ctx, tx, cur, "retry", "JOB_RETRY", map[string]any{"error": err.Error()})
		})
		return
	}
	s.finish(ctx, cur, "failed", "JOB_FAILED", err.Error())
	if h.AlertOnFail {
		s.log.Error("任务失败", "kind", j.Kind, "job", j.ID, "err", err)
	}
}

// finish 把任务改为终态；followup_spec 在同一个事务中建立新的任务（09 §3.2）；周期任务建立下一次。
func (s *Scheduler) finish(ctx context.Context, j store.Job, state string, reason core.ReasonCode, lastErr string) {
	now := s.clock.Now()
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		cur, ok, err := store.Get[store.Job](ctx, tx, "job_id = ?", j.ID)
		if err != nil || !ok {
			return err
		}
		if cur.State != "running" && cur.State != "pending" {
			return nil
		}
		if _, err := store.Update[store.Job](ctx, tx, map[string]any{"state": state, "ended_at": store.Ms(now), "last_error": lastErr, "lease_until": int64(0)},
			"job_id = ?", cur.ID); err != nil {
			return err
		}
		if cur.FollowupSpec != "" && state != "cancelled" {
			var f followup
			if json.Unmarshal([]byte(cur.FollowupSpec), &f) == nil {
				j2 := store.Job{ID: core.NewID("job"), Kind: cur.Kind, DedupeKey: cur.DedupeKey, Chat: cur.Chat, Payload: f.Payload, State: "pending",
					DueAt: core.FromMillis(f.DueAt), ExpiresAt: core.FromMillis(f.ExpiresAt), CreatedBy: f.CreatedBy, CreatedAt: now}
				if err := store.Insert(ctx, tx, &j2); err != nil {
					return err
				}
			}
		}
		s.mu.Lock()
		h := s.handlers[cur.Kind]
		s.mu.Unlock()
		h = h.periodic()
		if h != nil && (h.Every > 0 || h.DailyAt != "") && cur.DedupeKey == "periodic:"+cur.Kind {
			if _, err := s.Schedule(ctx, tx, JobSpec{Kind: cur.Kind, DedupeKey: cur.DedupeKey, OnExists: Keep, DueAt: s.nextPeriodic(h, now), CreatedBy: "09:periodic"}); err != nil {
				return err
			}
		}
		return s.decide(ctx, tx, cur, state, reason, map[string]any{"error": lastErr})
	})
	if err != nil {
		s.log.Error("结束任务失败", "job", j.ID, "err", err)
	}
}

// ErrSkip 让处理器表示“这次不需要做什么”，按成功处理。
var ErrSkip = errors.New("skip")

// FinishRevisionTx 用于按修订号全量重建的非周期任务。调用方已在同一写事务内
// 比较最新水位，消费掉此前的 followup，并在仍有更新时立即 Schedule 下一次。
// execute 的常规 finish 会识别已完成的任务并跳过。
func (s *Scheduler) FinishRevisionTx(ctx context.Context, tx *store.Tx, j store.Job) error {
	n, err := store.Update[store.Job](ctx, tx, map[string]any{
		"state": "done", "ended_at": store.Ms(s.clock.Now()), "lease_until": int64(0),
		"last_error": "", "followup_spec": "",
	}, "job_id=? AND kind=? AND state='running'", j.ID, j.Kind)
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("修订任务已失去执行权")
	}
	return s.decide(ctx, tx, j, "done", "JOB_DONE", nil)
}
