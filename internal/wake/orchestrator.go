package wake

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// Brain 是 05 的运行接口。
type Brain interface {
	Run(ctx context.Context, spec brain.RunSpec) brain.Result
}

// StageInput 是交给 06 结果处理器的内容（06 §2）。
type StageInput struct {
	Kind string
	Wak, Att, Bat, Ses string
	Chat               core.ChatKey
	Reply              brain.ChatReply
	Deps               []string
	TriggerAt          time.Time // 触发消息的时间，打字延迟扣除思考时间用（06 §5.2）
}

// Stager 是 06 的结果处理器：在发布事务中把回复写成待发消息（06 §2）。
type Stager interface {
	Stage(ctx context.Context, tx *store.Tx, in StageInput) (int, error)
	Kick()
}

// ToolGateway 是 05 的工具网关：尝试开始时签发令牌，结束时作废（05 §3.2、§7）。
type ToolGateway interface {
	Open(spec gateway.OpenSpec) (string, []string)
	Close(att string)
}

// Notifier 是 02 的回调：发布成功并且有待发消息时调用（03 §5.2）。
type Notifier interface {
	OnPublished(ctx context.Context, chat core.ChatKey, wak, kind string)
}

// SilentNotifier 是可选回调：发布成功但模型明确选择 [沉默] 时调用（例如群聊明确触发后短暂等待对方补完下文）。
type SilentNotifier interface {
	OnSilent(ctx context.Context, chat core.ChatKey, wak, kind string, at time.Time)
}

// BatchPublisher 是 07 的批次发布接口：在发布事务内原子发布本批暂存记忆与想法便签。
type BatchPublisher interface {
	PublishBatchTx(ctx context.Context, tx *store.Tx, batID string, now time.Time) (int, error)
}

// Config 是编排的参数 [初始值]。
type Config struct {
	Slots          int
	MaxAttempts    int
	MaxTurns       int
	MaxToolCalls   int // 整次尝试的工具调用上限（05 §10）
	AttemptTimeout time.Duration
	ModelChat      string // 聊天默认（P-25）
	ModelChatLow   string // Pro 使用率 0.6 起新会话使用
	BackoffDefault time.Duration
	BackoffServer  time.Duration
	DeliveryRetry  time.Duration
	StopWait       time.Duration
	// 会话轮换（03 §6.2）
	IdleCache, IdleLong           time.Duration
	IdleCacheTokens, TooLongToken int64
}

// DefaultConfig 是初始值。
func DefaultConfig() Config {
	return Config{Slots: 2, MaxAttempts: 2, MaxTurns: 8, AttemptTimeout: 120 * time.Second, ModelChat: "claude-opus-5-5", ModelChatLow: "claude-sonnet-5-5",
		BackoffDefault: 5 * time.Second, BackoffServer: 30 * time.Second, DeliveryRetry: 30 * time.Second, StopWait: 30 * time.Second,
		IdleCache: 55 * time.Minute, IdleLong: 6 * time.Hour, IdleCacheTokens: 20000, TooLongToken: 40000, MaxToolCalls: 6}
}

// ActivePolicy 与聊天批次在同一个写事务内处理主动联系和查看结算。
type ActivePolicy interface {
	CheckGateTx(context.Context, *store.Tx, store.Wake) (string, error)
	ReserveContactTx(context.Context, *store.Tx, store.Wake) (bool, error)
	ReserveMessagesTx(context.Context, *store.Tx, store.Wake) error
	Finish(context.Context, *store.Tx, store.Wake, bool) error
}

// Deps 是编排器的依赖。
type Deps struct {
	Active ActivePolicy
	// OnReturnToSchedule 在撤回主动唤醒的同一写事务中退回触发，不能另开写事务。
	OnReturnToSchedule func(context.Context, *store.Tx, store.Wake) error
	OnSessionClosed func(context.Context, *store.Tx, string) error
	DB       *store.DB
	Brain    Brain
	Runtime  *RuntimeStore
	Builder  *ctxbuild.Builder
	Ledger   *usage.Ledger
	Stager   Stager
	Gateway  ToolGateway // 为空时不开放工具
	Memory   BatchPublisher
	Media    media.Viewer // 可选：原生视觉 API 驱动首轮自动内联直接发给她的图片
	Notifier Notifier
	Identity core.Identity
	Config   Config
	Clock    core.Clock
	Log      *slog.Logger
}

// Orchestrator 是唤醒编排器。
type Orchestrator struct {
	d      Deps
	rt     *RuntimeStore
	brain  *BrainStates
	lowChats map[core.ChatKey]modelKey
	tierChanges uint64
	kick   chan struct{}
	mu     sync.Mutex
	autonomous core.ChatKey
	hasAutonomous bool
	active map[core.ChatKey]bool // 正在运行的会话（槽位）
	wg     sync.WaitGroup
}

// New 创建编排器。
func New(d Deps) *Orchestrator {
	if d.Clock == nil {
		d.Clock = core.SystemClock{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	d.Log = d.Log.With("module", "03")
	if d.Config.Slots == 0 {
		d.Config = DefaultConfig()
	}
	rt := d.Runtime
	if rt == nil {
		cfg := config.Defaults()
		if d.Config.ModelChat != "" {
			cfg.Brain.Claude.ModelChat = d.Config.ModelChat
		}
		if d.Config.ModelChatLow != "" {
			cfg.Brain.Claude.ModelChatLow = d.Config.ModelChatLow
		}
		rt = NewRuntimeStore(d.DB, cfg, nil, d.Ledger, d.Clock, d.Log)
		if d.DB != nil {
			_ = rt.Init(context.Background())
		}
	}
	o := &Orchestrator{
		d:      d,
		rt:     rt,
		brain:  rt.states,
		lowChats: make(map[core.ChatKey]modelKey),
		kick:   make(chan struct{}, 1),
		active: map[core.ChatKey]bool{},
	}
	return o
}

// BrainStates 返回大脑状态的读写入口。
func (o *Orchestrator) BrainStates() *BrainStates { return o.brain }

// Runtime 返回大脑运行时配置管理器。
func (o *Orchestrator) Runtime() *RuntimeStore { return o.rt }

// Poke 唤醒调度循环（例如热切换后立即重评估 deferred 唤醒）。
func (o *Orchestrator) Poke() { o.wakeUp() }

func (o *Orchestrator) wakeUp() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) decide(ctx context.Context, tx *store.Tx, subj, id, outcome string, reason core.ReasonCode, detail map[string]any) error {
	if reason == "SESSION_CLOSED" && o.d.OnSessionClosed != nil {
		if err := o.d.OnSessionClosed(ctx, tx, id); err != nil {
			return err
		}
	}
	return o.audit(ctx, tx, subj, id, outcome, reason, detail)
}

func (o *Orchestrator) audit(ctx context.Context, tx *store.Tx, subj, id, outcome string, reason core.ReasonCode, detail map[string]any) error {
	return tx.InsertDecision(ctx, store.Decision{At: o.d.Clock.Now(), Module: "03", SubjectType: subj, SubjectID: id, Outcome: outcome, Reason: reason, Detail: detail})
}

// ---- 入队（03 §3） ----

// Request 是一个唤醒请求（03 §3.1）。
type Request struct {
	Kind      string
	Chat      core.ChatKey
	Trigger   store.Trigger
	NotBefore time.Time
}

// Outcome 是入队的结果（02 §5.1 按它计数）。
type Outcome string

const (
	Returned Outcome = "returned" // 未入队，调用者保留调度任务
	Created Outcome = "created"
	Merged  Outcome = "merged"
	Covered Outcome = "covered"
)

// EnqueueResult 是 Enqueue 的返回（03 §12）。
type EnqueueResult struct {
	Wake    string
	Outcome Outcome
}

// processed 返回会话的处理位置。
func processed(ctx context.Context, q store.Querier, chat core.ChatKey) (int64, error) {
	cs, _, err := store.Get[store.ChatState](ctx, q, "chat = ?", string(chat))
	return cs.ProcessedSeq, err
}

// recompute 按剩余触发中优先级最高的一个重新计算类型和优先级，并按防抖计算 not_before（03 §3.2、§3.3）。
func recompute(w *store.Wake, floor time.Time) {
	best := -1
	for i, t := range w.Triggers {
		k := triggerKind(t)
		if best < 0 || k.Priority < triggerKind(w.Triggers[best]).Priority {
			best = i
		}
	}
	if best < 0 {
		return
	}
	k := triggerKind(w.Triggers[best])
	w.Kind, w.Priority = k.Name, k.Priority
	var last time.Time
	for _, t := range w.Triggers {
		if ta := core.FromMillis(t.RequestedAt); ta.After(last) {
			last = ta
		}
	}
	nb := last.Add(k.Quiet)
	if max := w.FirstTriggerAt.Add(k.MaxWait); max.Before(nb) {
		nb = max
	}
	if floor.After(nb) {
		nb = floor
	}
	w.NotBefore = nb
}

// Enqueue 提交一个唤醒请求（03 §3.1–§3.4）。在一个写事务中：覆盖检查、并入待执行的唤醒或新建。
func (o *Orchestrator) Enqueue(ctx context.Context, req Request) (EnqueueResult, error) {
	var res EnqueueResult
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		var err error
		res, err = o.EnqueueTx(ctx, tx, req)
		return err
	})
	if err == nil && res.Outcome != Covered && res.Outcome != Returned {
		o.wakeUp()
	}
	return res, err
}

// EnqueueTx 允许调度器将计数预占与入队同时提交。提交后调用 Poke。
func (o *Orchestrator) EnqueueTx(ctx context.Context, tx *store.Tx, req Request) (EnqueueResult, error) {
	// 复盘只能由 08 以共享批次和隔离会话运行，不能走聊天发布路径。
	if req.Kind == KindReflectionMain.Name || req.Kind == KindReflectionSelf.Name {
		return EnqueueResult{}, errors.New("复盘不能进入聊天队列")
	}
	k, ok := Kinds[req.Kind]
	if !ok {
		return EnqueueResult{}, errors.New("未注册的唤醒类型：" + req.Kind)
	}
	if !o.enabled(req.Kind, req.Chat) {
		return EnqueueResult{Outcome: Returned}, nil
	}
	now := o.d.Clock.Now()
	req.Trigger.Kind = k.Name
	if req.Trigger.RequestedAt == 0 {
		req.Trigger.RequestedAt = core.Millis(now)
	}
	var res EnqueueResult
	err := func() error {
		if req.Kind == KindCheck.Name || req.Kind == KindPlan.Name {
			_, running, err := store.Get[store.Wake](ctx, tx, "chat = ? AND state IN ?", req.Chat, []string{StateRunning, StatePublishPending})
			if err != nil {
				return err
			}
			if running {
				res.Outcome = Returned
				return nil
			}
		}
		ps, err := processed(ctx, tx, req.Chat)
		if err != nil {
			return err
		}
		if !isActive(req.Kind) && req.Trigger.MsgSeq != 0 && req.Trigger.MsgSeq <= ps { // 时点 2：已被覆盖（03 §3.4）
			res.Outcome = Covered
			return nil
		}
		pend, found, err := store.Get[store.Wake](ctx, tx, "chat = ? AND state IN ?", string(req.Chat), []string{StateQueued, StateDeferred})
		if err != nil {
			return err
		}
		if found && incompatible(req.Kind, pend.Kind) {
			if isActive(req.Kind) {
				res.Outcome = Returned
				return nil
			}
			if err := o.withdraw(ctx, tx, pend); err != nil {
				return err
			}
			found = false
		}
		if found {
			pend.Triggers = append(pend.Triggers, req.Trigger)
			recompute(&pend, req.NotBefore)
			if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"triggers_json": jsonOf(pend.Triggers), "kind": pend.Kind, "priority": pend.Priority,
				"not_before": store.Ms(pend.NotBefore)}, "wak_id = ?", pend.ID); err != nil {
				return err
			}
			res = EnqueueResult{Wake: pend.ID, Outcome: Merged}
			return nil
		}
		w := store.Wake{ID: core.NewID("wak"), Chat: req.Chat, State: StateQueued, Triggers: []store.Trigger{req.Trigger}, CreatedAt: now, FirstTriggerAt: now,
			OriginPerson: string(req.Trigger.Sender), OriginReason: string(req.Trigger.Reason)}
		recompute(&w, req.NotBefore)
		if err := store.Insert(ctx, tx, &w); err != nil {
			return err
		}
		res = EnqueueResult{Wake: w.ID, Outcome: Created}
		return o.decide(ctx, tx, "wake", w.ID, "created", "WAKE_CREATED", map[string]any{"kind": w.Kind, "chat": string(w.Chat)})
	}()
	return res, err
}

// ---- 调度（03 §4） ----

// Run 是调度循环，直到 ctx 取消；取消后等待运行中的唤醒结束（03 §9.1）。
func (o *Orchestrator) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			done := make(chan struct{})
			go func() { o.wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(o.d.Config.StopWait):
			}
			return
		case <-t.C:
		case <-o.kick:
		}
		o.schedule(ctx)
	}
}

func (o *Orchestrator) schedule(ctx context.Context) {
	now := o.d.Clock.Now()
	cands, err := store.List[store.Wake](ctx, o.d.DB, "", 0, "state IN ? AND not_before <= ?", []string{StateQueued, StateDeferred}, store.Ms(now))
	if err != nil {
		o.d.Log.Error("读取待执行的唤醒失败", "err", err)
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.Priority != b.Priority { // 明确聊天与跟进先于主动候选
			return a.Priority < b.Priority
		}
		am, bm := a.Kind == KindPrivate.Name && o.d.Identity.IsMaintainerChat(a.Chat), b.Kind == KindPrivate.Name && o.d.Identity.IsMaintainerChat(b.Chat)
		if am != bm {
			return am
		}
		return a.NotBefore.Before(b.NotBefore)
	})
	for _, w := range cands {
		if !o.takeSlot(w) {
			continue
		}
		if !o.start(ctx, w) {
			o.releaseSlot(w.Chat)
			continue
		}
	}
}

func (o *Orchestrator) releaseSlot(key core.ChatKey) {
	o.mu.Lock()
	delete(o.active, key)
	if key == o.autonomous {
		o.autonomous, o.hasAutonomous = "", false
	}
	o.mu.Unlock()
}

// ReflectionSlot 复盘与普通聊天共享并发上限，但绝不走聊天发布流程。
func (o *Orchestrator) ReflectionSlot(ctx context.Context) (func(), error) {
	const key core.ChatKey = "reflection"
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		o.mu.Lock()
		if !o.active[key] && len(o.active) < o.d.Config.Slots && (!o.hasAutonomous || len(o.active)+1 < o.d.Config.Slots) {
			o.active[key] = true
			o.mu.Unlock()
			return func() { o.releaseSlot(key); o.wakeUp() }, nil
		}
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// start 过闸门，通过就把唤醒改为 running 并在一个 goroutine 中执行。
func (o *Orchestrator) start(ctx context.Context, w store.Wake) bool {
	now := o.d.Clock.Now()
	started := false
	var run store.Wake
	var firstSnap RuntimeSnapshot
	firstAtt := core.NewID("att") // 第一次尝试的编号先定下来：探测租约在开始的事务中就记在它名下（03 §4.3 第 2 步）
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		cur, ok, err := store.Get[store.Wake](ctx, tx, "wak_id = ?", w.ID)
		if err != nil || !ok || (cur.State != StateQueued && cur.State != StateDeferred) {
			return err
		}
		if cur.NotBefore.After(now) {
			return nil
		}
		if n, _ := store.Count[store.Wake](ctx, tx, "chat = ? AND state IN ?", string(cur.Chat), []string{StateRunning, StatePublishPending}); n > 0 {
			return nil
		}
		if !o.enabled(cur.Kind, cur.Chat) {
			return o.withdraw(ctx, tx, cur)
		}
		// 过期和覆盖（03 §3.4 时点 3）
		ps, err := processed(ctx, tx, cur.Chat)
		if err != nil {
			return err
		}
		var keep []store.Trigger
		expired := false
		for _, t := range cur.Triggers {
			switch {
			case !isActive(t.Kind) && t.MsgSeq != 0 && t.MsgSeq <= ps:
			case t.Deadline != 0 && (t.Deadline < core.Millis(now) || (isActive(t.Kind) && t.Deadline == core.Millis(now))):
				expired = true
			default:
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			reason := core.ReasonCode("WAKE_COVERED")
			if expired {
				reason = "WAKE_EXPIRED"
			}
			if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateCancelled, "end_reason": string(reason), "ended_at": store.Ms(now)},
				"wak_id = ?", cur.ID); err != nil {
				return err
			}
			if isActive(cur.Kind) && o.d.OnReturnToSchedule != nil {
				cur.DeferReason = string(reason)
				if err := o.d.OnReturnToSchedule(ctx, tx, cur); err != nil {
					return err
				}
			}
			return o.decide(ctx, tx, "wake", cur.ID, "cancelled", reason, nil)
		}
		if len(keep) != len(cur.Triggers) {
			cur.Triggers = keep
			recompute(&cur, time.Time{})
		}
		snap, g := o.gate(ctx, tx, cur, firstAtt)
		if g != "" {
			if (cur.Kind == KindCheck.Name || cur.Kind == KindPlan.Name) && o.d.Active != nil {
				cur.DeferReason = g
				return o.withdraw(ctx, tx, cur)
			}
			if g == "WAKE_QUIET_HOURS" {
				return o.sleep(ctx, tx, cur, now)
			}
			if g == "WAKE_CHAT_INACTIVE" {
				_, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateCancelled, "end_reason": g, "ended_at": store.Ms(now)}, "wak_id = ?", cur.ID)
				return err
			}
			if cur.State == StateDeferred && cur.DeferReason == g {
				return nil // 闸门照旧不通过：状态和原因不变，不重复写记录（03 §4.1）
			}
			if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateDeferred, "defer_reason": g, "triggers_json": jsonOf(cur.Triggers)},
				"wak_id = ?", cur.ID); err != nil {
				return err
			}
			return o.decide(ctx, tx, "wake", cur.ID, "deferred", core.ReasonCode(g), nil)
		}
		// 自由时间只由独立定时处理器执行，禁止借用聊天发布路径。
		if cur.Kind == KindFreeTime.Name {
			return o.withdraw(ctx, tx, cur)
		}
		// 确定范围：(processed_seq, 最新]，整次运行不变（03 §5）
		var top store.Message
		if ms, err := store.List[store.Message](ctx, tx, "msg_seq DESC", 1, "chat = ?", string(cur.Chat)); err != nil {
			return err
		} else if len(ms) > 0 {
			top = ms[0]
		}
		to := top.Seq
		if to < ps {
			to = ps
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateRunning, "started_at": store.Ms(now), "range_from_seq": ps, "range_to_seq": to,
			"triggers_json": jsonOf(cur.Triggers), "kind": cur.Kind, "priority": cur.Priority, "defer_reason": ""}, "wak_id = ? AND state = ?", cur.ID, cur.State); err != nil {
			return err
		}
		cur.State, cur.RangeFromSeq, cur.RangeToSeq, cur.StartedAt = StateRunning, ps, to, now
		snap.release = snap.retain(snap.Provider, ResolveDigestTarget(snap, snap.Config(), snap.Provider).Provider)
		run, firstSnap, started = cur, snap, true
		return o.decide(ctx, tx, "wake", cur.ID, "running", "WAKE_STARTED", map[string]any{"from": ps, "to": to, "provider": snap.Provider, "gen": snap.Gen})
	})
	if err != nil {
		if firstSnap.release != nil {
			firstSnap.release()
		}
		o.d.Log.Error("开始唤醒失败", "wake", w.ID, "err", err)
		return false
	}
	if !started {
		return false
	}
	o.wg.Add(1)
	go func() {
		defer o.wg.Done()
		defer o.wakeUp()
		defer o.releaseSlot(run.Chat)
		o.execute(ctx, run, firstAtt, firstSnap)
	}()
	return true
}

// gate 是每次尝试之前的闸门（03 §4.2）。返回本次准入锁定的运行时快照和不通过的原因码（通过时原因码为空）。
// att 是将要开始的尝试：大脑是 limited 时，它可以在同一个事务中取得探测租约（03 §4.3）。
func (o *Orchestrator) gate(ctx context.Context, tx *store.Tx, w store.Wake, att string) (RuntimeSnapshot, string) {
	now := o.d.Clock.Now()
	snap, err := o.rt.SnapshotTx(ctx, tx)
	if err != nil {
		return snap, "WAKE_BRAIN_DOWN"
	}
	if w.Kind != KindFreeTime.Name && !o.d.Identity.IsMaintainerChat(w.Chat) {
		if c, ok, _ := tx.GetChat(ctx, w.Chat); !ok || c.Status != store.ChatActive {
			return snap, "WAKE_CHAT_INACTIVE"
		}
	}
	if err := o.checkGate(ctx, tx, w); err != nil {
		return snap, err.Error()
	}
	if p, ok, _ := store.Get[store.Pause](ctx, tx, "id = 1"); ok && now.Before(p.Until) {
		return snap, "WAKE_PAUSED"
	}
	if cs, ok, _ := store.Get[store.ChatState](ctx, tx, "chat = ?", string(w.Chat)); ok && now.Before(cs.MutedUntil) {
		return snap, "WAKE_MUTED"
	}
	if n, _ := store.Count[store.Batch](ctx, tx, "state IN ? AND att_id IN (SELECT att_id FROM attempts WHERE wak_id IN (SELECT wak_id FROM wakes WHERE chat = ?))",
		[]string{"committed", "publish_failed"}, string(w.Chat)); n > 0 {
		return snap, "WAKE_PUBLISH_PENDING"
	}
	if o.quiet(ctx, tx, w, now) {
		return snap, "WAKE_QUIET_HOURS"
	}
	snap, independent, reason := o.wakeRoute(ctx, tx, w, snap)
	if reason != "" && (independent || reason != "WAKE_PRO_BRAKE") {
		return snap, reason
	}
	if !o.rt.usable(snap) {
		return snap, "WAKE_BRAIN_DOWN"
	}
	bs, err := o.brain.targetIn(ctx, tx, snap.target())
	snap.stateVer = bs.Ver
	if err != nil {
		return snap, "WAKE_BRAIN_DOWN"
	}
	probe, acquire := false, false
	switch {
	case bs.State == BrainHealthy:
		if reason != "" {
			return snap, reason
		}
	case bs.State == BrainLimited && att != "" && bs.ProbeAtt == att:
		probe = true // 已经持有租约。租约只越过 limited，状态转为其他故障时不再有效（03 §4.3 第 4 步）
	case bs.State == BrainLimited && att != "" && bs.ProbeAtt == "" && bs.CheckAtt == "" && (bs.RetryAt.IsZero() || !now.Before(bs.RetryAt)) && !o.brain.IsDigestProbing(snap.Provider):
		probe, acquire = true, true
	default:
		return snap, "WAKE_BRAIN_DOWN"
	}
	// 探测租约只豁免 rejected 和全停，仍遵守低档刹车（03 §4.3）。
	if o.d.Ledger != nil && (probe || !independent && snap.Provider != snap.ForRole("chat").Provider) && snap.Capabilities(snap.Provider).SupportsRateLimitWindow {
		if pro, err := o.d.Ledger.ProIn(ctx, tx, snap.Provider); err != nil {
			return snap, "WAKE_BRAIN_DOWN"
		} else {
			if probe {
				pro.Rejected = false
				pro.Utilization = min(pro.Utilization, .75)
			}
			if brake(w.Kind, pro) {
				return snap, "WAKE_PRO_BRAKE"
			}
		}
	}
	if acquire && w.Kind != KindFreeTime.Name {
		// 其余闸门都通过之后才取租约，所以不会“拿了租约却被后面的闸门挡住”（03 §4.3 第 2 步）
		n, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{"probe_att": att},
			"provider = ? AND state = ? AND ver = ? AND probe_att = ? AND check_att = ?", snap.Provider, BrainLimited, bs.Ver, "", "")
		if err != nil || n == 0 {
			return snap, "WAKE_BRAIN_DOWN"
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"probe": true}, "wak_id = ?", w.ID); err != nil {
			return snap, "WAKE_BRAIN_DOWN"
		}
		_ = o.decide(ctx, tx, "wake", w.ID, "probe", "PROBE_ACQUIRED", map[string]any{"att": att, "provider": snap.Provider, "revision": snap.ProviderRev, "ver": bs.Ver})
	}
	if !independent {
		o.noteTier(ctx, tx, w, snap)
	}
	return snap, ""
}

func jsonOf(v any) any {
	b, _ := jsonMarshal(v)
	return string(b)
}

// SetNotifier 接上 02（两者互相引用）。
func (o *Orchestrator) SetNotifier(n Notifier) { o.d.Notifier = n }

type checkDeferred string

func (d checkDeferred) Error() string { return string(d) }

func (o *Orchestrator) checkGate(ctx context.Context, tx *store.Tx, w store.Wake) error {
	if (w.Kind != KindCheck.Name && w.Kind != KindPlan.Name) || o.d.Active == nil {
		return nil
	}
	reason, err := o.d.Active.CheckGateTx(ctx, tx, w)
	if err != nil {
		return checkDeferred("WAKE_DEFERRED")
	}
	if reason != "" {
		return checkDeferred(reason)
	}
	pend, ok, err := store.Get[store.Wake](ctx, tx, "chat = ? AND wak_id <> ? AND state IN ?", w.Chat, w.ID, []string{StateQueued, StateDeferred})
	if err != nil || (ok && !isActive(pend.Kind)) {
		return checkDeferred("WAKE_DEFERRED")
	}
	return nil
}
