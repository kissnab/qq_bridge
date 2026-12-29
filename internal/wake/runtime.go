package wake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// RuntimeSnapshot 是某次准入/尝试锁定的大脑驱动与模型快照。
type RuntimeSnapshot struct {
	Publication *PublishResult `json:"publication,omitempty"`
	set *driverSet
	release func()
	stateVer int64
	ProviderRev int64
	ResolvedRoles config.ResolvedRoles `json:"resolved_roles,omitempty"`
	Provider     string
	Gen          int64
	ModelChat    string
	ModelChatLow string
	ModelDigest  string
	ModelCheck   string
	UpdatedBy    string
}

// ModelOverrides 用于热切换或热改模型时覆盖配置。
type ModelOverrides struct {
	Chat    string
	ChatLow string
	Digest  string
	Check   string
}

// RuntimeStore 管理持久化的大脑运行时状态（brain_runtime），支持安全热切换。
type RuntimeStore struct {
	modelErrors map[modelKey]string
	states *BrainStates
	publishMu sync.Mutex
	pending *RuntimeSnapshot
	pair config.Pair
	bootSecrets config.Secrets
	factory DriverFactory
	results map[string]PublishResult
	last PublishResult
	db     *store.DB
	cfg    config.Config
	reg    *brain.Registry
	ledger *usage.Ledger
	clock  core.Clock
	log    *slog.Logger

	mu             sync.RWMutex
	snap           RuntimeSnapshot
	onSwitch       func(from, to RuntimeSnapshot)
	onClearDigest  func(provider, model string)
	allowProdCheck bool
}

// NewRuntimeStore 创建运行时配置管理。
func NewRuntimeStore(db *store.DB, cfg config.Config, reg *brain.Registry, ledger *usage.Ledger, clock core.Clock, log *slog.Logger) *RuntimeStore {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	prov := normalizeProvider(cfg.Brain.Provider)
	prof, ok := cfg.BrainProfileFor(prov)
	if !ok {
		prof, _ = cfg.BrainProfileFor("claude")
	}
	r := &RuntimeStore{
		modelErrors: make(map[modelKey]string),
		db: db, results: make(map[string]PublishResult),
		cfg:    cfg,
		reg:    reg,
		ledger: ledger,
		clock:  clock,
		log:    log.With("module", "05", "part", "runtime"),
		snap: RuntimeSnapshot{
			Provider:     prof.Provider,
			Gen:          1,
			ModelChat:    prof.ModelChat,
			ModelChatLow: prof.ModelChatLow,
			ModelDigest:  prof.ModelDigest,
			ModelCheck:   prof.ModelCheck,
		},
		allowProdCheck: true,
	}
	r.states = &BrainStates{db: db, clock: clock, rt: r, ledger: ledger}
	return r
}

func normalizeProvider(p string) string {
	switch p {
	case "", "claude":
		return "claude"
	case "agy", "antigravity":
		return "antigravity"
	default:
		return p
	}
}

// SetHooks 设置切换成功和清理概要禁用标记的回调。
func (r *RuntimeStore) SetHooks(onSwitch func(from, to RuntimeSnapshot), onClearDigest func(provider, model string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSwitch = onSwitch
	r.onClearDigest = onClearDigest
}

// LegacyOverride 保留运行行的五列原值，独立概要覆盖由配置解析器处理。
func (s RuntimeSnapshot) LegacyOverride() config.LegacyRuntimeOverride {
	return config.LegacyRuntimeOverride{
		Provider: s.Provider, ModelChat: s.ModelChat, ModelChatLow: s.ModelChatLow,
		ModelDigest: s.ModelDigest, ModelCheck: s.ModelCheck,
	}
}

// HasLegacyOverride 报告当前运行态是否存在偏离配置文件的临时切脑覆盖（如旧 brain use/model 写入）。
func (s RuntimeSnapshot) HasLegacyOverride() bool {
	cfg := s.Config()
	if cfg.Brain.Roles.IsExplicit() {
		roles, err := cfg.ResolveRoles(nil)
		if err != nil {
			return false
		}
		chat := roles["chat"]
		return s.Provider != "" && (s.Provider != chat.Provider || s.ModelChat != chat.Model)
	}
	switch s.UpdatedBy {
	case "", "init", "init:roles", "reload":
		return false
	}
	prof, ok := cfg.BrainProfileFor(cfg.Brain.Provider)
	if !ok {
		return s.Provider != ""
	}
	disk := config.LegacyRuntimeOverride{
		Provider:     prof.Provider,
		ModelChat:    prof.ModelChat,
		ModelChatLow: prof.ModelChatLow,
		ModelDigest:  prof.ModelDigest,
		ModelCheck:   prof.ModelCheck,
	}
	return s.LegacyOverride() != disk
}

// 同一运行行只有一个 provider。跨厂目标仅展示，不能将它的模型名传给主聊驱动。
func chatProjection(roles config.ResolvedRoles) RuntimeSnapshot {
	chat := roles["chat"]
	local := func(name string) string {
		if v := roles[name]; v.Provider == chat.Provider {
			return v.Model
		}
		return chat.Model
	}
	return RuntimeSnapshot{
		Gen: 1, Provider: chat.Provider, ModelChat: chat.Model,
		ModelChatLow: local("chat_low"), ModelDigest: local("digest"), ModelCheck: local("healthcheck"),
	}
}

// 每次分配独立视图，调用方修改 map 或警告切片不会影响调度快照。
func (r *RuntimeStore) withRoles(s RuntimeSnapshot) RuntimeSnapshot {
	cfg := s.Config()
	if cfg.Brain.Roles.IsExplicit() {
		cfg.Brain.Roles.Chat = config.RoleTarget{Provider: s.Provider, Model: s.ModelChat}
	}
	row := s.LegacyOverride()
	s.ResolvedRoles, _ = cfg.ResolveRoles(&row)
	s.ProviderRev = s.Revision(s.Provider)
	for name, role := range s.ResolvedRoles {
		if role.Disabled() {
			continue
		}
		role.ProviderRev = s.Revision(role.Provider)
		s.ResolvedRoles[name] = role
	}
	return s
}

// Init 从数据库加载 brain_runtime；不存在时按 config.toml 写入初始行。
func (r *RuntimeStore) Init(ctx context.Context) error {
	var loaded, disk RuntimeSnapshot
	explicit := r.cfg.Brain.Roles.IsExplicit()
	if explicit {
		roles, err := r.cfg.ResolveRoles(nil)
		if err != nil {
			return err
		}
		disk = chatProjection(roles)
	}
	err := r.db.Write(ctx, func(tx *store.Tx) error {
		cur, ok, err := store.Get[store.BrainRuntime](ctx, tx, "id = 1")
		if err != nil {
			return err
		}
		if !ok {
			r.mu.RLock()
			initSnap := r.snap
			r.mu.RUnlock()
			if explicit {
				initSnap = disk
			}
			row := store.BrainRuntime{
				ID:           1,
				Provider:     initSnap.Provider,
				Gen:          1,
				ModelChat:    initSnap.ModelChat,
				ModelChatLow: initSnap.ModelChatLow,
				ModelDigest:  initSnap.ModelDigest,
				ModelCheck:   initSnap.ModelCheck,
				UpdatedBy:    "init",
				UpdatedAt:    r.clock.Now(),
			}
			if err := store.Insert(ctx, tx, &row); err != nil {
				return err
			}
			initSnap.UpdatedBy = row.UpdatedBy
			loaded = initSnap
			return nil
		}
		loaded = snapshotFromRow(cur)
		if explicit && (cur.Provider != disk.Provider || loaded.LegacyOverride() != disk.LegacyOverride()) {
			disk.Gen = cur.Gen + 1
			disk.UpdatedBy = "init:roles"
			loaded = disk
			_, err := store.Update[store.BrainRuntime](ctx, tx, map[string]any{
				"provider": disk.Provider, "gen": disk.Gen, "model_chat": disk.ModelChat,
				"model_chat_low": disk.ModelChatLow, "model_digest": disk.ModelDigest,
				"model_check": disk.ModelCheck, "updated_by": "init:roles", "updated_at": store.Ms(r.clock.Now()),
			}, "id = 1")
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	v := &driverSet{cfg: r.cfg, sec: r.bootSecrets, drivers: map[string]*connection{}, revisions: map[string]int64{}, order: r.reg.Names()}
	for _, d := range r.reg.List() {
		fp, err := fingerprint(r.cfg, r.bootSecrets, d.Name())
		if err != nil {
			return err
		}
		v.add(d.Name(), fp, d)
		v.revisions[d.Name()] = loaded.Gen
	}
	loaded.set = v
	r.mu.Lock()
	r.snap = loaded
	r.last.Gen = loaded.Gen
	if r.last.OpID != "" {
		r.results[r.last.OpID] = r.last
	}
	r.mu.Unlock()
	return nil
}

func snapshotFromRow(cur store.BrainRuntime) RuntimeSnapshot {
	return RuntimeSnapshot{
		Provider:     normalizeProvider(cur.Provider),
		Gen:          cur.Gen,
		ModelChat:    cur.ModelChat,
		ModelChatLow: cur.ModelChatLow,
		ModelDigest:  cur.ModelDigest,
		ModelCheck:   cur.ModelCheck,
		UpdatedBy:    cur.UpdatedBy,
	}
}

// Snapshot 返回当前内存中的运行时快照（仅用于状态展示；调度准入请使用 SnapshotTx）。
func (r *RuntimeStore) Snapshot() RuntimeSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.withRoles(r.snap)
}

// SnapshotTx 在调用方的写事务内读取当前运行时快照（数据库事务为唯一准源）。
func (r *RuntimeStore) SnapshotTx(ctx context.Context, tx *store.Tx) (RuntimeSnapshot, error) {
	if tx != nil {
		cur, ok, err := store.Get[store.BrainRuntime](ctx, tx, "id = 1")
		if err != nil {
			return RuntimeSnapshot{}, err
		}
		if ok {
			r.mu.RLock()
			defer r.mu.RUnlock()
			if cur.Gen == r.snap.Gen {
				return r.withRoles(r.snap), nil
			}
			if r.pending != nil && r.pending.Gen == cur.Gen {
				return r.withRoles(*r.pending), nil
			}
			return RuntimeSnapshot{}, errors.New("大脑运行版本不匹配")
		}
	}
	if tx != nil {
		return RuntimeSnapshot{}, errors.New("缺少大脑运行记录")
	}
	return r.Snapshot(), nil
}

// Capabilities 返回指定驱动的能力；未接入注册表（单测）时按全能力默认值。
func (r *RuntimeStore) Capabilities(provider string) brain.Capabilities {
	if r != nil && r.reg != nil {
		r.mu.RLock()
		defer r.mu.RUnlock()
		if r.snap.set != nil {
			return r.snap.Capabilities(normalizeProvider(provider))
		}
		if d, ok := r.reg.Get(provider); ok {
			return d.Capabilities()
		}
	}
	return defaultCapabilities()
}

func defaultCapabilities() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          true,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: true,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: true,
	}
}

// DigestTarget 是解析后的有效积压概要目标（R2-c 单一准源）。
type DigestTarget struct {
	ProviderRev int64
	Identity string `json:"-"`
	AllowProd bool
	Driver brain.Driver `json:"-"`
	Provider    string
	Model       string
	Independent bool
}

// ResolveDigestTarget 统一解析当前有效积压概要驱动与模型，由概要执行、缓存指纹与状态页共同调用。
func ResolveDigestTarget(snap RuntimeSnapshot, cfg config.Config, ownerProvider ...string) DigestTarget {
	if snap.set != nil {
		cfg = snap.Config()
	}
	activeProv := normalizeProvider(snap.Provider)
	prov := activeProv
	if cfg.Brain.DigestProvider != "" {
		prov = normalizeProvider(cfg.Brain.DigestProvider)
	}
	ind := prov != activeProv

	var model string
	switch {
	case cfg.Brain.DigestModel != "":
		model = cfg.Brain.DigestModel
	case !ind:
		model = snap.ModelDigest
	default:
		if prof, ok := cfg.BrainProfileFor(prov); ok {
			model = prof.ModelDigest
			if model == "" {
				model = prof.ModelChat
			}
		}
	}
	if cfg.Brain.Roles.IsExplicit() {
		roles := snap.ResolvedRoles
		if roles == nil {
			roles, _ = cfg.ResolveRoles(nil)
		}
		prov, model = roles["digest"].Provider, roles["digest"].Model
		if snap.Provider == "" {
			activeProv = roles["chat"].Provider
		}
	}
	if len(ownerProvider) > 0 && ownerProvider[0] != "" {
		activeProv = normalizeProvider(ownerProvider[0])
	}
	return DigestTarget{
		AllowProd: snap.Allows(prov), ProviderRev: snap.Revision(prov), Identity: snap.identity(prov), Driver: snap.Driver(prov),
		Provider:    prov,
		Model:       model,
		Independent: prov != activeProv,
	}
}

// Driver 返回注册表中的指定驱动。
func (r *RuntimeStore) Driver(provider string) (brain.Driver, bool) {
	if r == nil || r.reg == nil {
		return nil, false
	}
	return r.reg.Get(provider)
}

// ListDrivers 按注册顺序返回全部驱动名。
func (r *RuntimeStore) ListDrivers() []string {
	if r == nil || r.reg == nil {
		return nil
	}
	return r.reg.Names()
}

// Config 返回当前发布的只读配置。
func (r *RuntimeStore) Config() config.Config {
	if r == nil {
		return config.Config{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.snap.set != nil {
		return r.snap.Config()
	}
	return r.cfg
}

// AllowProd 返回指定驱动是否获准用于生产聊天与生产概要（API-02 / R3）。
func (r *RuntimeStore) AllowProd(provider string) bool {
	if r == nil {
		return true
	}
	if !r.allowProdCheck {
		return true
	}
	prof, ok := r.Config().BrainProfileFor(normalizeProvider(provider))
	return ok && prof.AllowProd
}

// Switch 热切换活动大脑驱动或模型。
func (r *RuntimeStore) Switch(ctx context.Context, target string, overrides ModelOverrides, force bool, by string) (RuntimeSnapshot, error) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	return r.change(ctx, target, overrides, force, by, "")
}

func (r *RuntimeStore) publish(ctx context.Context, v *driverSet, target string, overrides ModelOverrides, force bool, by, opID string) (RuntimeSnapshot, error) {
	target = normalizeProvider(target)
	cfg := v.cfg
	prof, ok := cfg.BrainProfileFor(target)
	if !ok {
		return RuntimeSnapshot{}, fmt.Errorf("不支持的驱动：%s", target)
	}
	if r.allowProdCheck && !prof.AllowProd {
		return RuntimeSnapshot{}, fmt.Errorf("驱动 %s 未开启 allow_prod，暂不能用于正式聊天", target)
	}
	var drv brain.Driver
	if r.reg != nil {
		drv = (RuntimeSnapshot{set: v}).Driver(target)
		if drv == nil {
			return RuntimeSnapshot{}, fmt.Errorf("驱动 %s 未注册", target)
		}
		if err := drv.ReadyCheck(); err != nil {
			return RuntimeSnapshot{}, fmt.Errorf("驱动 %s 未就绪：%w", target, err)
		}
		if !force {
			if err := drv.CheckHealth(ctx); err != nil {
				return RuntimeSnapshot{}, fmt.Errorf("驱动 %s 健康检查失败（可加 --force 跳过）：%w", target, err)
			}
		}
	}

	prev := r.Snapshot()
	var clearedModels []string
	next := RuntimeSnapshot{
		Provider:     target,
		Gen:          prev.Gen + 1,
		ModelChat:    prof.ModelChat,
		ModelChatLow: prof.ModelChatLow,
		ModelDigest:  prof.ModelDigest,
		ModelCheck:   prof.ModelCheck,
	}
	if target == prev.Provider && by != "reload" {
		next.ModelChat = prev.ModelChat
		next.ModelChatLow = prev.ModelChatLow
		next.ModelDigest = prev.ModelDigest
		next.ModelCheck = prev.ModelCheck
	}
	if overrides.Chat != "" {
		next.ModelChat = overrides.Chat
	}
	if overrides.ChatLow != "" {
		next.ModelChatLow = overrides.ChatLow
	}
	if overrides.Digest != "" {
		next.ModelDigest = overrides.Digest
	}
	if overrides.Check != "" {
		next.ModelCheck = overrides.Check
	}
	if next.ModelChat == "" {
		return RuntimeSnapshot{}, errors.New("model_chat 不能为空")
	}

	if cfg.Brain.Roles.IsExplicit() {
		if overrides.ChatLow != "" || overrides.Check != "" || overrides.Digest != "" {
			return RuntimeSnapshot{}, errors.New("显式角色模式只支持临时覆盖主聊，请在角色路由中调整其他模型")
		}
		cfg.Brain.Roles.Chat = config.RoleTarget{Provider: target, Model: next.ModelChat}
		roles, err := cfg.ResolveRoles(nil)
		if err != nil {
			return RuntimeSnapshot{}, err
		}
		next = chatProjection(roles)
		next.Gen = prev.Gen + 1
	}
	next.UpdatedBy = by

	next.set = v
	next = r.withRoles(next)
	dt := ResolveDigestTarget(next, cfg)
	if r.reg != nil && r.factory != nil {
		if cfg.Brain.Roles.IsExplicit() {
			for _, role := range next.ResolvedRoles {
				if role.Disabled() {
					continue
				}
				if d := next.Driver(role.Provider); d == nil || d.ReadyCheck() != nil {
					return RuntimeSnapshot{}, fmt.Errorf("角色 %s 驱动未就绪", role.Role)
				}
			}
		}
		if dt.Driver == nil || dt.Driver.ReadyCheck() != nil {
			return RuntimeSnapshot{}, errors.New("概要驱动未就绪")
		}
	}
	var drivers []brain.Driver
	for _, p := range v.order {
		drivers = append(drivers, v.drivers[p].driver)
	}
	r.mu.Lock()
	r.pending = &next
	r.mu.Unlock()
	err := r.db.Write(ctx, func(tx *store.Tx) error {
		curRow, ok, err := store.Get[store.BrainRuntime](ctx, tx, "id = 1")
		if err != nil {
			return err
		}
		if !ok || curRow.Gen != prev.Gen {
			return errGenerationConflict
		}
		names := append([]string{prev.Provider, target}, prev.set.order...)
		names = append(names, v.order...)
		for _, p := range uniqueStrings(names...) {
			ps, found, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", p)
			if err != nil {
				return err
			}
			if found && (ps.ProbeAtt != "" || ps.CheckAtt != "") || prev.Revision(p) != next.Revision(p) && r.states.IsDigestProbing(p) {
				return fmt.Errorf("驱动 %s %w", p, errInFlight)
			}
			if prev.Revision(p) != next.Revision(p) {
				if _, err := store.Delete[store.ProWindow](ctx, tx, "provider = ?", p); err != nil {
					return err
				}
				if found {
					if _, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{
						"state": BrainHealthy, "ver": ps.Ver+1, "since": store.Ms(r.clock.Now()),
						"reason": "", "retry_at": int64(0), "probe_backoff_ms": int64(0),
					}, "provider = ?", p); err != nil {
						return err
					}
				}
			}
		}
		now := r.clock.Now()
		row := store.BrainRuntime{
			ID:           1,
			Provider:     next.Provider,
			Gen:          next.Gen,
			ModelChat:    next.ModelChat,
			ModelChatLow: next.ModelChatLow,
			ModelDigest:  next.ModelDigest,
			ModelCheck:   next.ModelCheck,
			UpdatedBy:    by,
			UpdatedAt:    now,
		}
		n, err := store.Update[store.BrainRuntime](ctx, tx, map[string]any{
				"provider":       row.Provider,
				"gen":            row.Gen,
				"model_chat":     row.ModelChat,
				"model_chat_low": row.ModelChatLow,
				"model_digest":   row.ModelDigest,
				"model_check":    row.ModelCheck,
				"updated_by":     row.UpdatedBy,
				"updated_at":     store.Ms(row.UpdatedAt),
		}, "id = 1 AND gen = ?", prev.Gen)
		if err != nil || n != 1 {
			return errGenerationConflict
		}

		// 确保目标驱动状态行存在；仅在目标驱动为 healthy 且存在有效 rejected 窗口时补为 limited
		ps, found, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", target)
		if err != nil {
			return err
		}
		if !found {
			ps = store.BrainProviderState{Provider: target, State: BrainHealthy, Since: now}
			if err := store.Insert(ctx, tx, &ps); err != nil {
				return err
			}
		}
		if ps.State == BrainHealthy && r.ledger != nil && next.Capabilities(target).SupportsRateLimitWindow {
			if pro, err := r.ledger.ProIn(ctx, tx, target); err == nil && pro.Rejected {
				if _, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{
					"state":    BrainLimited,
					"ver":      ps.Ver + 1,
					"since":    store.Ms(now),
					"reason":   "rate_limited",
					"retry_at": store.Ms(pro.RetryAt),
				}, "provider = ? AND state = ? AND ver = ?", target, BrainHealthy, ps.Ver); err != nil {
					return err
				}
			}
		}

		// 同驱动改模型：保留 auth_failed / limited，仅清理模型相关 config_error 与对应的 digest_disabled
		if target == prev.Provider && (next.ModelChat != prev.ModelChat || next.ModelChatLow != prev.ModelChatLow || next.ModelDigest != prev.ModelDigest || next.ModelCheck != prev.ModelCheck) {
			if next.ModelDigest != prev.ModelDigest {
				clearedModels = append(clearedModels, prev.ModelDigest, next.ModelDigest)
			}
			if ps.State == BrainConfigError && isModelConfigReason(ps.Reason) {
				nextState, nextReason, nextRetry := BrainHealthy, "", int64(0)
				if r.ledger != nil && next.Capabilities(target).SupportsRateLimitWindow {
					if pro, err := r.ledger.ProIn(ctx, tx, target); err == nil && pro.Rejected {
						nextState, nextReason, nextRetry = BrainLimited, "rate_limited", store.Ms(pro.RetryAt)
					}
				}
				if _, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{
					"state":    nextState,
					"ver":      ps.Ver + 1,
					"since":    store.Ms(now),
					"reason":   nextReason,
					"retry_at": nextRetry,
				}, "provider = ? AND state = ? AND ver = ?", target, BrainConfigError, ps.Ver); err != nil {
					return err
				}
			}
		}

		reason := core.ReasonCode("BRAIN_SWITCHED")
		if by == "reload" {
			reason = "BRAIN_RELOADED"
		}
		return tx.InsertDecision(ctx, store.Decision{
			At:          now,
			Module:      "05",
			SubjectType: "brain",
			SubjectID:   "brain",
			Outcome:     next.Provider,
			Reason:      reason,
			Detail:      map[string]any{"from": prev.Provider, "to": next.Provider, "gen": next.Gen, "by": by, "op_id": opID, "model_chat": next.ModelChat},
		})
	})
	r.mu.Lock()
	r.pending = nil
	if err != nil {
		r.mu.Unlock()
		return RuntimeSnapshot{}, fmt.Errorf("%w: %w", errRuntimeWrite, err)
	}
	for key := range r.modelErrors {
		keep := false
		for _, role := range next.ResolvedRoles {
			if role.Disabled() {
				continue
			}
			if key == (modelKey{role.Provider, role.Model, role.ProviderRev}) {
				keep = true
				break
			}
		}
		if !keep {
			delete(r.modelErrors, key)
		}
	}
	r.snap = next
	if r.reg != nil {
		r.reg.Replace(drivers)
	}
	cbSwitch := r.onSwitch
	cbDigest := r.onClearDigest
	r.mu.Unlock()

	prev.set.retireExcept(v)
	if cbDigest != nil {
		old := ResolveDigestTarget(prev, prev.Config())
		if old.ProviderRev != next.Revision(old.Provider) || old.Provider == dt.Provider && old.Model != dt.Model && len(clearedModels) == 0 {
			cbDigest(old.Provider, old.Model)
			cbDigest(dt.Provider, dt.Model)
		}
		oldSummary := ResolveSummaryTarget(prev, prev.Config())
		newSummary := ResolveSummaryTarget(next, next.Config())
		if oldSummary.Model != newSummary.Model || oldSummary.Provider != newSummary.Provider || oldSummary.ProviderRev != newSummary.ProviderRev {
			if oldSummary.Provider != old.Provider || oldSummary.Model != old.Model {
				cbDigest(oldSummary.Provider, oldSummary.Model)
			}
		}
		for _, m := range clearedModels {
			cbDigest(target, m)
		}
	}
	if cbSwitch != nil {
		cbSwitch(prev, next)
	}
	return r.withRoles(next), nil
}

// Reload 从 config.toml 重置当前运行的大脑驱动与模型。
func (r *RuntimeStore) Reload(ctx context.Context, force bool) (RuntimeSnapshot, error) {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	return r.change(ctx, "", ModelOverrides{}, force, "reload", "")
}

func isModelConfigReason(reason string) bool {
	return reason == "config_error" || reason == "model_error"
}

func uniqueStrings(ss ...string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ResolveSummaryTarget 的调用主体是待摘要的会话，可能来自降档连接。
func ResolveSummaryTarget(s RuntimeSnapshot, cfg config.Config, owner ...string) DigestTarget {
	if s.set != nil {
		cfg = s.Config()
	}
	if !cfg.Brain.Roles.IsExplicit() {
		return ResolveDigestTarget(s, cfg, owner...)
	}
	roles := s.ResolvedRoles
	if roles == nil {
		roles, _ = cfg.ResolveRoles(nil)
	}
	p, model := roles["summary"].Provider, roles["summary"].Model
	active := s.Provider
	if active == "" {
		active = roles["chat"].Provider
	}
	if len(owner) > 0 && owner[0] != "" {
		active = normalizeProvider(owner[0])
	}
	return DigestTarget{
		Provider: p, Model: model, Independent: p != active, Driver: s.Driver(p),
		AllowProd: s.Allows(p), ProviderRev: s.Revision(p), Identity: s.identity(p),
	}
}
