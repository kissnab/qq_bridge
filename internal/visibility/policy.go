package visibility

import (
	"maps"
	"slices"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

type DisclosureLevel string

const (
	DisclosureDefault       DisclosureLevel = ""               // 未标注，保守等同 chat_local
	DisclosureStrictPrivate DisclosureLevel = "strict_private" // 最高优先级硬锁原会话
	DisclosureChatLocal     DisclosureLevel = "chat_local"     // 仅原会话，按原可见性规则
	DisclosureSharedOpen    DisclosureLevel = "shared_open"    // 非敏感共同记忆，按熟悉度与群上限分级放行
)

type FamiliarityLevel string

const (
	FamiliarityL1 FamiliarityLevel = "L1" // 初识（默认）
	FamiliarityL2 FamiliarityLevel = "L2" // 认识（所有群默认披露上限）
	FamiliarityL3 FamiliarityLevel = "L3" // 常聊熟人（仅明确配置的熟人群开放上限）
)

// MemoryDisclosureRule 描述对某条记忆（按 ver_id 精确优先，其次 mem_id）的披露标注。
type MemoryDisclosureRule struct {
	Disclosure         DisclosureLevel `json:"disclosure"`
	SharedContent      string          `json:"shared_content,omitempty"`       // 跨群注入用的独立精简脱敏文案；为空时禁止跨群放行
	ApprovedByProvider bool            `json:"approved_by_provider,omitempty"` // 私聊来源跨群必须为 true
}

// Policy 是热配置与实验覆盖策略快照（供生产安全边界与 2×2 实验共用）。
type Policy struct {
	EnableFamiliarityHints bool                                `json:"enable_familiarity_hints"`
	EnableCrossChatShared  bool                                `json:"enable_cross_chat_shared"`
	ByVersion              map[string]MemoryDisclosureRule     `json:"by_version,omitempty"` // key = ver_id（优先；更新后新 ver_id 若未标注，不得继承旧版本 shared_open）
	ByMemory               map[string]MemoryDisclosureRule     `json:"by_memory,omitempty"`  // key = mem_id（兜底；仅用于 strict_private 或未按版本区分的测试；严禁覆盖明确标注的新版本）
	PersonFamiliarity      map[core.PersonKey]FamiliarityLevel `json:"person_familiarity,omitempty"`
	ChatMaxLevel           map[core.ChatKey]FamiliarityLevel   `json:"chat_max_level,omitempty"`
}

// DisclosurePolicy 每次构建独立快照，锁定人员只取维护者基线，缺省 L1。
func DisclosurePolicy(cfg config.MemoryDisclosureConfig, states []store.PersonFamiliarityState) *Policy {
	p := &Policy{
		EnableFamiliarityHints: cfg.FamiliarityHintsEnabled,
		EnableCrossChatShared:  cfg.CrossChatSharedEnabled,
		PersonFamiliarity:      make(map[core.PersonKey]FamiliarityLevel),
		ChatMaxLevel:           make(map[core.ChatKey]FamiliarityLevel),
	}
	for key, level := range cfg.ChatMaxLevel {
		p.ChatMaxLevel[core.ChatKey(key)] = FamiliarityLevel(level)
	}
	for key, level := range cfg.PersonFamiliarity {
		p.PersonFamiliarity[core.PersonKey(key)] = FamiliarityLevel(level)
	}
	for _, state := range states {
		p.PersonFamiliarity[state.Person] = FamiliarityLevel(state.Level)
	}
	for _, key := range cfg.LockedPeople {
		p.PersonFamiliarity[core.PersonKey(key)] = normalizeLevel(FamiliarityLevel(cfg.PersonFamiliarity[key]))
	}
	return p
}

// Clone 用于发布与调用方配置互不共享 map 的只读快照。
func (p *Policy) Clone() *Policy {
	if p == nil {
		return nil
	}
	next := *p
	next.ByVersion = maps.Clone(p.ByVersion)
	next.ByMemory = maps.Clone(p.ByMemory)
	next.PersonFamiliarity = maps.Clone(p.PersonFamiliarity)
	next.ChatMaxLevel = maps.Clone(p.ChatMaxLevel)
	return &next
}

func (p *Policy) RuleFor(memID, verID string) (MemoryDisclosureRule, bool) {
	if p == nil {
		return MemoryDisclosureRule{}, false
	}
	m, ok := p.ByMemory[memID]
	if m.Disclosure == DisclosureStrictPrivate {
		return m, true
	}
	if v, found := p.ByVersion[verID]; verID != "" && found {
		return v, true
	}
	// 版本 ID 不编码所属记忆。混用两种配置时不能证明旧版本归属，禁止宽松兜底。
	if m.Disclosure == DisclosureSharedOpen && len(p.ByVersion) != 0 {
		return MemoryDisclosureRule{}, false
	}
	return m, ok
}

func (p *Policy) IsStrictPrivate(memID, verID string) bool {
	r, _ := p.RuleFor(memID, verID)
	return r.Disclosure == DisclosureStrictPrivate
}

// 持久化硬锁和策略硬锁均不可被宽松规则覆盖。RuleFor 支持 nil 接收者。
func effectiveRule(mem MemoryView, p *Policy) MemoryDisclosureRule {
	rule, ok := p.RuleFor(mem.MemID, mem.VerID)
	if mem.DisclosureLevel == DisclosureStrictPrivate || rule.Disclosure == DisclosureStrictPrivate {
		return MemoryDisclosureRule{Disclosure: DisclosureStrictPrivate}
	}
	if ok {
		return rule
	}
	return MemoryDisclosureRule{
		Disclosure:         mem.DisclosureLevel,
		SharedContent:      mem.SharedContent,
		ApprovedByProvider: mem.ApprovedByProvider,
	}
}

func FamiliarityRank(l FamiliarityLevel) int {
	switch l {
	case FamiliarityL3:
		return 3
	case FamiliarityL2:
		return 2
	default:
		return 1
	}
}

func normalizeLevel(l FamiliarityLevel) FamiliarityLevel {
	if FamiliarityRank(l) == 1 {
		return FamiliarityL1
	}
	return l
}

func (p *Policy) PersonLevel(person core.PersonKey) FamiliarityLevel {
	if p == nil {
		return FamiliarityL1
	}
	return normalizeLevel(p.PersonFamiliarity[person])
}

func (p *Policy) ChatCap(chat core.ChatKey) FamiliarityLevel {
	typ, _, err := core.ParseChat(chat)
	if err != nil {
		return FamiliarityL1
	}
	if typ == core.ChatPrivate {
		return FamiliarityL3
	}
	if p != nil {
		if l, ok := p.ChatMaxLevel[chat]; ok {
			return normalizeLevel(l)
		}
	}
	return FamiliarityL2
}

func (p *Policy) EffectiveLevel(person core.PersonKey, chat core.ChatKey) FamiliarityLevel {
	l, cap := p.PersonLevel(person), p.ChatCap(chat)
	if FamiliarityRank(l) > FamiliarityRank(cap) {
		return cap
	}
	return l
}

func ResolveTargetSpeakers(chat core.ChatKey, msgs []store.Message, triggers []int64) ([]core.PersonKey, int) {
	seen := make(map[core.PersonKey]bool)
	var only core.PersonKey
	var targets []core.PersonKey
	for _, m := range msgs {
		if m.FromSelf || !m.RecalledAt.IsZero() || m.Sender == "" {
			continue
		}
		only = m.Sender
		seen[only] = true
		if slices.Contains(triggers, m.Seq) && !slices.Contains(targets, only) {
			targets = append(targets, only)
		}
	}
	typ, id, err := core.ParseChat(chat)
	if err != nil {
		return nil, len(seen)
	}
	if typ == core.ChatPrivate {
		return []core.PersonKey{core.QQPerson(id)}, len(seen)
	}
	if len(triggers) == 0 && len(seen) == 1 {
		targets = []core.PersonKey{only}
	}
	return targets, len(seen)
}

func (a Audience) EffectiveSpeakerCount() int {
	if a.SpeakerCount > 0 {
		return a.SpeakerCount
	}
	return len(a.SpeakerTexts)
}

func (a Audience) EffectiveTargetSpeakers() []core.PersonKey {
	if typ, id, err := core.ParseChat(a.Chat); err == nil && typ == core.ChatPrivate {
		return []core.PersonKey{core.QQPerson(id)}
	}
	if len(a.TargetSpeakers) == 0 && a.EffectiveSpeakerCount() == 1 && len(a.SpeakerTexts) == 1 {
		for k := range a.SpeakerTexts {
			return []core.PersonKey{k}
		}
	}
	return a.TargetSpeakers
}
