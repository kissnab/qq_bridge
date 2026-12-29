package memory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// SearchRequest 是记忆混合检索的输入参数（07 §4.1）。
type SearchRequest struct {
	AttID      string
	TcID       string // 空表示上下文自动召回；非空表示 memory_search 工具调用
	BatchID    string // 当前尝试的未发布批次，用于本批版本覆盖与墓碑屏蔽（MR-11）
	Audience   visibility.Audience
	Query      string
	Subjects   []string
	Categories []string
	Limit      int
}

// SearchHit 是通过阈值与可见性检查的一条检索命中。
type SearchHit struct {
	EffectiveTier      string
	DisclosedContent   string
	HideSourceChat     bool
	Memory             visibility.MemoryView
	Sources            []string // 底层来源引用（如 ["msg:123"] 或 ["mem:mem_..."]）
	Annotation         string
	Reason             core.ReasonCode
	IsPrivateInjection bool
	ScoreFTS           float64
	ScoreVec           float64
	ScoreFinal         float64
}

// SearchResult 是检索结果。
type SearchResult struct {
	Hits []SearchHit
	More bool
}

type scoredCand struct {
	view       visibility.MemoryView
	links      []store.SourceLink
	updatedAt  time.Time
	scoreFTS   float64
	scoreVec   float64
	scoreFinal float64
}

// Search 执行“本批版本先覆盖再匹配 → 独立阈值过滤 → 混合排名 → 可见性过滤与补取候选”全流程（MR-10、MR-11）。
func (s *Service) Search(ctx context.Context, req SearchRequest) (SearchResult, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 10 {
		limit = 10
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return SearchResult{}, nil
	}

	// 可选计算查询向量（embedding 不可用或超时时静默退回纯 FTS5，不告警）
	var qVec []float32
	var activeModel string
	if s.embed != nil && s.embed.Enabled() {
		activeModel = s.embed.Model()
		if v, err := s.embed.Embed(ctx, query); err == nil && len(v) > 0 {
			qVec = visibility.NormalizeVector(v)
		}
	}
	hybrid := len(qVec) > 0

	// 加载本批次暂存条目（用于版本覆盖与墓碑屏蔽）
	stagedMap := map[string]store.BatchEntity{}
	if req.BatchID != "" && req.Audience.Kind != "self" {
		bes, err := store.List[store.BatchEntity](ctx, s.db, "", 0, "bat_id = ? AND entity_type = ?", req.BatchID, "memory")
		if err != nil {
			return SearchResult{}, err
		}
		for _, be := range bes {
			stagedMap[be.EntityID] = be
		}
	}

	// 最多 2 轮补取（初始 K = max(limit*4, 24)，上限 100）
	kCand := max(limit*4, 24)
	if kCand > 100 {
		kCand = 100
	}
	seenEvaluated := map[string]bool{}
	var hits []SearchHit
	var accessLogs []store.MemoryAccess
	var speakerDecisions []store.Decision
	now := s.clock.Now()

	for round := 0; round < 3; round++ {
		candIDs := map[string]bool{}
		vecScoreByMem := map[string]float64{}
		vecVerByMem := map[string]string{}
		vecTotal := 0
		var ftsHits []store.MemoryFTSHit
		var err error

		if req.Audience.CutoffPublishedAt > 0 {
			// MR-07 / M-C07：历史截止点检索不依赖当前 FTS/向量索引，直接从 entity_publishes 收集
			// 截止点之前已发布过的全部记忆实体 ID，避免实体后续更名或删除导致历史版本漏召回。
			pubs, err := store.List[store.EntityPublish](ctx, s.db, "", 0,
				"entity_type = ? AND published_at < ?", "memory", req.Audience.CutoffPublishedAt)
			if err != nil {
				return SearchResult{}, err
			}
			for _, p := range pubs {
				if req.Audience.Kind == "self" && !req.Audience.PublicVersions[p.VerID] {
					continue
				}
				candIDs[p.EntityID] = true
			}
		} else {
			ftsHits, err = store.SearchMemoriesFTS(ctx, s.db, query, kCand)
			if err != nil {
				return SearchResult{}, err
			}
			for _, h := range ftsHits {
				candIDs[h.MemID] = true
			}

			// 若启用混合检索，从 memory_vectors 召回前 K_cand 条当前模型向量候选
			if hybrid {
				vecs, err := store.List[store.MemoryVector](ctx, s.db, "", 0, "target_type = ? AND model = ?", "memory", activeModel)
				if err != nil {
					return SearchResult{}, err
				}
				type vs struct {
					id    string
					ver   string
					score float64
				}
				scored := make([]vs, 0, len(vecs))
				for _, mv := range vecs {
					sc := visibility.CosineDot(qVec, visibility.DecodeVector(mv.VecBlob))
					scored = append(scored, vs{id: mv.TargetID, ver: mv.VerID, score: sc})
				}
				sort.Slice(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
				vecTotal = len(scored)
				for i := 0; i < len(scored) && i < kCand; i++ {
					candIDs[scored[i].id] = true
					vecScoreByMem[scored[i].id] = scored[i].score
					vecVerByMem[scored[i].id] = scored[i].ver
				}
			}
		}

		// 将本批次所有 create/update 的 mem_id 并入候选集
		for id, be := range stagedMap {
			if be.Op != "delete" {
				candIDs[id] = true
			}
		}

		// 构建并覆盖候选列表（MR-11：先以本批次版本覆盖/屏蔽，再计算匹配分与排名）
		var cands []scoredCand
		for id := range candIDs {
			if seenEvaluated[id] {
				continue
			}
			var view visibility.MemoryView
			var links []store.SourceLink
			var updatedAt time.Time
			var scoreFTS, scoreVec float64

			if be, isStaged := stagedMap[id]; isStaged {
				if be.Op == "delete" {
					// 本批墓碑直接剔除，彻底屏蔽已发布旧版命中
					seenEvaluated[id] = true
					continue
				}
				mv, ok, err := store.Get[store.MemoryVersion](ctx, s.db, "ver_id = ?", be.StagedVerID)
				if err != nil || !ok {
					seenEvaluated[id] = true
					continue
				}
				view = visibility.MemoryViewFromVersion(mv)
				updatedAt = mv.CreatedAt
				links, err = store.List[store.SourceLink](ctx, s.db, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", mv.VerID)
				if err != nil {
					return SearchResult{}, err
				}
				// 丢弃已发布旧版的 FTS/向量分，对暂存最新正文在内存中重新计算 score_fts
				scoreFTS = visibility.BigramScore(query, memoryDocText(view.Title, view.Content, view.Tags))
				scoreVec = 0
			} else {
				var ok bool
				view, links, updatedAt, ok, err = s.loadPublishedForAudience(ctx, id, req.Audience)
				if err != nil {
					return SearchResult{}, err
				}
				if !ok {
					seenEvaluated[id] = true
					continue
				}
				scoreFTS = visibility.BigramScore(query, memoryDocText(view.Title, view.Content, view.Tags))
				if hybrid && vecVerByMem[id] == view.VerID {
					scoreVec = vecScoreByMem[id]
				}
			}

			// 分类与涉及者过滤
			if len(req.Categories) > 0 && !slices.Contains(req.Categories, view.Category) {
				seenEvaluated[id] = true
				continue
			}
			if !filterMatchesSubjects(view.Subjects, req.Subjects) {
				seenEvaluated[id] = true
				continue
			}

			effTier := EffectiveTier(view.Tier, view.ExpiresAt, now)
			if req.TcID == "" && req.Audience.Kind != "reflection" && req.Audience.Kind != "self" && effTier == TierArchive {
				seenEvaluated[id] = true
				if req.AttID != "" {
					accessLogs = append(accessLogs, store.MemoryAccess{
						At: now, AttID: req.AttID, Chat: req.Audience.Chat, MemID: view.MemID, VerID: view.VerID,
						Outcome: "filtered", ReasonCode: "MEM_ARCHIVED_SKIPPED", ScoreFTS: scoreFTS, ScoreVec: scoreVec,
					})
				}
				continue
			}

			// 独立阈值过滤
			pass := scoreFTS >= s.cfg.FTSThreshold
			if hybrid {
				pass = pass || scoreVec >= s.cfg.VecThreshold
			}
			if !pass {
				seenEvaluated[id] = true
				if req.AttID != "" {
					accessLogs = append(accessLogs, store.MemoryAccess{
						At: now, AttID: req.AttID, TcID: req.TcID, Chat: req.Audience.Chat,
						MemID: view.MemID, VerID: view.VerID, Outcome: "below_threshold", ReasonCode: "MEM_BELOW_THRESHOLD",
						ScoreFTS: scoreFTS, ScoreVec: scoreVec, ScoreFinal: 0,
					})
				}
				continue
			}

			// 融合分 + 轻度新鲜度微调
			scoreFinal := scoreFTS
			if hybrid {
				scoreFinal = 0.45*scoreFTS + 0.55*scoreVec
			}
			if effTier == TierTemporary {
				scoreFinal += 0.015
			}
			if !updatedAt.IsZero() {
				days := now.Sub(updatedAt).Hours() / 24.0
				if days < 0 {
					days = 0
				}
				scoreFinal += 0.02 / (1.0 + days/30.0)
			}

			cands = append(cands, scoredCand{
				view:       view,
				links:      links,
				updatedAt:  updatedAt,
				scoreFTS:   scoreFTS,
				scoreVec:   scoreVec,
				scoreFinal: scoreFinal,
			})
		}

		// 按 score_final 降序排序
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].scoreFinal != cands[j].scoreFinal {
				return cands[i].scoreFinal > cands[j].scoreFinal
			}
			return cands[i].view.MemID < cands[j].view.MemID
		})

		// 逐条执行可见性检查
		for _, c := range cands {
			seenEvaluated[c.view.MemID] = true
			vres, err := s.vis.Check(ctx, s.db, c.view, c.links, req.Audience)
			if err != nil {
				return SearchResult{}, err
			}
			if !vres.Allowed {
				if req.AttID != "" {
					accessLogs = append(accessLogs, store.MemoryAccess{
						At: now, AttID: req.AttID, TcID: req.TcID, Chat: req.Audience.Chat,
						MemID: c.view.MemID, VerID: c.view.VerID, Outcome: "filtered", ReasonCode: string(vres.Reason),
						ScoreFTS: c.scoreFTS, ScoreVec: c.scoreVec, ScoreFinal: c.scoreFinal,
					})
				}
				continue
			}
			if len(hits) >= limit {
				// 已有足够结果，标记还有更多
				s.persistSearchAudit(ctx, accessLogs, speakerDecisions)
				return SearchResult{Hits: hits, More: true}, nil
			}
			srcs := make([]string, 0, len(c.links)+1)
			for _, lk := range c.links {
				srcs = append(srcs, lk.SourceType+":"+lk.SourceRef)
			}
			if len(srcs) == 0 {
				srcs = append(srcs, "mem:"+c.view.MemID)
			}
			hits = append(hits, SearchHit{
				EffectiveTier:      EffectiveTier(c.view.Tier, c.view.ExpiresAt, now),
				Memory:             c.view,
				DisclosedContent:   vres.DisclosedContent,
				HideSourceChat:     vres.HideSourceChat,
				Sources:            srcs,
				Annotation:         vres.Annotation,
				Reason:             vres.Reason,
				IsPrivateInjection: vres.IsPrivateInjection,
				ScoreFTS:           c.scoreFTS,
				ScoreVec:           c.scoreVec,
				ScoreFinal:         c.scoreFinal,
			})
			if req.AttID != "" {
				accessLogs = append(accessLogs, store.MemoryAccess{
					At: now, AttID: req.AttID, TcID: req.TcID, Chat: req.Audience.Chat,
					MemID: c.view.MemID, VerID: c.view.VerID, Outcome: "returned", ReasonCode: string(vres.Reason),
					ScoreFTS: c.scoreFTS, ScoreVec: c.scoreVec, ScoreFinal: c.scoreFinal,
				})
				if vres.Reason == "VIS_PRIVATE_BY_SPEAKER" {
					speakerDecisions = append(speakerDecisions, store.Decision{
						At:          now,
						Module:      "07",
						SubjectType: "memory",
						SubjectID:   c.view.MemID,
						Outcome:     "private_inject",
						Reason:      "VIS_PRIVATE_BY_SPEAKER",
						Detail: map[string]any{
							"att":           req.AttID,
							"ses":           req.Audience.SessionID,
							"chat":          string(req.Audience.Chat),
							"ver_id":        c.view.VerID,
							"score_fts_spk": vres.SpeakerFTSScore,
							"score_vec_spk": vres.SpeakerVecScore,
						},
					})
				}
			}
		}

		// 若已集齐 Limit 或已达上限、历史全量扫描完成或底层无更多候选，结束循环
		if req.Audience.CutoffPublishedAt > 0 {
			break
		}
		hasMoreUnderlying := len(ftsHits) >= kCand || (hybrid && vecTotal > kCand)
		if len(hits) >= limit || kCand >= 100 || !hasMoreUnderlying {
			break
		}
		kCand = min(kCand*2, 100)
	}

	// 写 memory_access / decisions 检索审计；session_injections 与 first_private_injection_at 严格推迟至
	// 上下文提交（MarkSubmitted）和工具最终交付边界（gateway.reserveAndCommit）落库（M-C03 / M-C04）。
	s.persistSearchAudit(ctx, accessLogs, speakerDecisions)
	return SearchResult{Hits: hits, More: false}, nil
}

// DeliveredMemory 描述最终实际交付给模型的单条记忆（用于交付边界复查与接触集登记，M-C03 / M-C04）。
type DeliveredMemory struct {
	FullContent        bool // 已渲染原文，复查时不能降为仅脱敏可见
	MemID              string
	VerID              string
	IsPrivateInjection bool
}

// ErrVisibilityDenied 表示交付前复查未通过可见性或来源撤回检查。
var ErrVisibilityDenied = errors.New("记忆可见性复查未通过")

// CommitDeliveredMemoriesTx 在上下文提交或工具最终交付的同一写事务内：
// 1. 复查每条最终交付记忆的版本与全部底层来源在当前受众下是否仍未撤回且可见；
// 2. 将所有最终交付记忆写入 session_injections（普通记忆 kind="memory"，首次私聊注入 kind="private_memory"）；
// 3. 若包含首次私聊注入，置位 sessions.first_private_injection_at（若为 0）。
// 任意步骤失败均返回 error，调用方必须扣留正文，绝不交付给模型（M-C03 / M-C04）。
func (s *Service) CommitDeliveredMemoriesTx(ctx context.Context, tx *store.Tx, sesID, attID string, aud visibility.Audience, batchID string, delivered []DeliveredMemory, now time.Time) error {
	if len(delivered) == 0 {
		return nil
	}
	hasPrivate := false
	seen := make(map[string]bool, len(delivered))
	for _, d := range delivered {
		if d.MemID == "" || d.VerID == "" || s.vis == nil {
			return fmt.Errorf("%w: 缺少记忆标识、版本或检查器", ErrVisibilityDenied)
		}
		dedupKey := d.MemID + "@" + d.VerID
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		// 1. 复查该记忆版本及全部底层来源在当前受众下的实时可见性与撤回状态
		mvRow, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id = ?", d.VerID)
		if err != nil {
			return err
		}
		if !ok || mvRow.MemID != d.MemID || mvRow.Op == "delete" {
			return fmt.Errorf("%w: 记忆版本 %s 不存在或已删除", ErrVisibilityDenied, d.VerID)
		}
		if aud.CutoffPublishedAt == 0 {
			// 本批版本优先。没有暂存记录时，即使工具携带 batchID 也必须复查发布头。
			staged := false
			if batchID != "" {
				be, found, err := store.Get[store.BatchEntity](ctx, tx, "bat_id=? AND entity_type='memory' AND entity_id=?", batchID, d.MemID)
				if err != nil {
					return err
				}
				staged = found
				if found && (be.Op == "delete" || be.StagedVerID != d.VerID) {
					return fmt.Errorf("%w: 本批记忆 %s 已变更", ErrVisibilityDenied, d.MemID)
				}
			}
			if !staged {
				head, found, err := store.Get[store.EntityHead](ctx, tx, "entity_type='memory' AND entity_id=?", d.MemID)
				if err != nil {
					return err
				}
				if !found || head.Deleted || head.VerID != d.VerID {
					return fmt.Errorf("%w: 已发布记忆 %s 已变更", ErrVisibilityDenied, d.MemID)
				}
			}
		}
		lks, err := store.List[store.SourceLink](ctx, tx, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", d.VerID)
		if err != nil {
			return err
		}
		vr, err := s.vis.Check(ctx, tx, visibility.MemoryViewFromVersion(mvRow), lks, aud)
		if err != nil {
			return err
		}
		if !vr.Allowed || d.FullContent && vr.HideSourceChat {
			return fmt.Errorf("%w: %s (%s)", ErrVisibilityDenied, d.MemID, vr.Reason)
		}

		// 2. 登记会话级接触集（普通记忆 + 授权私密记忆 + 首次本人提起私密记忆统一落库）
		if sesID != "" {
			kind := "memory"
			if d.IsPrivateInjection {
				kind = "private_memory"
				hasPrivate = true
			}
			inj := store.Injection{
				SesID:   sesID,
				Kind:    kind,
				Key:     d.MemID,
				Ref:     d.VerID,
				Outcome: "included",
				AttID:   attID,
				At:      now,
			}
			if err := store.Insert(ctx, tx, &inj); err != nil {
				return err
			}
		}
	}
	if sesID != "" && hasPrivate {
		if _, err := store.Update[store.Session](ctx, tx,
			map[string]any{"first_private_injection_at": store.Ms(now)},
			"ses_id = ? AND first_private_injection_at = 0", sesID); err != nil {
			return err
		}
	}
	return nil
}

// loadPublishedForAudience 加载已发布记忆（若设置了 CutoffPublishedAt，按 entity_publishes 精确还原历史版本，MR-07）。
func (s *Service) loadPublishedForAudience(ctx context.Context, memID string, aud visibility.Audience) (visibility.MemoryView, []store.SourceLink, time.Time, bool, error) {
	if aud.CutoffPublishedAt > 0 {
		pubs, err := store.List[store.EntityPublish](ctx, s.db, "published_at DESC, pub_seq DESC", 1,
			"entity_type = ? AND entity_id = ? AND published_at < ?", "memory", memID, aud.CutoffPublishedAt)
		if err != nil || len(pubs) == 0 || pubs[0].Op == "delete" {
			return visibility.MemoryView{}, nil, time.Time{}, false, err
		}
		mv, ok, err := store.Get[store.MemoryVersion](ctx, s.db, "ver_id = ?", pubs[0].VerID)
		if err != nil || !ok {
			return visibility.MemoryView{}, nil, time.Time{}, false, err
		}
		lks, err := store.List[store.SourceLink](ctx, s.db, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", mv.VerID)
		return visibility.MemoryViewFromVersion(mv), lks, mv.CreatedAt, true, err
	}
	m, ok, err := store.Get[store.Memory](ctx, s.db, "mem_id = ? AND deleted = 0", memID)
	if err != nil || !ok {
		return visibility.MemoryView{}, nil, time.Time{}, false, err
	}
	lks, err := store.List[store.SourceLink](ctx, s.db, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", m.VerID)
	return visibility.MemoryViewFromPublished(m), lks, m.UpdatedAt, true, err
}

func (s *Service) persistSearchAudit(ctx context.Context, accessLogs []store.MemoryAccess, decs []store.Decision) {
	if len(accessLogs) == 0 && len(decs) == 0 {
		return
	}
	err := s.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		// 1. 写 memory_access 审计日志
		for i := range accessLogs {
			if err := store.Insert(ctx, tx, &accessLogs[i]); err != nil {
				return err
			}
		}
		// 2. 写 decisions
		for i := range decs {
			if err := tx.InsertDecision(ctx, decs[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.log.Error("写入记忆检索审计日志失败", "err", err)
	}
}
