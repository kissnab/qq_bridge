// Package app 把各模块组装成一个运行中的 bridge。main 和端到端测试用同一套组装。
package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/brain/driver/antigravity"
	"github.com/kissnab/claude_bridge/internal/brain/driver/claude"
	"github.com/kissnab/claude_bridge/internal/brain/driver/openai"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/output"
	review "github.com/kissnab/claude_bridge/internal/reflect"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/replay"
	"github.com/kissnab/claude_bridge/internal/router"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/sticker"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools"
	toolsmedia "github.com/kissnab/claude_bridge/internal/tools/media"
	toolssticker "github.com/kissnab/claude_bridge/internal/tools/sticker"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// Paths 是数据目录下的固定路径（00 §4.1）。
type Paths struct {
	Data, Run, DB, Sock, Lock, Status string
}

// PathsFor 返回配置对应的路径。
func PathsFor(cfg config.Config) Paths {
	run := filepath.Join(cfg.Paths.Data, "run")
	return Paths{Data: cfg.Paths.Data, Run: run, DB: filepath.Join(cfg.Paths.Data, "agent.db"), Sock: filepath.Join(run, "ctl.sock"),
		Lock: filepath.Join(run, "bridge.lock"), Status: filepath.Join(cfg.Paths.Data, "status.json")}
}

// ClientOptions 把配置转为通道的选项。
func ClientOptions(cfg config.Config, sec config.Secrets) onebot.Options {
	o := cfg.OneBot
	return onebot.Options{URL: o.URL, Token: sec.OneBotToken.Value(), SelfQQ: cfg.Identity.SelfQQ, ActionTimeout: o.ActionTimeout.Duration,
		HeartbeatMisses: o.HeartbeatMisses, ReconnectMin: o.ReconnectMin.Duration, ReconnectMax: o.ReconnectMax.Duration,
		ReconnectMaxOffline: o.ReconnectMaxOffline.Duration, FrameLimit: o.FrameLimitMB << 20, PreauthBuffer: o.PreauthBuffer,
		LateResponseKeep: 5 * time.Minute}
}

// App 是组装好的 bridge。
type App struct {
	Autonomy *autonomy.Service
	Ledger  *usage.Ledger
	Builder *ctxbuild.Builder
	Reg     *brain.Registry
	Engine  *brain.Engine
	Runtime *wake.RuntimeStore
	Wake    *wake.Orchestrator
	Router  *router.Router
	Sched   *scheduler.Scheduler
	Gateway *gateway.Gateway
	// Relations 是关系网（04 §4.5）
	// Digest 运行积压概要（04 §4.7）
	Digest *digest.Service
	// Media 保存收到的图片（10）
	Media *media.Service
	Stickers *sticker.Service
	// Memory 是长期记忆与公开授权（07）
	Memory *memory.Service
	Reflect *review.Service
	// Replay 是回放评估（11）
	Replay    *replay.Service
	Relations *relations.Store
	gwLn      net.Listener

	Cfg     config.Config
	Paths   Paths
	DB      *store.DB
	Client  *onebot.Client
	Ingest  *ingest.Processor
	Sender  *output.Sender
	Alerter *ops.Alerter
	Status  *ops.StatusWriter
	Ops     *ops.Ops
	log     *slog.Logger

	downSince  atomic.Int64
	proxyCheck func(context.Context) error
}

// Option 调整组装（测试用）。
type Option func(*options)

func WithPair(pair config.Pair, id string) Option {
	return func(o *options) { o.pair, o.id = pair, id }
}

type options struct {
	pair config.Pair
	id string
	claudeEnv     []string
	clock         core.Clock
	proxyCheck    func(context.Context) error
	hasProxyCheck bool
}

// WithClaudeEnv 给 claude 子进程加上额外的环境变量（测试中给假 claude 传脚本路径）。
func WithClaudeEnv(env ...string) Option { return func(o *options) { o.claudeEnv = env } }

// WithProxyCheck 覆盖默认的代理可达性检查（测试中屏蔽宿主 HTTPS_PROXY）。
func WithProxyCheck(f func(context.Context) error) Option {
	return func(o *options) { o.proxyCheck, o.hasProxyCheck = f, true }
}

// Build 打开数据库并组装各模块。调用方负责单实例锁。
func Build(ctx context.Context, cfg config.Config, sec config.Secrets, log *slog.Logger, opts ...Option) (*App, error) {
	var op options
	for _, f := range opts {
		f(&op)
	}
	if log == nil {
		log = slog.Default()
	}
	p := PathsFor(cfg)
	if err := os.MkdirAll(p.Run, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, p.DB)
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, Paths: p, DB: db, log: log}
	id := cfg.IdentityInfo()
	a.Client = onebot.New(ClientOptions(cfg, sec), onebot.Hooks{
		OnState:    a.onState,
		OnOnline:   func(ctx context.Context) { a.Ingest.BackfillAll(ctx) },
		OnOversize: func(n int) { a.Ingest.Rejected(context.Background(), "INGEST_FRAME_TOO_LARGE", n) },
		OnBadFrame: func(n int) { a.Ingest.Rejected(context.Background(), "INGEST_DECODE_FAILED", n) },
	}, log)
	// 10：收到图片时就保存原图（01 §5.5）+ 周期性容量回收与基础看图（10 §3、§5）
	mcfg := media.DefaultConfig(filepath.Join(cfg.Paths.Data, "media"))
	if cfg.Media.Keep.Duration > 0 {
		mcfg.Keep = cfg.Media.Keep.Duration
	}
	mcfg.MaxDiskMB = cfg.Media.MaxDiskMB
	if cfg.Media.MaxEdge > 0 {
		mcfg.MaxEdge = cfg.Media.MaxEdge
	}
	if cfg.Media.JPEGQuality > 0 {
		mcfg.JPEGQuality = cfg.Media.JPEGQuality
	}
	a.Media = media.New(db, mcfg, nil, log)
	a.Media.SetAttachmentResolver(onebot.AttachmentResolver{Doer: a.Client})
	a.Sched = scheduler.New(db, nil, log)
	a.Autonomy = &autonomy.Service{DB: db, Config: cfg, Clock: core.SystemClock{}, Sched: a.Sched}
	a.Ingest = ingest.New(ingest.Deps{DB: db, OnEpochChanged: a.Autonomy.OnEpochChanged, Channel: a.Client, Identity: id, Config: cfg, Media: a.Media, Log: log})
	a.Sender = output.New(db, a.Client, a.Ingest, id, cfg, nil, log)
	a.Sender.Active = a.Autonomy
	a.Stickers = sticker.New(db, filepath.Join(cfg.Paths.Data, "stickers"), a.Media, cfg.Stickers, nil, log)
	a.Sender.SetStickers(a.Stickers)
	// 06 §4.2：文转图。字体缺失时只记日志，长内容改用合并转发（AC-06-09）
	if ti, err := output.NewTextImage(cfg.Send.FontRegular, cfg.Send.FontBold); err != nil {
		log.Warn("文转图的字体不可用，长内容将用合并转发", "err", err)
	} else {
		a.Sender.SetTextImage(ti, filepath.Join(cfg.Paths.Data, "media"))
	}
	a.Ingest.SetHooks(a.Sender, a.Sender)
	a.Alerter = ops.NewAlerter(db, a.Sender, nil, log)
	a.Ingest.SetAlerts(a.Alerter)
	a.Status = ops.NewStatusWriter(db, p.Status, nil, log)
	a.Ops = ops.New(db, a.Ingest, a.Alerter, a.Sender, a.Status, id, cfg, nil, log)
	a.Ops.RegisterStickers(a.Stickers)
	approvals := &ingest.Approvals{Processor: a.Ingest, Client: a.Client, Sched: a.Sched}
	approvals.Register()
	if cfg.Autonomy.Enabled && cfg.Autonomy.ApprovalEnabled {
		a.Ops.RegisterApprovals(approvals)
	}
	a.Ingest.SetCommands(a.Ops)
	if err := a.Ingest.EnsureMaintainerChat(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := a.Sender.Recover(ctx); err != nil {
		db.Close()
		return nil, err
	}

	// P1：用量、上下文组装、大脑、唤醒编排、唤醒判断
	ledgerCfg := usage.DefaultConfig()
	ledgerCfg.PriorityGuardEnabled = cfg.Autonomy.Enabled
	for scope, limit := range cfg.Usage.Limits {
		ledgerCfg.Limits[usage.Scope(scope)] = limit
	}
	a.Ledger = usage.New(db, ledgerCfg, nil, log)
	ccfg := ctxbuild.DefaultConfig()
	ccfg.IdentityPath = cfg.Paths.Identity
	ccfg.MaxEpisodesInCtx = cfg.Reflect.MaxEpisodesInCtx
	a.Builder = ctxbuild.New(db, ccfg, id, nil)
	// 04 §4.5：关系网。无效的文件按不存在处理并告警，修正后解除（12 §7.1）
	a.Relations = relations.New(cfg.Paths.Relations, func(p relations.Problem) {
		a.Alerter.Open(context.Background(), "relations_invalid", "relations_invalid:"+p.Path, "normal", map[string]any{"reason": p.Reason})
	}, func(path string) { a.Alerter.Resolve(context.Background(), "relations_invalid:"+path) })
	a.Builder.SetRelations(a.Relations)
	httpsProxy, noProxy := os.Getenv("HTTPS_PROXY"), os.Getenv("NO_PROXY")
	claudeProf, _ := cfg.BrainProfileFor("claude")
	workDir := filepath.Join(cfg.Paths.Data, "ws")
	attemptRoot := filepath.Join(cfg.Paths.Data, "wakes")
	configDir := filepath.Join(cfg.Paths.Data, "claude")
	cdrvCfg := claude.Config{
		ClaudeBin:  claudeProf.Bin,
		WorkDir:    workDir,
		ConfigDir:  configDir,
		OAuthToken: sec.ClaudeToken.Value(),
		HTTPSProxy: httpsProxy,
		NoProxy:    noProxy,
		ExtraEnv:   op.claudeEnv,
		Log:        log,
	}
	if op.hasProxyCheck {
		if op.proxyCheck != nil {
			cdrvCfg.ProxyCheck = op.proxyCheck
		} else {
			cdrvCfg.ProxyCheck = func(context.Context) error { return nil }
		}
		a.proxyCheck = cdrvCfg.ProxyCheck
	} else if httpsProxy != "" {
		cdrvCfg.ProxyCheck = proxyCheck(httpsProxy)
		a.proxyCheck = cdrvCfg.ProxyCheck
	}
	for _, d := range []string{workDir, attemptRoot, configDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			db.Close()
			return nil, err
		}
	}
	// 07：记忆与向量（embedding 默认关闭，纯 FTS5 降级可用）
	embKey := sec.APIKey(cfg.Embedding.APIKeyEnv).Value()
	embClient := memory.NewEmbedClient(cfg.Embedding, embKey)
	a.Memory = memory.New(db, memory.ConfigFromEmbedding(cfg.Embedding), embClient, nil, log)
	a.Builder.SetMemory(a.Memory)
	var disclosureMu sync.Mutex
	refreshDisclosurePolicy := func(ctx context.Context, cfg config.MemoryDisclosureConfig) {
		disclosureMu.Lock()
		defer disclosureMu.Unlock()
		// 热发布和复盘提交可能相邻完成，持锁后始终取最新配置。
		if a.Runtime != nil {
			cfg = a.Runtime.Config().MemoryDisclosure
		}
		states, err := store.List[store.PersonFamiliarityState](ctx, db, "", 0, "")
		if err != nil {
			log.Error("读取熟悉度失败，暂停跨群披露", "err", err)
			cfg.CrossChatSharedEnabled = false
			states = nil
		}
		p := visibility.DisclosurePolicy(cfg, states)
		a.Memory.Checker().SetPolicy(p)
		a.Builder.SetDisclosurePolicy(p)
	}
	refreshDisclosurePolicy(ctx, cfg.MemoryDisclosure)
	// 05 §7：工具网关，只监听回环；工具按能力分在 internal/tools 中
	a.Gateway = gateway.New(db, nil, log)
	chatKinds := append(wake.ChatKinds(), wake.KindCheck.Name, wake.KindPlan.Name, wake.KindBrief.Name)
	a.Gateway.Register(tools.All(tools.Deps{History: a.Builder, ChatKinds: chatKinds, Web: searcher(cfg, db, a.Alerter),
		WebFetch: fetcher(cfg, db, httpsProxy, noProxy), Media: a.Media, Memory: a.Memory})...)
	a.Gateway.Register(toolssticker.Provider{Library: a.Stickers, Kinds: wake.ChatKinds()})
	a.Gateway.Register(toolsmedia.VideoProvider{V: a.Media, Kinds: wake.ChatKinds()})
	var gwURL string
	if a.gwLn, gwURL, err = a.Gateway.Listen("127.0.0.1:0"); err != nil {
		db.Close()
		return nil, err
	}
	toolTimeout := a.Gateway.MaxTimeout()
	agyProf, _ := cfg.BrainProfileFor("antigravity")
	agyHome := filepath.Join(cfg.Paths.Data, "agy", "auth_home")
	if err := os.MkdirAll(agyHome, 0o700); err != nil {
		db.Close()
		return nil, err
	}
	agyCfg := antigravity.Config{
		Bin:        agyProf.Bin,
		AuthHome:   agyHome,
		AuthMode:   cfg.Brain.Antigravity.AuthMode,
		APIKey:     sec.GeminiAPIKey.Value(),
		ProbeURL:   cfg.Brain.Antigravity.ProbeURL,
		HTTPSProxy: httpsProxy,
		NoProxy:    noProxy,
		Log:        log,
	}
	if op.hasProxyCheck {
		if op.proxyCheck != nil {
			agyCfg.ProxyCheck = op.proxyCheck
		} else {
			agyCfg.ProxyCheck = func(context.Context) error { return nil }
		}
	}
	factory := func(cfg config.Config, sec config.Secrets, provider string) brain.Driver {
		prof, _ := cfg.BrainProfileFor(provider)
		switch provider {
		case "claude":
			c := cdrvCfg
			c.ClaudeBin, c.OAuthToken = prof.Bin, sec.ClaudeToken.Value()
			return claude.New(c)
		case "antigravity":
			c := agyCfg
			c.Bin, c.APIKey = prof.Bin, sec.GeminiAPIKey.Value()
			c.ProbeURL, c.AuthMode = cfg.Brain.Antigravity.ProbeURL, cfg.Brain.Antigravity.AuthMode
			return antigravity.New(c)
		}
		name := provider[len("api:"):]
		ac := cfg.Brain.API[name]
		return openai.New(openai.Config{
			Name:                   "api:" + name,
			Dialect:                ac.Dialect,
			BaseURL:                ac.BaseURL,
			ProbeURL:               ac.ProbeURL,
			APIKey:                 sec.APIKey(ac.APIKeyEnv).Value(),
			Proxy:                  ac.Proxy,
			EnvHTTPSProxy:          httpsProxy,
			EnvNoProxy:             noProxy,
			MaxOutputTokens:        ac.MaxOutputTokens,
			DefaultMaxOutputTokens: int(a.Ledger.OutCap()),
			ExtraHeaders:           ac.ExtraHeaders,
			Compat: openai.CompatOverrides{
				MaxTokensField:        ac.Compat.MaxTokensField,
				SystemRole:            ac.Compat.SystemRole,
				StreamIncludeUsage:    ac.Compat.StreamIncludeUsage,
				ReasoningEffort:       ac.Compat.ReasoningEffort,
				StripReasoningContent: ac.Compat.StripReasoningContent,
				ExtraBody:             ac.Compat.ExtraBody,
			},
			Gemini: ac.Gemini,
			Log:    log,
		})
	}
	drivers := []brain.Driver{factory(cfg, sec, "claude"), factory(cfg, sec, "antigravity")}
	for _, name := range cfg.APINames() {
		drivers = append(drivers, factory(cfg, sec, "api:"+name))
	}
	a.Reg = brain.NewRegistry(drivers...)
	a.Engine = brain.NewEngine(brain.EngineConfig{AttemptRoot: attemptRoot, GatewayURL: gwURL, ToolTimeout: toolTimeout, Log: log}, a.Reg)
	a.Runtime = wake.NewRuntimeStore(db, cfg, a.Reg, a.Ledger, nil, log)
	var buildDriver wake.DriverFactory
	if op.pair.Dir != "" {
		buildDriver = factory
	}
	a.Runtime.ConfigurePublication(op.pair, sec, op.id, buildDriver)
	a.Ops.Publication = a.Runtime.Apply
	a.Ops.Discover = ops.NewDiscovery(a.Runtime, agyHome)
	if err := a.Runtime.Init(ctx); err != nil {
		db.Close()
		return nil, err
	}
	initSnap := a.Runtime.Snapshot()
	wcfg := wake.DefaultConfig()
	wcfg.ModelChat, wcfg.ModelChatLow, wcfg.Slots = initSnap.ModelChat, initSnap.ModelChatLow, cfg.Brain.Slots
	// 04 §4.7：积压概要。用同一个引擎；自己的配置错误时停用并告警，聊天不受影响
	a.Digest = digest.New(db, a.Engine, a.Ledger, digest.DefaultConfig(), nil, log)
	a.Digest.OnDisabled = func(ctx context.Context, class string) {
		a.Alerter.Open(ctx, "digest_disabled", "digest_disabled", "normal", map[string]any{"reason": class})
	}
	a.Builder.SetDigester(a.Digest)
	a.Autonomy.Ledger = a.Ledger
	a.Memory.PublishPlanTx = a.Autonomy.PublishPlanTx
	a.Memory.PublishAttentionTx = a.Autonomy.PublishAttentionTx
	a.Gateway.Register(tools.Plans{Service: a.Autonomy}, tools.Autonomy{Service: a.Autonomy})
	a.Builder.AttentionEnabled = a.Autonomy.Allows
	var onClose func(context.Context, *store.Tx, string) error
	internalTasks := review.New(review.Deps{DB: db, Config: cfg, Scheduler: a.Sched, Memory: a.Memory, Digest: a.Digest,
		Brain: a.Engine, Gateway: a.Gateway, Ledger: a.Ledger, Runtime: a.Runtime, AttentionList: a.Autonomy.ListAttention})
	internalTasks.OnFamiliarityPublished = func(ctx context.Context) {
		refreshDisclosurePolicy(ctx, a.Runtime.Config().MemoryDisclosure)
	}
	a.Gateway.Register(tools.Reflection{Service: internalTasks})
	if cfg.Reflect.Enabled {
		a.Reflect = internalTasks
		a.Sender.OnReplySentTx = a.Reflect.ScheduleTransientSummaryTx
		a.Memory.OnPublished = a.Reflect.Changed
		onClose = a.Reflect.ScheduleSummary
		a.Ops.RegisterReflect(a.Reflect)
		a.registerReflectJobs()
	}
	a.Wake = wake.New(wake.Deps{DB: db, Active: a.Autonomy, OnReturnToSchedule: a.Autonomy.Return, OnSessionClosed: onClose, Brain: a.Engine, Runtime: a.Runtime, Builder: a.Builder, Ledger: a.Ledger, Stager: a.Sender, Gateway: a.Gateway, Memory: a.Memory, Media: a.Media, Identity: id, Config: wcfg, Log: log})
	a.Media.SetVideoAnalyzer(a.Wake.MediaAnalyzer())
	a.Gateway.KindEnabled = a.Wake.AllowsTools
	a.Autonomy.Wake = a.Wake
	a.Autonomy.Register()
	internalTasks.Gate = a.Wake.ReflectionGate
	internalTasks.FreeSlot = a.Wake.FreeTimeSlot
	a.Sched.Register(scheduler.Handler{Kind: core.JobFreeTime, Timeout: 6*time.Minute, Run: internalTasks.FreeTime})
	if a.Reflect != nil {
		a.Reflect.Slot = a.Wake.ReflectionSlot
	}
	a.Digest.AllowProd = a.Runtime.AllowProd
	a.Digest.State = a.Wake.BrainStates()
	a.Runtime.SetHooks(func(from, to wake.RuntimeSnapshot) {
		ctx := context.Background()
		prev, next := from.Config(), to.Config()
		a.Stickers.SetConfig(next.Stickers)
		refreshDisclosurePolicy(ctx, next.MemoryDisclosure)
		a.Ledger.SetPriorityGuardEnabled(next.Autonomy.Enabled)
		if err := a.Autonomy.ApplyHotConfig(ctx, next); err != nil {
			log.Error("热更新自主任务失败", "err", err)
		}
		if prev.Autonomy.Enabled != next.Autonomy.Enabled || prev.Autonomy.FreeTimeEnabled != next.Autonomy.FreeTimeEnabled ||
			!slices.Equal(prev.Schedule.FreeTimeSlots, next.Schedule.FreeTimeSlots) {
			if err := internalTasks.SyncFreeTime(ctx); err != nil {
				log.Error("热更新自由时间失败", "err", err)
			}
		}
		if a.Runtime.AllowProd(to.Provider) {
			a.Alerter.Resolve(context.Background(), "brain_prod_disabled")
		}
		a.Wake.Poke()
		if err := a.Status.Write(context.Background()); err != nil {
			log.Warn("刷新状态文件失败", "err", err)
		}
	}, a.Digest.ClearDisabled)
	rtcfg := router.DefaultConfig()
	rtcfg.QuietUntil = func(at time.Time) time.Time { return wake.QuietUntil(a.Runtime.Config().Schedule, at) }
	rtcfg.IgnoredSenders = cfg.Router.IgnoredSenders
	if cfg.Router.GroupLimit10m > 0 {
		rtcfg.GroupLimit10m = cfg.Router.GroupLimit10m
	}
	if cfg.Router.GroupLimit1h > 0 {
		rtcfg.GroupLimit1h = cfg.Router.GroupLimit1h
	}
	if cfg.Router.PrivateLimit10m > 0 {
		rtcfg.PrivateLimit10m = cfg.Router.PrivateLimit10m
	}
	if cfg.Router.PrivateLimit1h > 0 {
		rtcfg.PrivateLimit1h = cfg.Router.PrivateLimit1h
	}
	if cfg.Router.FollowupDailyPerGroup > 0 {
		rtcfg.DailyPerGroup = cfg.Router.FollowupDailyPerGroup
	}
	if cfg.Router.FollowupDailyTotal > 0 {
		rtcfg.DailyTotal = cfg.Router.FollowupDailyTotal
	}
	if cfg.Router.FollowupChainMax >= 0 {
		rtcfg.ChainMax = cfg.Router.FollowupChainMax
	}
	if cfg.Router.FollowupSilentClose >= 0 {
		rtcfg.SilentCloseCount = cfg.Router.FollowupSilentClose
	}
	rtcfg.InputDebounce = 3 * time.Second
	rtcfg.InputDebounceMax = 10 * time.Second
	rtcfg.SilentFollowWindow = 60 * time.Second
	a.Router = router.New(db, a.Wake, id, rtcfg, nil, log)
	a.Autonomy.HasPendingDebounce = a.Router.HasPendingDebounce
	// 09：定时任务。处理器在 Run 之前注册（00 §12）
	a.Router.SetJobs(a.Sched)
	a.Ingest.SetHooks(a.Sender, a.Router)
	a.Sched.Register(a.Router.DelayedHandler())
	a.Sched.Register(a.sessionSweep())
	a.Sched.Register(a.retention())
	if embClient.Enabled() {
		a.Sched.Register(a.vectorSync())
	}
	if initSnap.Provider == "claude" || sec.ClaudeToken.Present() {
		a.Sched.Register(ops.TokenReminder(a.Alerter, sec.ClaudeIssuedAt, nil))
	}
	a.Wake.SetNotifier(a.Router)
	a.Sender.SetNotifier(a.Router)
	a.Ingest.SetRouter(a.Router)
	a.Ops.RegisterWake(a.Wake)
	a.Ops.RegisterCheck(a.Wake.StartCheck)
	a.Ops.RegisterBrain(a.Wake)
	a.Ops.LiveConfig = a.Runtime.Config
	a.Ops.RegisterMemory(a.Memory)
	a.Status.SetRuntime(func(ctx context.Context) (wake.RuntimeSnapshot, string) {
		snap := a.Runtime.Snapshot()
		st := ""
		if bs, err := a.Wake.BrainStates().EffectiveTarget(ctx, snap); err == nil {
			st = bs.State
		}
		if snap.Driver(snap.Provider) == nil {
			st = wake.BrainConfigError
		}
		return snap, st
	})
	a.Status.SetDigest(func(context.Context) (string, string, bool) {
		dt := wake.ResolveDigestTarget(a.Runtime.Snapshot(), a.Runtime.Config())
		return dt.Provider, dt.Model, dt.Independent
	})
	a.Ops.RegisterRelations(a.Relations.CheckAll)
	// 11：回放评估。回放空间是单独的数据库；用量只在“回放”额度范围内；闸门只读正式空间的状态
	a.Replay = replay.New(db, a.Client, cfg.Paths.Data, replay.DefaultConfig(), nil, log)
	a.Ingest.SetSamples(a.Replay)
	a.Replay.SetRuntime(replay.Runtime{
		Identity:       id,
		IdentityPath:   cfg.Paths.Identity,
		Ledger:         a.Ledger,
		Reg:            a.Reg,
		ActiveProvider: func() string { return a.Runtime.Snapshot().Provider },
		DigestTarget: func() (string, string) {
			s := a.Runtime.Snapshot()
			t := wake.ResolveDigestTarget(s, s.Config())
			return t.Provider, t.Model
		},
		MediaMaxEdge:     mcfg.MaxEdge,
		MediaJPEGQuality: mcfg.JPEGQuality,
		Ctx:              ccfg,
		Bind: func() replay.Binding {
			snap := a.Runtime.Snapshot()
			live, secrets := snap.Config(), snap.Credentials()
			return replay.Binding{
				WindowFence: snap.WindowFence,
				SupportsVision: func(provider, model string) bool { return wake.SupportsVision(live, provider, model) },
				Runner: func(configDir, attemptRoot, workDir, gatewayURL string, toolTimeout time.Duration) replay.Brain {
					for _, d := range []string{configDir, attemptRoot, workDir} {
						_ = os.MkdirAll(d, 0o700)
					}
					c := cdrvCfg
					prof, _ := live.BrainProfileFor("claude")
					c.ClaudeBin, c.OAuthToken = prof.Bin, secrets.ClaudeToken.Value()
					c.ConfigDir, c.WorkDir = configDir, workDir
					ac := agyCfg
					ac.DisablePool = true
					ac.Bin, ac.APIKey = live.Brain.Antigravity.Bin, secrets.GeminiAPIKey.Value()
					ac.ProbeURL, ac.AuthMode = live.Brain.Antigravity.ProbeURL, live.Brain.Antigravity.AuthMode
					var drvs []brain.Driver
					drvs = append(drvs, claude.New(c), antigravity.New(ac))
					for _, name := range live.APINames() {
						drvs = append(drvs, factory(live, secrets, "api:"+name))
					}
					return brain.NewEngine(brain.EngineConfig{AttemptRoot: attemptRoot, GatewayURL: gatewayURL, ToolTimeout: toolTimeout, Log: log}, brain.NewRegistry(drvs...))
				},
			}
		},
		Gate:          func(ctx context.Context) string { return replayGate(ctx, a) },
		CandidateGate: func(ctx context.Context, prov string) string { return replayCandidateGate(ctx, a, prov) },
		FixGate:       a.Wake.FixGate,
		FixGateFor:    a.Wake.FixGateFor,
	})
	a.Ops.RegisterReplay(a.Replay)
	if err := a.Replay.Recover(ctx); err != nil {
		db.Close()
		return nil, err
	}
	a.Wake.BrainStates().OnChange(func(ctx context.Context, from, to, reason string) {
		if from != wake.BrainHealthy {
			a.Alerter.Resolve(ctx, "brain_"+from)
		}
		if to != wake.BrainHealthy {
			a.Alerter.Open(ctx, "brain_"+to, "brain_"+to, "urgent", map[string]any{"reason": reason})
		}
	})
	if err := a.Wake.BrainStates().ResetConfigErrorOnStart(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := ccfg.Validate(); err != nil { // 04 §5.4：预算配置矛盾时进入 config_error
		_ = a.Wake.BrainStates().ReportFault(ctx, wake.BrainConfigError, err.Error())
	}
	if !a.Runtime.AllowProd(initSnap.Provider) {
		// 仅单独告警，不写入 BrainStates.config_error，避免阻断健康测试端点的离线回放（C01）。
		a.Alerter.Open(ctx, "brain_prod_disabled", "brain_prod_disabled", "urgent", map[string]any{"provider": initSnap.Provider})
	} else {
		a.Alerter.Resolve(ctx, "brain_prod_disabled")
	}
	if err := a.Wake.Recover(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if a.Reflect != nil {
		if err := a.Reflect.Recover(ctx); err != nil {
			a.gwLn.Close()
			db.Close()
			return nil, err
		}
	}
	if err := a.Sched.Recover(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := internalTasks.RecoverFreeTime(ctx); err != nil {
		a.gwLn.Close()
		db.Close()
		return nil, err
	}
	if err := approvals.Recover(ctx); err != nil {
		a.gwLn.Close()
		db.Close()
		return nil, err
	}
	if err := a.Autonomy.Recover(ctx); err != nil {
		a.gwLn.Close()
		db.Close()
		return nil, err
	}
	return a, nil
}

// proxyCheck 经代理请求 api.anthropic.com，5 秒内收到任何 HTTP 响应就算可达（05 §4.4）。不发送令牌。
func proxyCheck(proxy string) func(context.Context) error {
	u, err := url.Parse(proxy)
	return func(ctx context.Context) error {
		if err != nil {
			return err
		}
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/", nil)
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}
}

func (a *App) onState(s onebot.State, reason string) {
	ctx := context.Background()
	now := time.Now()
	code := core.ReasonCode("CHANNEL_DOWN")
	switch s {
	case onebot.StateConnecting:
		return
	case onebot.StateOnline:
		code = "CHANNEL_ONLINE"
	case onebot.StateAuthFailed:
		code = "CHANNEL_AUTH_FAILED"
	case onebot.StateWrongAccount:
		code = "CHANNEL_WRONG_ACCOUNT"
	case onebot.StateAccountOffline:
		code = "CHANNEL_ACCOUNT_OFFLINE"
	}
	err := a.DB.Write(ctx, func(tx *store.Tx) error {
		if err := tx.SetChannelState(ctx, string(s), now, reason, s == onebot.StateOnline); err != nil {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{Module: "01", SubjectType: "channel", SubjectID: "onebot", Outcome: string(s), Reason: code,
			Detail: map[string]any{"reason": reason}})
	})
	if err != nil {
		a.log.Error("记录通道状态失败", "err", err)
	}
	a.log.Info("通道状态", "module", "01", "state", s, "reason", reason)
	switch s {
	case onebot.StateOnline:
		a.downSince.Store(0)
		for _, k := range []string{"channel_auth_failed", "channel_wrong_account", "channel_account_offline", "channel_down"} {
			a.Alerter.Resolve(ctx, k)
		}
	case onebot.StateAuthFailed, onebot.StateWrongAccount, onebot.StateAccountOffline:
		a.Alerter.Open(ctx, "channel_"+string(s), "channel_"+string(s), "urgent", map[string]any{"reason_code": string(code)})
	case onebot.StateDisconnected:
		a.downSince.CompareAndSwap(0, now.UnixMilli())
	}
}

// Run 启动各循环并处理事件，直到 ctx 取消。
// 停止时的等待上限（03 §9.1、06 §8）。compose 的 stop_grace_period 要比两者之和长。
const (
	stopWork    = 40 * time.Second // 唤醒、调度、发送、回放的收尾
	stopChannel = 5 * time.Second  // 之后关闭通道和网关
)

// Run 运行到 ctx 取消，并在返回之前完成有界的收尾（评审 C-06）：
//   - 工作层（唤醒、调度、发送的新工作、回放、维护接口等）随 ctx 停止，Run 等它们返回；
//   - 通道、事件处理和工具网关在收尾层，工作层结束之后才停：在途发送的响应和回声还能收到并写入。
//
// Run 返回后才能 Close 数据库。
func (a *App) Run(ctx context.Context) {
	late, stopLate := context.WithCancel(context.WithoutCancel(ctx))
	defer stopLate()
	var work, tail sync.WaitGroup
	start := func(wg *sync.WaitGroup, f func()) {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	waitOpsWork := a.Ops.StartWork(ctx)
	// 收尾层
	start(&tail, func() { a.Client.Run(late) })
	start(&tail, func() {
		if err := a.Gateway.Serve(late, a.gwLn); err != nil {
			a.log.Error("工具网关停止", "err", err)
		}
	})
	start(&tail, func() {
		for {
			select {
			case <-late.Done():
				return
			case ev := <-a.Client.Events():
				a.Ingest.Handle(late, ev)
			}
		}
	})
	// 工作层
	start(&work, func() { a.Sender.Run(ctx) })
	start(&work, func() { a.Status.Run(ctx, a.Cfg.Ops.StatusInterval.Duration) })
	start(&work, func() { a.Ingest.RunResync(ctx, 10*time.Second) })
	start(&work, func() {
		if err := a.Ops.ServeCtl(ctx, a.Paths.Sock, a.Status); err != nil {
			a.log.Error("本机控制接口启动失败", "err", err)
		}
	})
	start(&work, func() { a.watchDown(ctx) })
	start(&work, func() { a.Wake.Run(ctx) })
	start(&work, func() { a.Sched.Run(ctx) })
	start(&work, func() { a.Wake.BrainStates().RunRecovery(ctx, a.recoveryChecks()) })
	start(&work, func() { a.Router.Rescan(ctx) })
	start(&work, waitOpsWork)
	start(&work, func() { a.Media.Run(ctx) })
	<-ctx.Done()
	if !waitTimeout(&work, func() { a.Replay.Wait() }, stopWork) {
		a.log.Warn("停止时有工作没有在时限内结束，启动恢复会处理", "limit", stopWork)
	}
	stopLate()
	if !waitTimeout(&tail, nil, stopChannel) {
		a.log.Warn("停止时通道没有在时限内关闭", "limit", stopChannel)
	}
}

// recoveryChecks 是大脑状态的恢复检查（05 §6.3）。
func (a *App) recoveryChecks() wake.RecoveryChecks {
	return wake.RecoveryChecks{
		Gateway:        a.Gateway.SelfCheck,
		ActiveProvider: func() string { return a.Runtime.Snapshot().Provider },
		ExtraProviders: func() []string {
			return a.Runtime.Snapshot().RoleProviders()
		},
		ProxyFor: func(ctx context.Context, p string) error {
			snap, release := a.Runtime.Acquire(p)
			defer release()
			if d := snap.Driver(p); d != nil {
				return d.CheckHealth(ctx)
			}
			return errors.New("驱动未注册")
		},
	}
}

// waitTimeout 等 wg 和 extra 都结束，最多 d。超时返回 false。
func waitTimeout(wg *sync.WaitGroup, extra func(), d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		if extra != nil {
			extra()
		}
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// watchDown：断开超过 5 分钟告警（01 §2.3）。
func (a *App) watchDown(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			since := a.downSince.Load()
			if since != 0 && time.Since(time.UnixMilli(since)) > a.Cfg.OneBot.DownAlertAfter.Duration && a.Client.State() == onebot.StateDisconnected {
				a.Alerter.Open(ctx, "channel_down", "channel_down", "normal", nil)
			}
		}
	}
}

// Close 释放驱动资源并关闭数据库。
func (a *App) Close() error {
	var errs []error
	if a.Router != nil {
		a.Router.Stop()
	}
	if a.Reg != nil {
		if err := a.Reg.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if a.DB != nil {
		if err := a.DB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
