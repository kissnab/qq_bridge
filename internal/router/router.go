// Package router 是唤醒判断（02）。P1：明确信号、接话跟进、按人限制；注意力（P3）不在这里。
package router

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// Jobs 是 09 的任务接口：推迟的提交写成 route_delayed 任务，重启后不会丢（02 §5.2）。
type Jobs interface {
	Schedule(ctx context.Context, tx *store.Tx, spec scheduler.JobSpec) (string, error)
	CancelByChat(ctx context.Context, tx *store.Tx, kind string, chat core.ChatKey) error
}

// JobDelayed 是推迟提交的任务种类（09 §4.1）。
const JobDelayed = "route_delayed"

// Enqueuer 是 03 的 Enqueue。
type Enqueuer interface {
	Enqueue(ctx context.Context, req wake.Request) (wake.EnqueueResult, error)
}

// Config 是唤醒判断的参数 [初始值，02 §10]。
type Config struct {
	QuietUntil func(time.Time) time.Time
	FollowWindow    time.Duration
	FollowInterval  time.Duration
	ChainMax        int
	DailyPerGroup   int
	DailyTotal      int
	MentionDeadline time.Duration
	StaleBackfill   time.Duration
	IgnoredSenders  []int64
	// 按人限制（02 §5.1）：10 分钟、1 小时内新建的唤醒
	GroupLimit10m, GroupLimit1h     int
	PrivateLimit10m, PrivateLimit1h int
	// 输入短防抖：收到私聊或明确 @/点名/引用后短等连发消息聚合，0 表示关闭（默认关闭以兼容同步单测）。
	InputDebounce    time.Duration
	InputDebounceMax time.Duration
	// 群聊明确触发后若模型输出 [沉默]，短暂打开的等待下文窗口（0 表示关闭）。
	SilentFollowWindow time.Duration
	// 跟进窗口内连续多少次跟进唤醒都输出 [沉默] 后提前关窗（0 表示关闭）。
	SilentCloseCount int
}

// DefaultConfig 是初始值。
func DefaultConfig() Config {
	return Config{FollowWindow: 3 * time.Minute, FollowInterval: 30 * time.Second, ChainMax: 6, DailyPerGroup: 30, DailyTotal: 100,
		MentionDeadline: 2 * time.Hour, StaleBackfill: 2 * time.Hour, GroupLimit10m: 5, GroupLimit1h: 15, PrivateLimit10m: 10, PrivateLimit1h: 30}
}

type debounceEntry struct {
	gen      uint64
	firstAt  time.Time
	msg      store.Message
	kind     string
	reason   core.ReasonCode
	deadline time.Time
	timer    *time.Timer
}

// Router 实现 ingest.Router、output.SentNotifier、wake.Notifier。
type Router struct {
	db    *store.DB
	enq   Enqueuer
	id    core.Identity
	cfg   Config
	clock core.Clock
	log   *slog.Logger

	mu        sync.Mutex
	chatLock  map[core.ChatKey]*sync.Mutex
	debounced map[core.ChatKey]*debounceEntry
	debGen    uint64
	closed       bool
	follow       sync.Mutex // 全群共用的跟进合计（02 §3.5 第 4 步）
	silentStreak map[core.ChatKey]int
	silentWakes  map[string]struct{}
	ignored      map[core.PersonKey]bool
	jobs         Jobs
}

// SetJobs 接上 09。必须在开始处理消息之前调用。
func (r *Router) SetJobs(j Jobs) { r.jobs = j }

// New 创建 Router。
func New(db *store.DB, enq Enqueuer, id core.Identity, cfg Config, clock core.Clock, log *slog.Logger) *Router {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	r := &Router{db: db, enq: enq, id: id, cfg: cfg, clock: clock, log: log.With("module", "02"),
		chatLock: map[core.ChatKey]*sync.Mutex{}, debounced: map[core.ChatKey]*debounceEntry{},
		silentStreak: map[core.ChatKey]int{}, silentWakes: map[string]struct{}{},
		ignored: map[core.PersonKey]bool{}}
	for _, q := range cfg.IgnoredSenders {
		r.ignored[core.QQPerson(q)] = true
	}
	return r
}

func (r *Router) lock(chat core.ChatKey) func() {
	r.mu.Lock()
	l, ok := r.chatLock[chat]
	if !ok {
		l = &sync.Mutex{}
		r.chatLock[chat] = l
	}
	r.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (r *Router) decide(ctx context.Context, seq int64, outcome string, reason core.ReasonCode, detail map[string]any) {
	_ = r.db.Write(ctx, func(tx *store.Tx) error {
		return tx.InsertDecision(ctx, store.Decision{At: r.clock.Now(), Module: "02", SubjectType: "message", SubjectID: "m" + itoa(seq), Outcome: outcome, Reason: reason, Detail: detail})
	})
}

// OnMessage 实现 ingest.Router（02 §2）。
func (r *Router) OnMessage(ctx context.Context, seq int64) { r.submit(ctx, seq, "") }

// OnEnriched：补全后变成明确信号时重新判断；明确信号只给一次（02 §3.5）。
func (r *Router) OnEnriched(ctx context.Context, seq int64) { r.submit(ctx, seq, "ROUTE_ENRICHED") }

// Resubmit：推迟到期时重新检查全部限制（02 §5.2）。
func (r *Router) Resubmit(ctx context.Context, seq int64) { r.submit(ctx, seq, "ROUTE_RESUBMIT") }

var explicit = map[core.ReasonCode]bool{"ROUTE_PRIVATE": true, "ROUTE_AT_ME": true, "ROUTE_REPLY_TO_ME": true, "ROUTE_NAME_MENTION": true}

// submit 是统一的提交入口（02 §3.5）：同一会话串行，每次都重新读取当前的状态，按规则和全部限制判断。
func (r *Router) submit(ctx context.Context, seq int64, via core.ReasonCode) {
	m, err := r.db.GetMessage(ctx, seq)
	if err != nil || m.Kind != core.KindChat || m.FromSelf {
		return
	}
	defer r.lock(m.Chat)()
	now := r.clock.Now()
	if !r.id.IsMaintainerChat(m.Chat) {
		if c, ok, _ := r.db.GetChat(ctx, m.Chat); !ok || c.Status != store.ChatActive {
			r.decide(ctx, seq, "hold", "ROUTE_CHAT_INACTIVE", nil)
			return
		}
	}
	typ, _, _ := core.ParseChat(m.Chat)
	if via == "ROUTE_ENRICHED" && r.hadExplicit(ctx, seq) {
		return
	}
	// 第 1 条：不触发唤醒的发送者（02 §3.3）
	if r.ignored[m.Sender] {
		r.decide(ctx, seq, "hold", "ROUTE_IGNORED_SENDER", nil)
		return
	}
	// 第 2 条：补齐到的旧消息（02 §3.4）
	if m.Origin == "backfill" && typ == core.ChatGroup && now.Sub(m.PlatformTime) > r.cfg.StaleBackfill {
		r.decide(ctx, seq, "hold", "ROUTE_STALE_BACKFILL", nil)
		return
	}
	var reason core.ReasonCode
	kind := ""
	var deadline time.Time
	switch {
	case typ == core.ChatPrivate:
		reason, kind = "ROUTE_PRIVATE", wake.KindPrivate.Name
	case m.AtMe:
		reason, kind, deadline = "ROUTE_AT_ME", wake.KindMention.Name, m.PlatformTime.Add(r.cfg.MentionDeadline)
	case m.ReplyToMe:
		reason, kind, deadline = "ROUTE_REPLY_TO_ME", wake.KindMention.Name, m.PlatformTime.Add(r.cfg.MentionDeadline)
	case m.NameMention:
		reason, kind, deadline = "ROUTE_NAME_MENTION", wake.KindMention.Name, m.PlatformTime.Add(r.cfg.MentionDeadline)
	}
	if kind != "" {
		if via == "ROUTE_RESUBMIT" && r.hadExplicit(ctx, seq) {
			return
		}
		if !r.id.IsMaintainerChat(m.Chat) && m.Sender != core.QQPerson(r.id.MaintainerQQ) {
			if wait := r.personLimited(ctx, m, typ); wait > 0 {
				r.delay(ctx, m, wait, scheduler.Replace, "ROUTE_PERSON_LIMIT")
				return
			}
		}
		if r.cfg.InputDebounce > 0 && via != "ROUTE_RESUBMIT" && m.Origin != "backfill" {
			if r.scheduleDebounce(m, kind, reason, deadline, now) {
				return
			}
		}
		r.enqueue(ctx, m, kind, reason, deadline)
		return
	}
	if r.cfg.InputDebounce > 0 && via != "ROUTE_RESUBMIT" && m.Origin != "backfill" {
		r.extendDebounceForSender(m, now)
	}
	// 第 7 条：接话跟进（02 §4）
	if typ == core.ChatGroup {
		if r.followUp(ctx, m, now) {
			return
		}
	}
	r.decide(ctx, seq, "hold", "ROUTE_HOLD", nil)
}

func (r *Router) hadExplicit(ctx context.Context, seq int64) bool {
	ds, _ := r.db.Decisions(ctx, "message", "m"+itoa(seq))
	for _, d := range ds {
		if explicit[d.Reason] && d.Outcome == "wake" {
			return true
		}
	}
	return false
}

func (r *Router) enqueue(ctx context.Context, m store.Message, kind string, reason core.ReasonCode, deadline time.Time) {
	if kind == wake.KindMention.Name {
		r.resetFollowupChain(ctx, m.Chat, r.clock.Now())
	}
	res, err := r.enq.Enqueue(ctx, wake.Request{Kind: kind, Chat: m.Chat, Trigger: store.Trigger{Reason: reason, MsgSeq: m.Seq, Sender: m.Sender, Deadline: core.Millis(deadline)}})
	if err != nil {
		r.log.Error("提交唤醒失败", "msg", m.Seq, "err", err)
		r.decide(ctx, m.Seq, "failed", "ROUTE_ENQUEUE_FAILED", nil)
		return
	}
	if res.Outcome == wake.Covered {
		r.decide(ctx, m.Seq, "covered", "ROUTE_COVERED", nil)
		return
	}
	r.decide(ctx, m.Seq, "wake", reason, map[string]any{"wake": res.Wake, "outcome": string(res.Outcome)})
}

// resetFollowupChain 在群聊收到明确触发（@她/点名/引用）时重置当前跟进链起点与连续沉默计数，
// 避免明确触发被正在运行的 follow_up 合并（WAKE_COVERED）时漏掉清零。
func (r *Router) resetFollowupChain(ctx context.Context, chat core.ChatKey, at time.Time) {
	typ, _, _ := core.ParseChat(chat)
	if typ != core.ChatGroup {
		return
	}
	r.follow.Lock()
	r.silentStreak[chat] = 0
	r.follow.Unlock()
	_ = r.db.Write(ctx, func(tx *store.Tx) error {
		fs, ok, err := store.Get[store.FollowupState](ctx, tx, "chat = ?", string(chat))
		if err != nil || !ok || !at.After(fs.ChainStartedAt) {
			return err
		}
		_, err = store.Update[store.FollowupState](ctx, tx, map[string]any{"chain_started_at": store.Ms(at)}, "chat = ?", string(chat))
		return err
	})
}

func (r *Router) isWakeSilent(ctx context.Context, wakID string) bool {
	if _, ok := r.silentWakes[wakID]; ok {
		return true
	}
	ds, err := store.List[store.Decision](ctx, r.db, "dec_id DESC", 4, "subject_type = ? AND subject_id = ? AND reason_code = ?", "wake", wakID, "WAKE_SUCCEEDED")
	if err != nil {
		return false
	}
	for _, d := range ds {
		if d.Detail != nil {
			if silent, ok := d.Detail["silent"].(bool); ok && silent {
				return true
			}
		}
	}
	return false
}

// personLimited 按人计数新建的唤醒（02 §5.1，来源是 03 的 wakes）。超过时返回需要等待的时长。
func (r *Router) personLimited(ctx context.Context, m store.Message, typ core.ChatType) time.Duration {
	now := r.clock.Now()
	l10, l1h := r.cfg.GroupLimit10m, r.cfg.GroupLimit1h
	if typ == core.ChatPrivate {
		l10, l1h = r.cfg.PrivateLimit10m, r.cfg.PrivateLimit1h
	}
	ws, err := store.List[store.Wake](ctx, r.db, "created_at", 0, "chat = ? AND origin_person = ? AND created_at >= ? AND origin_reason IN ?",
		string(m.Chat), string(m.Sender), store.Ms(now.Add(-time.Hour)), []string{"ROUTE_PRIVATE", "ROUTE_AT_ME", "ROUTE_REPLY_TO_ME", "ROUTE_NAME_MENTION"})
	if err != nil {
		return 0
	}
	var wait time.Duration
	if len(ws) >= l1h {
		wait = ws[len(ws)-l1h].CreatedAt.Add(time.Hour).Sub(now)
	}
	n10 := 0
	for _, w := range ws {
		if now.Sub(w.CreatedAt) < 10*time.Minute {
			n10++
		}
	}
	if n10 >= l10 {
		var in10 []store.Wake
		for _, w := range ws {
			if now.Sub(w.CreatedAt) < 10*time.Minute {
				in10 = append(in10, w)
			}
		}
		if d := in10[len(in10)-l10].CreatedAt.Add(10 * time.Minute).Sub(now); d > wait {
			wait = d
		}
	}
	return wait
}

// delay 推迟提交（02 §5.2）：写一个 route_delayed 任务，和推迟的决定在同一个事务中。
// 同一个人、同一个会话最多一个推迟中的触发（dedupe_key 为人员和会话，09 §4.1）：按人限制时替换为最新的那条；
// 跟进的间隔取较早的到期时间、最新的那条。
func (r *Router) delay(ctx context.Context, m store.Message, wait time.Duration, policy scheduler.ExistsPolicy, reason core.ReasonCode) {
	due := r.clock.Now().Add(wait + time.Second)
	err := r.db.Write(ctx, func(tx *store.Tx) error {
		if r.jobs == nil {
			return errNoJobs
		}
		job, err := r.jobs.Schedule(ctx, tx, scheduler.JobSpec{Kind: JobDelayed, DedupeKey: JobDelayed + ":" + string(m.Chat) + "|" + string(m.Sender), OnExists: policy,
			Chat: m.Chat, Payload: delayedPayload{MsgSeq: m.Seq}, DueAt: due, CreatedBy: "02"})
		if err != nil {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{At: r.clock.Now(), Module: "02", SubjectType: "message", SubjectID: "m" + itoa(m.Seq), Outcome: "delayed",
			Reason: reason, Detail: map[string]any{"wait_s": int(wait.Seconds()), "job": job}})
	})
	if err != nil {
		r.log.Error("推迟提交失败", "msg", m.Seq, "err", err)
		r.decide(ctx, m.Seq, "failed", "ROUTE_ENQUEUE_FAILED", nil) // 启动时的重新判断会再处理它（02 §7）
	}
}

type delayedPayload struct {
	MsgSeq int64 `json:"msg_seq"`
}

type routerErr string

func (e routerErr) Error() string { return string(e) }

const errNoJobs = routerErr("没有接上 09")

// DelayedHandler 是 route_delayed 的处理器（09 §4.1）：交给统一入口重新检查全部限制，不直接调用 03。
func (r *Router) DelayedHandler() scheduler.Handler {
	return scheduler.Handler{Kind: JobDelayed, Run: func(ctx context.Context, j store.Job) error {
		var p delayedPayload
		if err := json.Unmarshal(j.Payload, &p); err != nil || p.MsgSeq == 0 {
			return scheduler.ErrSkip
		}
		r.Resubmit(ctx, p.MsgSeq)
		return nil
	}}
}

// OnDeactivated 实现 ingest.ChatHooks：会话停用时取消推迟中的触发（01 §5.2）。
func (r *Router) OnDeactivated(ctx context.Context, tx *store.Tx, chat core.ChatKey) error {
	if r.jobs == nil {
		return nil
	}
	return r.jobs.CancelByChat(ctx, tx, JobDelayed, chat)
}

// followUp：窗口开着、间隔、链长和每日次数都允许时提交跟进触发（02 §4）。跟进类在全局锁内提交（02 §3.5 第 4 步）。
func (r *Router) followUp(ctx context.Context, m store.Message, now time.Time) bool {
	fs, ok, _ := store.Get[store.FollowupState](ctx, r.db, "chat = ?", string(m.Chat))
	if !ok || !now.Before(fs.WindowUntil) {
		return false
	}
	r.follow.Lock()
	defer r.follow.Unlock()
	ws, _ := store.List[store.Wake](ctx, r.db, "created_at", 0, "chat = ? AND origin_reason = ? AND created_at >= ?", string(m.Chat), "ROUTE_FOLLOW_UP", store.Ms(fs.ChainStartedAt))
	if r.cfg.ChainMax > 0 {
		spoken := 0
		for _, w := range ws {
			if !r.isWakeSilent(ctx, w.ID) {
				spoken++
			}
		}
		if spoken >= r.cfg.ChainMax {
			r.silentStreak[m.Chat] = 0
			_ = r.db.Write(ctx, func(tx *store.Tx) error {
				_, err := store.Update[store.FollowupState](ctx, tx, map[string]any{"window_until": int64(0), "closed_reason": "FOLLOWUP_CHAIN_LIMIT"}, "chat = ?", string(m.Chat))
				return err
			})
			r.decide(ctx, m.Seq, "hold", "FOLLOWUP_CHAIN_LIMIT", nil)
			return true
		}
	}
	y, mo, d := now.In(time.Local).Date()
	midnight := time.Date(y, mo, d, 0, 0, 0, 0, time.Local)
	perGroup, _ := store.Count[store.Wake](ctx, r.db, "chat = ? AND origin_reason = ? AND created_at >= ?", string(m.Chat), "ROUTE_FOLLOW_UP", store.Ms(midnight))
	total, _ := store.Count[store.Wake](ctx, r.db, "origin_reason = ? AND created_at >= ?", "ROUTE_FOLLOW_UP", store.Ms(midnight))
	if int(perGroup) >= r.cfg.DailyPerGroup || int(total) >= r.cfg.DailyTotal {
		r.decide(ctx, m.Seq, "hold", "FOLLOWUP_DAILY_LIMIT", nil)
		return true
	}
	if len(ws) > 0 {
		if next := ws[len(ws)-1].CreatedAt.Add(r.cfg.FollowInterval); now.Before(next) {
			r.delay(ctx, m, next.Sub(now), scheduler.Earlier, "ROUTE_FOLLOW_UP")
			return true
		}
	}
	r.enqueue(ctx, m, wake.KindFollowUp.Name, "ROUTE_FOLLOW_UP", fs.WindowUntil)
	return true
}

// OnSent 实现 output.SentNotifier：她的群消息发出时打开或延长窗口；非跟进唤醒的回复发出后链重新开始（02 §4）。
func (r *Router) OnSent(ctx context.Context, chat core.ChatKey, outID, wakeKind string, at time.Time) {
	if r.cfg.QuietUntil != nil && !r.cfg.QuietUntil(at).IsZero() {
		return
	}
	typ, _, _ := core.ParseChat(chat)
	if typ != core.ChatGroup {
		return
	}
	r.follow.Lock()
	r.silentStreak[chat] = 0
	r.follow.Unlock()
	_ = r.db.Write(ctx, func(tx *store.Tx) error {
		fs, ok, err := store.Get[store.FollowupState](ctx, tx, "chat = ?", string(chat))
		if err != nil {
			return err
		}
		until := at.Add(r.cfg.FollowWindow)
		restart := wakeKind != wake.KindFollowUp.Name || !ok || !at.Before(fs.WindowUntil)
		if !ok {
			return store.Insert(ctx, tx, &store.FollowupState{Chat: chat, WindowUntil: until, ChainStartedAt: at})
		}
		set := map[string]any{"window_until": store.Ms(until), "closed_reason": ""}
		if restart {
			set["chain_started_at"] = store.Ms(at)
		}
		_, err = store.Update[store.FollowupState](ctx, tx, set, "chat = ?", string(chat))
		return err
	})
}

// OnPublished 实现 wake.Notifier：只记录，不改变跟进的状态（02 §2）。
func (r *Router) OnPublished(ctx context.Context, chat core.ChatKey, wak, kind string) {}

// OnSilent 实现 wake.SilentNotifier：
// 1. 群聊明确触发后若模型输出 [沉默]，短暂打开等待窗口接住对方随后的下文；
// 2. 群聊跟进触发若输出 [沉默]，记录该唤醒为沉默轮（不占 ChainMax 开口额度），并在连续沉默达到 SilentCloseCount 时提前关窗。
func (r *Router) OnSilent(ctx context.Context, chat core.ChatKey, wak, kind string, at time.Time) {
	typ, _, _ := core.ParseChat(chat)
	if typ != core.ChatGroup {
		return
	}
	if kind == wake.KindFollowUp.Name {
		var streak int
		var shouldClose bool
		r.follow.Lock()
		if wak != "" {
			if len(r.silentWakes) >= 256 {
				clear(r.silentWakes)
			}
			r.silentWakes[wak] = struct{}{}
		}
		if r.cfg.SilentCloseCount > 0 {
			r.silentStreak[chat]++
			streak = r.silentStreak[chat]
			if streak >= r.cfg.SilentCloseCount {
				shouldClose = true
				r.silentStreak[chat] = 0
			}
		}
		r.follow.Unlock()
		if shouldClose {
			_ = r.db.Write(ctx, func(tx *store.Tx) error {
				fs, ok, err := store.Get[store.FollowupState](ctx, tx, "chat = ?", string(chat))
				if err != nil || !ok || !at.Before(fs.WindowUntil) {
					return err
				}
				if _, err := store.Update[store.FollowupState](ctx, tx, map[string]any{"window_until": int64(0), "closed_reason": "FOLLOWUP_SILENT_CLOSE"}, "chat = ?", string(chat)); err != nil {
					return err
				}
				return tx.InsertDecision(ctx, store.Decision{At: at, Module: "02", SubjectType: "wake", SubjectID: wak, Outcome: "closed",
					Reason: "FOLLOWUP_SILENT_CLOSE", Detail: map[string]any{"silent_streak": streak}})
			})
		}
		return
	}
	if r.cfg.QuietUntil != nil && !r.cfg.QuietUntil(at).IsZero() {
		return
	}
	if r.cfg.SilentFollowWindow <= 0 || kind != wake.KindMention.Name {
		return
	}
	r.follow.Lock()
	r.silentStreak[chat] = 0
	r.follow.Unlock()
	_ = r.db.Write(ctx, func(tx *store.Tx) error {
		fs, ok, err := store.Get[store.FollowupState](ctx, tx, "chat = ?", string(chat))
		if err != nil {
			return err
		}
		until := at.Add(r.cfg.SilentFollowWindow)
		if !ok {
			return store.Insert(ctx, tx, &store.FollowupState{Chat: chat, WindowUntil: until, ChainStartedAt: at})
		}
		if fs.WindowUntil.After(until) {
			return nil
		}
		set := map[string]any{"window_until": store.Ms(until), "closed_reason": ""}
		if !at.Before(fs.WindowUntil) {
			set["chain_started_at"] = store.Ms(at)
		}
		_, err = store.Update[store.FollowupState](ctx, tx, set, "chat = ?", string(chat))
		return err
	})
}

// Stop 停止所有挂起的防抖定时器，供优雅退出或测试清理使用。
func (r *Router) Stop() {
	r.mu.Lock()
	r.closed = true
	for k, e := range r.debounced {
		if e.timer != nil {
			e.timer.Stop()
		}
		delete(r.debounced, k)
	}
	r.mu.Unlock()
}

// scheduleDebounce 在已持有 chatLock 的前提下为明确触发消息设置/重置防抖定时器。
// 返回 true 表示已推迟等待，返回 false 表示已达最长聚合上限应立即入队。
func (r *Router) scheduleDebounce(m store.Message, kind string, reason core.ReasonCode, deadline, now time.Time) bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	cur := r.debounced[m.Chat]
	firstAt := now
	if cur != nil {
		firstAt = cur.firstAt
		if cur.timer != nil {
			cur.timer.Stop()
		}
	}
	wait := r.cfg.InputDebounce
	if r.cfg.InputDebounceMax > 0 {
		rem := firstAt.Add(r.cfg.InputDebounceMax).Sub(now)
		if rem <= 0 {
			delete(r.debounced, m.Chat)
			r.mu.Unlock()
			return false
		}
		if rem < wait {
			wait = rem
		}
	}
	r.debGen++
	gen := r.debGen
	entry := &debounceEntry{gen: gen, firstAt: firstAt, msg: m, kind: kind, reason: reason, deadline: deadline}
	entry.timer = time.AfterFunc(wait, func() { r.flushDebounce(m.Chat, gen) })
	r.debounced[m.Chat] = entry
	r.mu.Unlock()
	return true
}

// extendDebounceForSender 当群里刚触发明确防抖、同一人紧接着又发普通消息（如正文或图片）时，顺延防抖把下文一起聚合进来。
func (r *Router) extendDebounceForSender(m store.Message, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	cur := r.debounced[m.Chat]
	if cur == nil || cur.msg.Sender != m.Sender {
		return
	}
	wait := r.cfg.InputDebounce
	if r.cfg.InputDebounceMax > 0 {
		rem := cur.firstAt.Add(r.cfg.InputDebounceMax).Sub(now)
		if rem <= 0 {
			return
		}
		if rem < wait {
			wait = rem
		}
	}
	if cur.timer != nil {
		cur.timer.Stop()
	}
	r.debGen++
	gen := r.debGen
	cur.gen = gen
	cur.timer = time.AfterFunc(wait, func() { r.flushDebounce(m.Chat, gen) })
}

func (r *Router) flushDebounce(chat core.ChatKey, gen uint64) {
	defer r.lock(chat)()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	cur := r.debounced[chat]
	if cur == nil || cur.gen != gen {
		r.mu.Unlock()
		return
	}
	delete(r.debounced, chat)
	r.mu.Unlock()
	r.enqueue(context.Background(), cur.msg, cur.kind, cur.reason, cur.deadline)
}

// Rescan 是启动时的重新判断（02 §7）：处理位置之后、没有成功提交记录的消息，经统一入口重新判断。
func (r *Router) Rescan(ctx context.Context) {
	chats, _ := r.db.ListChats(ctx, store.ChatActive)
	for _, c := range chats {
		cs, _, _ := store.Get[store.ChatState](ctx, r.db, "chat = ?", string(c.Key))
		ms, _ := store.List[store.Message](ctx, r.db, "msg_seq", 200, "chat = ? AND msg_seq > ? AND kind = ? AND from_self = ?", string(c.Key), cs.ProcessedSeq, string(core.KindChat), false)
		for _, m := range ms {
			ds, _ := r.db.Decisions(ctx, "message", "m"+itoa(m.Seq))
			done := false
			for _, d := range ds {
				if d.Module == "02" && d.Reason != "ROUTE_ENQUEUE_FAILED" {
					done = true
				}
			}
			if !done {
				r.submit(ctx, m.Seq, "")
			}
		}
	}
}

func itoa(n int64) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = digits[n%10]
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func (r *Router) HasPendingDebounce(chat core.ChatKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.debounced[chat] != nil
}
