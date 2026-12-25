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
	ResolvedRoles config.ResolvedRoles `json:"resolved_roles,omitempty"`
	Provider     string
	Gen          int64
	ModelChat    string
	ModelChatLow string
	ModelDigest  string
	ModelCheck   string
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
	return &RuntimeStore{
		db:     db,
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
	cfg := r.cfg
	if cfg.Brain.Roles.IsExplicit() {
		cfg.Brain.Roles.Chat = config.RoleTarget{Provider: s.Provider, Model: s.ModelChat}
	}
	row := s.LegacyOverride()
	s.ResolvedRoles, _ = cfg.ResolveRoles(&row)
	if cfg.Brain.Roles.IsExplicit() {
		actual := ResolveDigestTarget(s, cfg)
		v := s.ResolvedRoles["digest"]
		if actual.Provider != v.Provider || actual.Model != v.Model {
			v.Warnings = append(v.Warnings, fmt.Sprintf("P1a 概要执行仍使用 %s/%s", actual.Provider, actual.Model))
			if actual.Provider == "antigravity" {
				v.Warnings = append(v.Warnings, "当前执行驱动不支持硬输出上限，不能运行同步概要")
			}
			s.ResolvedRoles["digest"] = v
		}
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
			loaded = initSnap
			return nil
		}
		loaded = snapshotFromRow(cur)
		if explicit && (cur.Provider != disk.Provider || loaded.LegacyOverride() != disk.LegacyOverride()) {
			disk.Gen = cur.Gen + 1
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
	r.mu.Lock()
	r.snap = loaded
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
			return r.withRoles(snapshotFromRow(cur)), nil
		}
	}
	return r.Snapshot(), nil
}

// Capabilities 返回指定驱动的能力；未接入注册表（单测）时按全能力默认值。
func (r *RuntimeStore) Capabilities(provider string) brain.Capabilities {
	if r != nil && r.reg != nil {
		if d, ok := r.reg.Get(provider); ok {
			return d.Capabilities()
		}
	}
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
	Provider    string
	Model       string
	Independent bool // 严格由 Provider != snap.Provider 决定
}

// ResolveDigestTarget 统一解析当前有效积压概要驱动与模型，由概要执行、缓存指纹与状态页共同调用。
func ResolveDigestTarget(snap RuntimeSnapshot, cfg config.Config) DigestTarget {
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
	return DigestTarget{
		Provider:    prov,
		Model:       model,
		Independent: ind,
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

// Config 返回启动加载的静态配置。
func (r *RuntimeStore) Config() config.Config {
	if r == nil {
		return config.Config{}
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
	prof, ok := r.cfg.BrainProfileFor(normalizeProvider(provider))
	return ok && prof.AllowProd
}

// Switch 热切换活动大脑驱动或模型。
func (r *RuntimeStore) Switch(ctx context.Context, target string, overrides ModelOverrides, force bool, by string) (RuntimeSnapshot, error) {
	target = normalizeProvider(target)
	prof, ok := r.cfg.BrainProfileFor(target)
	if !ok {
		return RuntimeSnapshot{}, fmt.Errorf("不支持的驱动：%s", target)
	}
	if r.allowProdCheck && !prof.AllowProd {
		return RuntimeSnapshot{}, fmt.Errorf("驱动 %s 未开启 allow_prod，暂不能用于正式聊天", target)
	}
	var drv brain.Driver
	if r.reg != nil {
		drv, ok = r.reg.Get(target)
		if !ok {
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

	var prev, next RuntimeSnapshot
	var clearedModels []string
	err := r.db.Write(ctx, func(tx *store.Tx) error {
		curRow, ok, err := store.Get[store.BrainRuntime](ctx, tx, "id = 1")
		if err != nil {
			return err
		}
		if !ok {
			r.mu.RLock()
			prev = r.snap
			r.mu.RUnlock()
		} else {
			prev = snapshotFromRow(curRow)
		}
		for _, p := range uniqueStrings(prev.Provider, target) {
			ps, found, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", p)
			if err != nil {
				return err
			}
			if found && (ps.ProbeAtt != "" || ps.CheckAtt != "") {
				return fmt.Errorf("驱动 %s 正在进行探测或检查，请稍后再试", p)
			}
		}

		next = RuntimeSnapshot{
			Provider:     target,
			Gen:          prev.Gen + 1,
			ModelChat:    prof.ModelChat,
			ModelChatLow: prof.ModelChatLow,
			ModelDigest:  prof.ModelDigest,
			ModelCheck:   prof.ModelCheck,
		}
		if target == prev.Provider {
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
			return errors.New("model_chat 不能为空")
		}

		if r.cfg.Brain.Roles.IsExplicit() {
			if overrides.ChatLow != "" || overrides.Check != "" || overrides.Digest != "" {
				return errors.New("显式角色模式只支持临时覆盖主聊，请在角色路由中调整其他模型")
			}
			cfg := r.cfg
			cfg.Brain.Roles.Chat = config.RoleTarget{Provider: target, Model: next.ModelChat}
			roles, err := cfg.ResolveRoles(nil)
			if err != nil {
				return err
			}
			next = chatProjection(roles)
			next.Gen = prev.Gen + 1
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
		if !ok {
			if err := store.Insert(ctx, tx, &row); err != nil {
				return err
			}
		} else {
			if _, err := store.Update[store.BrainRuntime](ctx, tx, map[string]any{
				"provider":       row.Provider,
				"gen":            row.Gen,
				"model_chat":     row.ModelChat,
				"model_chat_low": row.ModelChatLow,
				"model_digest":   row.ModelDigest,
				"model_check":    row.ModelCheck,
				"updated_by":     row.UpdatedBy,
				"updated_at":     store.Ms(row.UpdatedAt),
			}, "id = 1"); err != nil {
				return err
			}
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
		if ps.State == BrainHealthy && r.ledger != nil && r.Capabilities(target).SupportsRateLimitWindow {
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
				if r.ledger != nil && r.Capabilities(target).SupportsRateLimitWindow {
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
			Detail:      map[string]any{"from": prev.Provider, "to": next.Provider, "gen": next.Gen, "by": by, "model_chat": next.ModelChat},
		})
	})
	if err != nil {
		return RuntimeSnapshot{}, err
	}

	r.mu.Lock()
	r.snap = next
	cbSwitch := r.onSwitch
	cbDigest := r.onClearDigest
	r.mu.Unlock()

	if cbDigest != nil {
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
	if chat := r.cfg.Brain.Roles.Chat; r.cfg.Brain.Roles.IsExplicit() {
		return r.Switch(ctx, chat.Provider, ModelOverrides{Chat: chat.Model}, force, "reload")
	}
	prov := normalizeProvider(r.cfg.Brain.Provider)
	prof, ok := r.cfg.BrainProfileFor(prov)
	if !ok {
		return RuntimeSnapshot{}, fmt.Errorf("配置中的驱动 %s 不存在", prov)
	}
	return r.Switch(ctx, prof.Provider, ModelOverrides{
		Chat:    prof.ModelChat,
		ChatLow: prof.ModelChatLow,
		Digest:  prof.ModelDigest,
		Check:   prof.ModelCheck,
	}, force, "reload")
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
