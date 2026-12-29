// Package visibility 实现统一记忆可见性判断引擎（07 §3.2、MR-01、MR-02）。
package visibility

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Audience 表示当前读取/检索记忆的受众与边界上下文（07 §3.2）。
type Audience struct {
	TargetSpeakers []core.PersonKey
	SpeakerCount   int
	Policy         *Policy `json:"-"`
	Plans []store.PlanVersion `json:"-"`
	Attention []store.AttentionState `json:"-"` // reflection_main 冻结的群设置
	PublicVersions map[string]bool // reflection_self 冻结的公开版本
	Chat                   core.ChatKey
	Kind                   string                    // "private" | "group" | "maintainer" | "reflection" | "self"
	SessionID              string                    // 当前会话 ID，用于查询已注入的 session_injections
	SpeakerTexts           map[core.PersonKey]string // MR-01：本批新消息按发送者分组的纯文本（不含他人发言）
	VisibleNewMsgSeqs      []int64                   // MR-02：本次尝试可见的新消息序号集合（由网关/编排传入，用于授权核销/撤回校验）
	Cutoff                 int64                     // 截止消息序号，0 通常表示未指定，冻结复盘时表示无消息
	CutoffTime             time.Time                 // 可选：截止时间（用于判定撤回是否发生在 cutoff 之前）
	CutoffPublishedAt      int64                     // MR-07：截止发布时间戳 UTC ms（正式运行=0；复盘=cutoff_at）
	IncludePrivateForRelay bool                      // 仅 maintainer / reflection 显式检索时可为 true
}

// FrozenReflection 表示已指定业务日截止时间的复盘视图。
func (a Audience) FrozenReflection() bool {
	return a.CutoffPublishedAt > 0 && (a.Kind == "reflection" || a.Kind == "self")
}

// HasMessageCutoff 区分仅按发布时间查询的历史视图和水位恰好为零的复盘。
func (a Audience) HasMessageCutoff() bool {
	return a.Cutoff > 0 || a.FrozenReflection()
}

// MemoryView 是可见性检查所需的记忆视图（统一已发布快照与本批暂存版本）。
type MemoryView struct {
	MemID              string
	VerID              string
	Category           string
	EvidenceKind       string
	Provider           core.PersonKey
	Subjects           []string
	SourceChat         core.ChatKey
	Visibility         string          // "private" | "group" | "public" | "self_only"
	Tier               string
	ExpiresAt          int64
	DisclosureLevel    DisclosureLevel
	SharedContent      string
	ApprovedByProvider bool
	BasisPos           int64
	Title              string
	Content            string
	Tags               []string
	Confidence         float64
}

// MemoryViewFromPublished 从已发布快照构造 MemoryView。
func MemoryViewFromPublished(m store.Memory) MemoryView {
	return MemoryView{
		MemID:              m.MemID,
		VerID:              m.VerID,
		Category:           m.Category,
		EvidenceKind:       m.EvidenceKind,
		Provider:           m.Provider,
		Subjects:           m.Subjects,
		SourceChat:         m.SourceChat,
		Visibility:         m.Visibility,
		Tier:               m.Tier,
		ExpiresAt:          m.ExpiresAt,
		DisclosureLevel:    DisclosureLevel(m.DisclosureLevel),
		SharedContent:      m.SharedContent,
		ApprovedByProvider: m.ApprovedByProvider,
		BasisPos:           m.BasisPos,
		Title:              m.Title,
		Content:            m.Content,
		Tags:               m.Tags,
		Confidence:         m.Confidence,
	}
}

// MemoryViewFromVersion 从记忆版本构造 MemoryView。
func MemoryViewFromVersion(v store.MemoryVersion) MemoryView {
	return MemoryView{
		MemID:              v.MemID,
		VerID:              v.VerID,
		Category:           v.Category,
		EvidenceKind:       v.EvidenceKind,
		Provider:           v.Provider,
		Subjects:           v.Subjects,
		SourceChat:         v.SourceChat,
		Visibility:         v.Visibility,
		Tier:               v.Tier,
		ExpiresAt:          v.ExpiresAt,
		DisclosureLevel:    DisclosureLevel(v.DisclosureLevel),
		SharedContent:      v.SharedContent,
		ApprovedByProvider: v.ApprovedByProvider,
		BasisPos:           v.BasisPos,
		Title:              v.Title,
		Content:            v.Content,
		Tags:               v.Tags,
		Confidence:         v.Confidence,
	}
}

// Embedder 是可选的向量化接口（embedding 未启用时为 nil）。
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	Model() string
}

// Config 是可见性引擎的阈值参数。
type Config struct {
	SpeakerTopicFTSThreshold float64
	SpeakerTopicVecThreshold float64
}

// DefaultConfig 返回 07 §4.2 的默认阈值。
func DefaultConfig() Config {
	return Config{
		SpeakerTopicFTSThreshold: 0.22,
		SpeakerTopicVecThreshold: 0.62,
	}
}

// Result 是可见性检查的结论。
type Result struct {
	DisclosedContent   string
	HideSourceChat     bool
	Allowed            bool
	Annotation         string
	Reason             core.ReasonCode
	IsPrivateInjection bool
	SpeakerFTSScore    float64
	SpeakerVecScore    float64
}

// Checker 执行统一的可见性检查。
type Checker struct {
	policy   atomic.Pointer[Policy]
	cfg      Config
	embedder Embedder
}

// NewChecker 创建可见性检查器。
func NewChecker(cfg Config, embedder Embedder) *Checker {
	if cfg.SpeakerTopicFTSThreshold <= 0 {
		cfg.SpeakerTopicFTSThreshold = 0.22
	}
	if cfg.SpeakerTopicVecThreshold <= 0 {
		cfg.SpeakerTopicVecThreshold = 0.62
	}
	return &Checker{cfg: cfg, embedder: embedder}
}

// Check 逐项检查记忆及其全部底层来源在指定 Audience 下是否可见（07 §3.2）。
func (c *Checker) Check(ctx context.Context, q store.Querier, mem MemoryView, links []store.SourceLink, aud Audience) (Result, error) {
	if aud.Policy == nil {
		aud.Policy = c.policy.Load()
	}
	info, err := inspectSources(ctx, q, mem, links, aud)
	if err != nil {
		return Result{}, err
	}
	if info.locked && aud.Kind != "reflection" && (info.outside || aud.Chat != mem.SourceChat ||
		aud.Kind == "self" || aud.Kind == "maintainer" && aud.IncludePrivateForRelay) {
		return Result{Reason: "VIS_STRICT_PRIVATE"}, nil
	}
	if info.invalid {
		return Result{Reason: "VIS_SOURCE_REVOKED"}, nil
	}
	for _, l := range info.nested {
		if aud.HasMessageCutoff() && l.Position > aud.Cutoff {
			return Result{Reason: "VIS_AFTER_CUTOFF"}, nil
		}
		if ok, err := c.isSourceActive(ctx, q, l, aud); err != nil || !ok {
			return Result{Reason: "VIS_SOURCE_REVOKED"}, err
		}
	}
	// 逐源授权不能放宽全视角生成正文的可见性。
	if mem.Visibility == "reflection_only" && aud.Kind != "reflection" {
		return Result{Reason: "VIS_PRIVATE_OTHER"}, nil
	}
	// 1. 时间边界检查
	if aud.HasMessageCutoff() {
		if mem.BasisPos > aud.Cutoff {
			return Result{Allowed: false, Reason: "VIS_AFTER_CUTOFF"}, nil
		}
		for _, lk := range links {
			if lk.Position > aud.Cutoff {
				return Result{Allowed: false, Reason: "VIS_AFTER_CUTOFF"}, nil
			}
		}
	}

	if aud.Kind == "self" {
		if !aud.PublicVersions[mem.VerID] {
			return Result{Reason: "VIS_PRIVATE_OTHER"}, nil
		}
		ok, err := GloballyVisible(ctx, q, mem, links, aud)
		if err != nil || !ok {
			return Result{Reason: "VIS_PRIVATE_OTHER"}, err
		}
	}

	// 若未传入 links，按记忆自身元信息构造单条来源进行兜底检查
	checkLinks := links
	if len(checkLinks) == 0 {
		checkLinks = []store.SourceLink{{
			OwnerType:  "memory_ver",
			OwnerID:    mem.VerID,
			SourceType: "synthetic",
			SourceRef:  mem.VerID,
			Provider:   mem.Provider,
			SourceChat: mem.SourceChat,
			Visibility: mem.Visibility,
			Position:   mem.BasisPos,
		}}
	}

	// 2. 多来源逐项检查（00 §8.3）：每一个底层来源都必须有效且通过可见性矩阵
	var denied Result
	var annotations []string
	var finalReason core.ReasonCode = "VIS_OK"
	var isPrivateInj bool
	var maxSpkFTS, maxSpkVec float64

	for _, lk := range checkLinks {
		okSrc, err := c.isSourceActive(ctx, q, lk, aud)
		if err != nil {
			return Result{}, err
		}
		if !okSrc {
			return Result{Allowed: false, Reason: "VIS_SOURCE_REVOKED"}, nil
		}
		srcVis := lk.Visibility
		if srcVis == "" {
			srcVis = mem.Visibility
		}
		srcProv := lk.Provider
		if srcProv == "" {
			srcProv = mem.Provider
		}
		srcChat := lk.SourceChat
		if srcChat == "" {
			srcChat = mem.SourceChat
		}
		res, err := c.checkSingleSource(ctx, q, mem, lk.SourceRef, srcVis, srcProv, srcChat, aud)
		if err != nil {
			return Result{}, err
		}
		if !res.Allowed {
			if aud.Policy == nil || !aud.Policy.EnableCrossChatShared ||
				(res.Reason != "VIS_OTHER_GROUP" && res.Reason != "VIS_PRIVATE_OTHER") ||
				(srcVis != "group" && srcVis != "private" && srcVis != "self_only") {
				return res, nil
			}
			denied = res
			continue // 全部来源有效后才允许脱敏
		}
		if res.Annotation != "" && !slices.Contains(annotations, res.Annotation) {
			annotations = append(annotations, res.Annotation)
		}
		if res.IsPrivateInjection {
			isPrivateInj = true
		}
		if res.SpeakerFTSScore > maxSpkFTS {
			maxSpkFTS = res.SpeakerFTSScore
		}
		if res.SpeakerVecScore > maxSpkVec {
			maxSpkVec = res.SpeakerVecScore
		}
		if res.Reason != "VIS_OK" {
			finalReason = res.Reason
		}
	}

	if denied.Reason != "" {
		return shared(ctx, q, mem, aud, info, denied)
	}
	return Result{
		Allowed:            true,
		Annotation:         strings.Join(annotations, "；"),
		Reason:             finalReason,
		IsPrivateInjection: isPrivateInj,
		SpeakerFTSScore:    maxSpkFTS,
		SpeakerVecScore:    maxSpkVec,
	}, nil
}

// isSourceActive 检查底层来源是否未被撤回或撤销。
func (c *Checker) isSourceActive(ctx context.Context, q store.Querier, lk store.SourceLink, aud Audience) (bool, error) {
	switch lk.SourceType {
	case "message":
		seqStr := strings.TrimPrefix(strings.TrimSpace(lk.SourceRef), "m")
		seq, err := strconv.ParseInt(seqStr, 10, 64)
		if err != nil || seq <= 0 {
			return false, nil
		}
		if aud.Policy != nil && aud.HasMessageCutoff() && seq > aud.Cutoff {
			return false, nil
		}
		m, ok, err := store.Get[store.Message](ctx, q, "msg_seq = ?", seq)
		if err != nil || !ok {
			return false, err
		}
		if !m.RecalledAt.IsZero() {
			// 回放历史截止点：若撤回发生在截止时间之后，当时尚未撤回
			if aud.Cutoff > 0 && !aud.CutoffTime.IsZero() && m.RecalledAt.After(aud.CutoffTime) {
				return true, nil
			}
			return false, nil
		}
		return true, nil
	case "memory_ver":
		mv, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id = ?", lk.SourceRef)
		if err != nil || !ok {
			return false, err
		}
		if mv.Op == "delete" {
			return false, nil
		}
		// 若该源记忆实体当前已被撤销删除（考虑 CutoffPublishedAt）
		if aud.CutoffPublishedAt > 0 {
			pubs, err := store.List[store.EntityPublish](ctx, q, "published_at DESC, pub_seq DESC", 1,
				"entity_type = ? AND entity_id = ? AND published_at < ?", "memory", mv.MemID, aud.CutoffPublishedAt)
			if err != nil {
				return false, err
			}
			if len(pubs) > 0 && pubs[0].Op == "delete" {
				return false, nil
			}
		} else {
			head, ok, err := store.Get[store.EntityHead](ctx, q, "entity_type = ? AND entity_id = ?", "memory", mv.MemID)
			if err != nil {
				return false, err
			}
			if ok && head.Deleted {
				return false, nil
			}
		}
		return true, nil
	default:
		return true, nil
	}
}

func (c *Checker) checkSingleSource(ctx context.Context, q store.Querier, mem MemoryView, sourceRef, srcVis string, srcProv core.PersonKey, srcChat core.ChatKey, aud Audience) (Result, error) {
	// reflection / self 全量可见（仍受前面的时间边界与撤回检查约束）
	if aud.Kind == "reflection" || aud.Kind == "self" {
		return Result{Allowed: true, Reason: "VIS_OK"}, nil
	}

	switch srcVis {
	case "public":
		return Result{Allowed: true, Reason: "VIS_OK"}, nil

	case "group":
		switch aud.Kind {
		case "maintainer":
			return Result{
				Allowed:    true,
				Annotation: fmt.Sprintf("来自群 %s", srcChat),
				Reason:     "VIS_MAINTAINER_RELAY",
			}, nil
		case "group":
			if aud.Chat == srcChat {
				return Result{Allowed: true, Reason: "VIS_OK"}, nil
			}
			granted, err := HasActiveGrant(ctx, q, mem.MemID, mem.VerID, sourceRef, aud.Chat, aud.Cutoff, aud.CutoffTime)
			if err != nil {
				return Result{}, err
			}
			if granted {
				return Result{Allowed: true, Reason: "VIS_GRANTED"}, nil
			}
			return Result{Allowed: false, Reason: "VIS_OTHER_GROUP"}, nil
		case "private":
			granted, err := HasActiveGrant(ctx, q, mem.MemID, mem.VerID, sourceRef, aud.Chat, aud.Cutoff, aud.CutoffTime)
			if err != nil {
				return Result{}, err
			}
			if granted {
				return Result{Allowed: true, Reason: "VIS_GRANTED"}, nil
			}
			return Result{Allowed: false, Reason: "VIS_OTHER_GROUP"}, nil
		default:
			return Result{Allowed: false, Reason: "VIS_OTHER_GROUP"}, nil
		}

	case "private":
		switch aud.Kind {
		case "maintainer":
			if aud.IncludePrivateForRelay {
				return Result{
					Allowed:    true,
					Annotation: fmt.Sprintf("来自与 %s 的私聊，自行判断是否转述", srcProv),
					Reason:     "VIS_MAINTAINER_RELAY",
				}, nil
			}
			// 自动上下文召回按普通私聊规则
			return c.checkPrivateInPrivateChat(ctx, q, mem, sourceRef, srcProv, aud)
		case "private":
			return c.checkPrivateInPrivateChat(ctx, q, mem, sourceRef, srcProv, aud)
		case "group":
			// 1. 有效公开授权覆盖该底层来源
			granted, err := HasActiveGrant(ctx, q, mem.MemID, mem.VerID, sourceRef, aud.Chat, aud.Cutoff, aud.CutoffTime)
			if err != nil {
				return Result{}, err
			}
			if granted {
				return Result{Allowed: true, Reason: "VIS_GRANTED"}, nil
			}
			// 2. 已在当前群会话注入过且未引入新来源（MR-02）
			wasInjected, coveredBySession, err := isSourceCoveredBySessionInjection(ctx, q, aud.SessionID, mem.MemID, sourceRef)
			if err != nil {
				return Result{}, err
			}
			if coveredBySession {
				return Result{
					Allowed:    true,
					Annotation: fmt.Sprintf("这是 %s 私下说的，谨慎把握分寸", srcProv),
					Reason:     "VIS_PRIVATE_SESSION_ACTIVE",
				}, nil
			}
			// 3. 首次跨会话注入（MR-01 话题绑定）
			if mem.EvidenceKind == "self_report" || mem.EvidenceKind == "event" {
				if aud.EffectiveSpeakerCount() > 1 && (!slices.Contains(aud.TargetSpeakers, srcProv) ||
					len(mem.Subjects) > 0 && !slices.Contains(mem.Subjects, string(srcProv))) {
					return Result{Reason: "VIS_SPEAKER_AMBIGUOUS"}, nil
				}
				speakerText := ""
				if aud.SpeakerTexts != nil {
					speakerText = aud.SpeakerTexts[srcProv]
				}
				raised, ftsScore, vecScore, err := c.SpeakerRaisedTopic(ctx, q, mem, speakerText)
				if err != nil {
					return Result{}, err
				}
				if raised {
					return Result{
						Allowed:            true,
						Annotation:         fmt.Sprintf("这是 %s 私下说的，谨慎把握分寸", srcProv),
						Reason:             "VIS_PRIVATE_BY_SPEAKER",
						IsPrivateInjection: true,
						SpeakerFTSScore:    ftsScore,
						SpeakerVecScore:    vecScore,
					}, nil
				}
			}
			if wasInjected {
				return Result{Allowed: false, Reason: "VIS_PRIVATE_NEW_SOURCE"}, nil
			}
			return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
		default:
			return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
		}

	case "self_only":
		switch aud.Kind {
		case "maintainer":
			return Result{Allowed: true, Reason: "VIS_SELF_IMPRESSION"}, nil
		case "group":
			if srcChat == aud.Chat {
				return Result{Allowed: true, Reason: "VIS_SELF_IMPRESSION"}, nil
			}
			return Result{Allowed: false, Reason: "VIS_OTHER_GROUP"}, nil
		case "private":
			if srcChat == aud.Chat {
				return Result{Allowed: true, Reason: "VIS_SELF_IMPRESSION"}, nil
			}
			typ, qq, err := core.ParseChat(aud.Chat)
			if err == nil && typ == core.ChatPrivate && mem.Provider == "self" && len(mem.Subjects) == 1 && mem.Subjects[0] == string(core.QQPerson(qq)) {
				return Result{Allowed: true, Reason: "VIS_SELF_IMPRESSION"}, nil
			}
			return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
		default:
			return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
		}

	default:
		return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
	}
}

func (c *Checker) checkPrivateInPrivateChat(ctx context.Context, q store.Querier, mem MemoryView, sourceRef string, srcProv core.PersonKey, aud Audience) (Result, error) {
	typ, qq, err := core.ParseChat(aud.Chat)
	if err == nil && typ == core.ChatPrivate && core.QQPerson(qq) == srcProv {
		return Result{Allowed: true, Reason: "VIS_OK"}, nil
	}
	granted, err := HasActiveGrant(ctx, q, mem.MemID, mem.VerID, sourceRef, aud.Chat, aud.Cutoff, aud.CutoffTime)
	if err != nil {
		return Result{}, err
	}
	if granted {
		return Result{Allowed: true, Reason: "VIS_GRANTED"}, nil
	}
	return Result{Allowed: false, Reason: "VIS_PRIVATE_OTHER"}, nil
}

// SpeakerRaisedTopic 判断提供者本人在本批消息中是否明确提起了该记忆相关话题（MR-01）。
// 自动召回与 memory_search 共用此函数。
func (c *Checker) SpeakerRaisedTopic(ctx context.Context, q store.Querier, mem MemoryView, speakerText string) (bool, float64, float64, error) {
	speakerText = strings.TrimSpace(speakerText)
	if ValidContentRuneCount(speakerText) < 2 {
		return false, 0, 0, nil
	}
	docText := strings.TrimSpace(mem.Title + " " + mem.Content + " " + strings.Join(mem.Tags, " "))
	ftsScore := BigramScore(speakerText, docText)
	if mem.Title != "" {
		if ts := BigramScore(speakerText, mem.Title); ts > ftsScore {
			ftsScore = ts
		}
	}
	for _, tg := range mem.Tags {
		if ValidContentRuneCount(tg) < 2 {
			continue
		}
		if gs := BigramScore(speakerText, tg); gs > ftsScore {
			ftsScore = gs
		}
	}
	if ftsScore >= c.cfg.SpeakerTopicFTSThreshold {
		return true, ftsScore, 0, nil
	}
	var vecScore float64
	if c.embedder != nil && c.embedder.Model() != "" {
		mv, ok, err := store.Get[store.MemoryVector](ctx, q, "target_type = ? AND target_id = ? AND model = ?", "memory", mem.MemID, c.embedder.Model())
		if err == nil && ok && mv.VerID == mem.VerID {
			if qvec, err := c.embedder.Embed(ctx, speakerText); err == nil && len(qvec) > 0 {
				vecScore = CosineDot(NormalizeVector(qvec), DecodeVector(mv.VecBlob))
				if vecScore >= c.cfg.SpeakerTopicVecThreshold {
					return true, ftsScore, vecScore, nil
				}
			}
		}
	}
	return false, ftsScore, vecScore, nil
}

// HasActiveGrant 按 07 §2.4 规则检查记忆的指定底层来源在目标会话与截止点下是否有生效的公开授权。
func HasActiveGrant(ctx context.Context, q store.Querier, memID, verID, sourceRef string, targetChat core.ChatKey, cutoff int64, cutoffTime time.Time) (bool, error) {
	g, err := latestGrant(ctx, q, memID, targetChat, cutoff, cutoffTime, false)
	return g.Action == "allow" && verID != "" && g.MemVerID == verID &&
		(sourceRef == "" || slices.Contains(g.CoveredSources, sourceRef)), err
}

// latestGrant 在同一截止点解析授权与撤销，禁止回退到旧 allow。
func latestGrant(ctx context.Context, q store.Querier, memID string, targetChat core.ChatKey, cutoff int64, cutoffTime time.Time, revokeOnly bool) (store.Grant, error) {
	cond := "mem_id = ? AND (target_scope = 'all' OR (target_scope = 'chat' AND target_chat = ?))"
	args := []any{memID, string(targetChat)}
	if cutoff > 0 {
		cond += " AND evidence_seq <= ?"
		args = append(args, cutoff)
	}
	if targetChat == "" {
		cond = "mem_id = ? AND target_scope = 'all' AND evidence_seq <= ? AND created_at < ?"
		args = []any{memID, cutoff, store.Ms(cutoffTime)}
	}
	// 独立的脱敏放行不能借另一版本或未覆盖此来源的 allow 消除撤销。
	if revokeOnly {
		cond += " AND action = 'revoke'"
	}
	grants, err := store.List[store.Grant](ctx, q, "evidence_seq DESC, created_at DESC, grant_id DESC", 0, cond, args...)
	if err != nil {
		return store.Grant{}, err
	}
	for _, g := range grants {
		// 过滤掉在截止点前已被撤回的证据消息
		if g.EvidenceSeq > 0 {
			m, ok, err := store.Get[store.Message](ctx, q, "msg_seq = ?", g.EvidenceSeq)
			if err != nil {
				return store.Grant{}, err
			}
			if ok && !m.RecalledAt.IsZero() {
				if cutoff == 0 || cutoffTime.IsZero() || !m.RecalledAt.After(cutoffTime) {
					continue
				}
			}
		}
		if g.Action == "revoke" || g.Action == "allow" {
			return g, nil
		}
	}
	return store.Grant{}, nil
}

// isSourceCoveredBySessionInjection 检查 memID 是否已在当前会话注入，且该底层来源属于已注入版本的来源集合（MR-02）。
func isSourceCoveredBySessionInjection(ctx context.Context, q store.Querier, sesID, memID, sourceRef string) (wasInjected bool, covered bool, err error) {
	if sesID == "" {
		return false, false, nil
	}
	injs, err := store.List[store.Injection](ctx, q, "at DESC", 0,
		"ses_id = ? AND kind = ? AND item_key = ?", sesID, "private_memory", memID)
	if err != nil || len(injs) == 0 {
		return false, false, err
	}
	verIDs := make([]string, 0, len(injs))
	for _, x := range injs {
		if x.Ref != "" && !slices.Contains(verIDs, x.Ref) {
			verIDs = append(verIDs, x.Ref)
		}
	}
	if len(verIDs) == 0 {
		return true, false, nil
	}
	links, err := store.List[store.SourceLink](ctx, q, "", 0,
		"owner_type = ? AND owner_id IN ?", "memory_ver", verIDs)
	if err != nil {
		return true, false, err
	}
	for _, lk := range links {
		if lk.SourceRef == sourceRef {
			return true, true, nil
		}
	}
	return true, false, nil
}
