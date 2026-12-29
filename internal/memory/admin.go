package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// AdminSearchItem 是维护者 /mem search 返回的单条摘要。
type AdminSearchItem struct {
	Tier               string
	ExpiresAt          int64
	MemID              string
	VerID              string
	Category           string
	Visibility         string
	DisclosureLevel    string
	ApprovedByProvider bool
	Title              string
	Content            string
	UpdatedAt          int64
}

// AdminSearch 供维护者 /mem search 使用（不受对话可见性限制；QQ 入口是否隐藏正文由 ops 层控制，07 §6）。
func (s *Service) AdminSearch(ctx context.Context, query string, limit int) ([]AdminSearchItem, error) {
	if limit <= 0 {
		limit = 10
	}
	hits, err := store.SearchMemoriesFTS(ctx, s.db, query, limit)
	if err != nil {
		return nil, err
	}
	out := make([]AdminSearchItem, 0, len(hits))
	for _, h := range hits {
		m, ok, err := store.Get[store.Memory](ctx, s.db, "mem_id = ? AND deleted = 0", h.MemID)
		if err != nil || !ok {
			continue
		}
		out = append(out, AdminSearchItem{
			MemID:              m.MemID,
			VerID:              m.VerID,
			Category:           m.Category,
			Visibility:         m.Visibility,
			Tier:               m.Tier,
			ExpiresAt:          m.ExpiresAt,
			DisclosureLevel:    m.DisclosureLevel,
			ApprovedByProvider: m.ApprovedByProvider,
			Title:              m.Title,
			Content:            m.Content,
			UpdatedAt:          core.Millis(m.UpdatedAt),
		})
	}
	return out, nil
}

type TierResult struct {
	MemID     string
	VerID     string
	Tier      string
	ExpiresAt int64
}

// SetMemoryTier 只标注当前版本，同步检索投影和阅读版导出水位。
func (s *Service) SetMemoryTier(ctx context.Context, memID, tier string, ttlDays int) (TierResult, error) {
	memID = strings.TrimSpace(memID)
	if memID == "" || tier == "" {
		return TierResult{}, errors.New("缺少 mem_id 或 tier")
	}
	var out TierResult
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		now := s.clock.Now()
		level, expiry, err := resolveTier(tier, ttlDays, now)
		if err != nil {
			return err
		}
		m, ok, err := store.Get[store.Memory](ctx, tx, "mem_id=? AND deleted=0", memID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("记忆不存在或已撤销")
		}
		n, err := store.Update[store.MemoryVersion](ctx, tx, map[string]any{
			"tier": level, "expires_at": expiry,
		}, "mem_id=? AND ver_id=? AND op <> 'delete'", memID, m.VerID)
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("记忆当前版本不存在或已撤销")
		}
		if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
			"tier": level, "expires_at": expiry, "updated_at": store.Ms(now),
		}, "mem_id=? AND ver_id=?", memID, m.VerID); err != nil {
			return err
		}
		out = TierResult{MemID: memID, VerID: m.VerID, Tier: level, ExpiresAt: expiry}
		if s.OnPublished != nil {
			return s.OnPublished(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return TierResult{}, err
	}
	return out, nil
}

type DiscloseResult struct {
	MemID              string
	VerID              string
	DisclosureLevel    visibility.DisclosureLevel
	ApprovedByProvider bool
	LostSessions       int
	PendingApproval    bool
}

// SetMemoryDisclosure 仅标注当前发布版本，版本与检索投影在同一事务中更新。
func (s *Service) SetMemoryDisclosure(ctx context.Context, memID string, level visibility.DisclosureLevel, sharedContent string, approvedByProvider bool) (DiscloseResult, error) {
	memID = strings.TrimSpace(memID)
	if memID == "" {
		return DiscloseResult{}, errors.New("缺少 mem_id")
	}
	switch level {
	case visibility.DisclosureSharedOpen:
		sharedContent = strings.TrimSpace(sharedContent)
		if sharedContent == "" {
			return DiscloseResult{}, errors.New("shared_open 需要非空的 --shared 脱敏文案")
		}
	case visibility.DisclosureStrictPrivate, visibility.DisclosureChatLocal:
		sharedContent, approvedByProvider = "", false
	default:
		return DiscloseResult{}, errors.New("披露级别必须为 strict_private、chat_local 或 shared_open")
	}
	var out DiscloseResult
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		m, ok, err := store.Get[store.Memory](ctx, tx, "mem_id = ?", memID)
		if err != nil {
			return err
		}
		if !ok || m.Deleted {
			return errors.New("记忆不存在或已撤销")
		}
		if level == visibility.DisclosureSharedOpen {
			if m.Visibility == "reflection_only" || m.Visibility == "self_only" && (m.Provider != "self" || len(m.Subjects) != 0) {
				return errors.New("该记忆不允许跨群披露")
			}
			out.PendingApproval = m.Visibility == "private" && !approvedByProvider
		}
		now := s.clock.Now()
		fields := map[string]any{
			"disclosure_level":     string(level),
			"shared_content":       sharedContent,
			"approved_by_provider": approvedByProvider,
		}
		n, err := store.Update[store.MemoryVersion](ctx, tx, fields, "ver_id = ? AND mem_id = ? AND op <> 'delete'", m.VerID, m.MemID)
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("记忆当前版本不存在或已撤销")
		}
		if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
			"disclosure_level":     string(level),
			"shared_content":       sharedContent,
			"approved_by_provider": approvedByProvider,
			"updated_at":           store.Ms(now),
		}, "mem_id = ?", m.MemID); err != nil {
			return err
		}
		if level == visibility.DisclosureStrictPrivate || m.DisclosureLevel == "shared_open" &&
			(level == visibility.DisclosureChatLocal || m.ApprovedByProvider && !approvedByProvider) {
			affected := []string{m.MemID}
			seen := map[string]bool{m.VerID: true}
			for pending := []string{m.VerID}; len(pending) > 0; {
				versions, mems, err := findDerivedMemoriesTx(ctx, tx, pending)
				if err != nil {
					return err
				}
				affected = append(affected, mems...)
				pending = nil
				for _, ver := range versions {
					if !seen[ver] {
						seen[ver] = true
						pending = append(pending, ver)
					}
				}
			}
			out.LostSessions, err = invalidateInjectedSessionsTx(ctx, tx, affected)
			if err != nil {
				return err
			}
		}
		out.MemID, out.VerID = m.MemID, m.VerID
		out.DisclosureLevel, out.ApprovedByProvider = level, approvedByProvider
		return nil
	})
	if err != nil {
		return DiscloseResult{}, err
	}
	return out, nil
}

// RevokeResult 是 /mem revoke 与 /mem revoke-batch 的执行结果。
type RevokeResult struct {
	MaintenanceBatID string
	Revoked          []string
	Skipped          []ConflictItem
	DerivedWarnings  []string
	LostSessions     int
}

// RevokeMemory 维护者撤销单条记忆：以独立维护批次写入 op='delete' 补偿版本，同步清 FTS5/向量并重置受影响会话（07 §6）。
func (s *Service) RevokeMemory(ctx context.Context, memID, reason string) (RevokeResult, error) {
	if memID == "" {
		return RevokeResult{}, errors.New("缺少 mem_id")
	}
	now := s.clock.Now()
	maintBatID := core.NewID("bat")
	var out RevokeResult
	out.MaintenanceBatID = maintBatID

	err := s.db.Write(ctx, func(tx *store.Tx) error {
		m, ok, err := store.Get[store.Memory](ctx, tx, "mem_id = ?", memID)
		if err != nil {
			return err
		}
		if !ok || m.Deleted {
			return fmt.Errorf("记忆 %s 不存在或已撤销", memID)
		}
		bat := store.Batch{ID: maintBatID, AttID: "", State: "published", CreatedAt: now, CommittedAt: now, PublishedAt: now}
		if err := store.Insert(ctx, tx, &bat); err != nil {
			return err
		}
		newVerID := core.NewID("ver")
		mv := store.MemoryVersion{
			VerID:              newVerID,
			MemID:              m.MemID,
			BatID:              maintBatID,
			BaseVerID:          m.VerID,
			Op:                 "delete",
			Category:           m.Category,
			EvidenceKind:       m.EvidenceKind,
			Provider:           m.Provider,
			Subjects:           nonNilStrings(m.Subjects),
			SourceChat:         m.SourceChat,
			Visibility:         m.Visibility,
			Tier:               m.Tier,
			ExpiresAt:          m.ExpiresAt,
			DisclosureLevel:    m.DisclosureLevel,
			SharedContent:      m.SharedContent,
			ApprovedByProvider: m.ApprovedByProvider,
			Scope:              json.RawMessage(`[]`),
			BasisPos:           m.BasisPos,
			Title:              m.Title,
			Content:            m.Content,
			Tags:               nonNilStrings(m.Tags),
			Confidence:         m.Confidence,
			MergedFrom:         []store.MergedRef{},
			RevokeReason:       reason,
			CreatedAt:          now,
		}
		if err := store.Insert(ctx, tx, &mv); err != nil {
			return err
		}
		if err := UpsertEntityHeadTx(ctx, tx, "memory", m.MemID, newVerID, true, now, maintBatID); err != nil {
			return err
		}
		if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
			"ver_id":     newVerID,
			"deleted":    true,
			"updated_at": store.Ms(now),
		}, "mem_id = ?", m.MemID); err != nil {
			return err
		}
		if err := tx.UnindexMemoryText(ctx, m.MemID); err != nil {
			return err
		}
		if _, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND target_id = ?", "memory", m.MemID); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.EntityPublish{
			BatID: maintBatID, PublishedAt: now, EntityType: "memory", EntityID: m.MemID, VerID: newVerID, Op: "delete",
		}); err != nil {
			return err
		}
		derived, derivedMems, err := findDerivedMemoriesTx(ctx, tx, []string{m.VerID})
		if err != nil {
			return err
		}
		affectedMems := append([]string{m.MemID}, derivedMems...)
		lost, err := invalidateInjectedSessionsTx(ctx, tx, affectedMems)
		if err != nil {
			return err
		}
		out.Revoked = []string{m.MemID}
		out.DerivedWarnings = derived
		out.LostSessions = lost
		if s.OnPublished != nil { if err := s.OnPublished(ctx, tx); err != nil { return err } }
		return tx.InsertDecision(ctx, store.Decision{
			At: now, Module: "07", SubjectType: "memory", SubjectID: m.MemID,
			Outcome: "revoked", Reason: "MEM_REVOKED",
			Detail: map[string]any{"bat": maintBatID, "reason": reason, "lost_sessions": lost, "derived": derived},
		})
	})
	return out, err
}

// RevokeBatch 按批次安全撤销记忆（MR-05 / 07 §6）：
// 若实体当前 head 已前移为后续批次的 v2，默认中止整个命令并返回 *ConflictError；传 skipMoved=true 时跳过前移实体。
func (s *Service) RevokeBatch(ctx context.Context, batID string, skipMoved bool, reason string) (RevokeResult, error) {
	if batID == "" {
		return RevokeResult{}, errors.New("缺少 bat_id")
	}
	now := s.clock.Now()
	maintBatID := core.NewID("bat")
	var out RevokeResult
	out.MaintenanceBatID = maintBatID

	err := s.db.Write(ctx, func(tx *store.Tx) error {
		pubs, err := store.List[store.EntityPublish](ctx, tx, "pub_seq ASC", 0, "bat_id = ? AND entity_type = ?", batID, "memory")
		if err != nil {
			return err
		}
		if len(pubs) == 0 {
			return fmt.Errorf("批次 %s 没有已发布的记忆变更", batID)
		}

		// 1. 前移冲突检测
		type target struct {
			pub store.EntityPublish
			mv  store.MemoryVersion
		}
		var todo []target
		var moved []ConflictItem
		for _, p := range pubs {
			head, ok, err := store.Get[store.EntityHead](ctx, tx, "entity_type = ? AND entity_id = ?", "memory", p.EntityID)
			if err != nil {
				return err
			}
			if !ok || head.VerID != p.VerID {
				actual, actualBat := "", ""
				if ok {
					actual, actualBat = head.VerID, head.UpdatedBat
				}
				moved = append(moved, ConflictItem{
					EntityType: "memory",
					EntityID:   p.EntityID,
					Expected:   p.VerID,
					Actual:     actual,
					ActualBat:  actualBat,
				})
				continue
			}
			mv, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id = ?", p.VerID)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			todo = append(todo, target{pub: p, mv: mv})
		}

		if len(moved) > 0 && !skipMoved {
			return &ConflictError{Items: moved}
		}
		out.Skipped = moved
		if len(todo) == 0 {
			return nil
		}

		// 2. 创建独立维护批次，为每个未前移实体生成补偿版本（不抹除历史）
		bat := store.Batch{ID: maintBatID, AttID: "", State: "published", CreatedAt: now, CommittedAt: now, PublishedAt: now}
		if err := store.Insert(ctx, tx, &bat); err != nil {
			return err
		}

		var revokedMemIDs []string
		var revokedVerIDs []string
		for _, t := range todo {
			revokedMemIDs = append(revokedMemIDs, t.mv.MemID)
			revokedVerIDs = append(revokedVerIDs, t.mv.VerID)
			newVerID := core.NewID("ver")

			if t.mv.BaseVerID == "" {
				// 原操作为新建 → 生成 op='delete' 墓碑版本
				delMV := store.MemoryVersion{
					VerID:              newVerID,
					MemID:              t.mv.MemID,
					BatID:              maintBatID,
					BaseVerID:          t.mv.VerID,
					Op:                 "delete",
					Category:           t.mv.Category,
					EvidenceKind:       t.mv.EvidenceKind,
					Provider:           t.mv.Provider,
					Subjects:           nonNilStrings(t.mv.Subjects),
					SourceChat:         t.mv.SourceChat,
					Visibility:         t.mv.Visibility,
					Tier:               t.mv.Tier,
					ExpiresAt:          t.mv.ExpiresAt,
					DisclosureLevel:    t.mv.DisclosureLevel,
					SharedContent:      t.mv.SharedContent,
					ApprovedByProvider: t.mv.ApprovedByProvider,
					Scope:              json.RawMessage(`[]`),
					BasisPos:           t.mv.BasisPos,
					Title:              t.mv.Title,
					Content:            t.mv.Content,
					Tags:               nonNilStrings(t.mv.Tags),
					Confidence:         t.mv.Confidence,
					MergedFrom:         []store.MergedRef{},
					RevokeReason:       reason,
					CreatedAt:          now,
				}
				if err := store.Insert(ctx, tx, &delMV); err != nil {
					return err
				}
				if err := UpsertEntityHeadTx(ctx, tx, "memory", t.mv.MemID, newVerID, true, now, maintBatID); err != nil {
					return err
				}
				if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
					"ver_id":     newVerID,
					"deleted":    true,
					"updated_at": store.Ms(now),
				}, "mem_id = ?", t.mv.MemID); err != nil {
					return err
				}
				if err := tx.UnindexMemoryText(ctx, t.mv.MemID); err != nil {
					return err
				}
				if _, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND target_id = ?", "memory", t.mv.MemID); err != nil {
					return err
				}
				if err := store.Insert(ctx, tx, &store.EntityPublish{
					BatID: maintBatID, PublishedAt: now, EntityType: "memory", EntityID: t.mv.MemID, VerID: newVerID, Op: "delete",
				}); err != nil {
					return err
				}
			} else {
				// 原操作为更新 → 读取 v0，生成内容与 source_links 还原为 v0 的新 op='update' 补偿版本
				v0, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id = ?", t.mv.BaseVerID)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("找不到记忆 %s 的基线版本 %s", t.mv.MemID, t.mv.BaseVerID)
				}
				v0Links, err := store.List[store.SourceLink](ctx, tx, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", v0.VerID)
				if err != nil {
					return err
				}
				restoreDeleted := v0.Op == "delete"
				restoreOp := "update"
				if restoreDeleted {
					restoreOp = "delete"
				}
				compMV := store.MemoryVersion{
					VerID:        newVerID,
					MemID:        t.mv.MemID,
					BatID:        maintBatID,
					BaseVerID:    t.mv.VerID,
					Op:           restoreOp,
					Category:     v0.Category,
					EvidenceKind: v0.EvidenceKind,
					Provider:     v0.Provider,
					Subjects:     nonNilStrings(v0.Subjects),
					SourceChat:   v0.SourceChat,
					Visibility:   v0.Visibility,
					Tier:         v0.Tier,
					ExpiresAt:    v0.ExpiresAt,
					Scope:        v0.Scope,
					BasisPos:     v0.BasisPos,
					Title:        v0.Title,
					Content:      v0.Content,
					Tags:         nonNilStrings(v0.Tags),
					Confidence:   v0.Confidence,
					MergedFrom:   []store.MergedRef{},
					RevokeReason: reason,
					CreatedAt:    now,
				}
				// 补偿版本保留硬锁，跨群放行须重新审核。
				if v0.DisclosureLevel == "strict_private" || t.mv.DisclosureLevel == "strict_private" {
					compMV.DisclosureLevel = "strict_private"
				} else if v0.DisclosureLevel == "chat_local" {
					compMV.DisclosureLevel = "chat_local"
				}
				if len(compMV.Scope) == 0 {
					compMV.Scope = json.RawMessage(`[]`)
				}
				if err := store.Insert(ctx, tx, &compMV); err != nil {
					return err
				}
				for _, lk := range v0Links {
					lk.OwnerType = "memory_ver"
					lk.OwnerID = newVerID
					if _, err := store.InsertIgnore(ctx, tx, &lk); err != nil {
						return err
					}
				}
				if err := UpsertEntityHeadTx(ctx, tx, "memory", t.mv.MemID, newVerID, restoreDeleted, now, maintBatID); err != nil {
					return err
				}
				subJSON, _ := json.Marshal(nonNilStrings(v0.Subjects))
				tagJSON, _ := json.Marshal(nonNilStrings(v0.Tags))
				if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
					"ver_id":               newVerID,
					"category":             v0.Category,
					"evidence_kind":        v0.EvidenceKind,
					"provider":             string(v0.Provider),
					"subjects_json":        string(subJSON),
					"source_chat":          string(v0.SourceChat),
					"visibility":           v0.Visibility,
					"tier":                 v0.Tier,
					"expires_at":           v0.ExpiresAt,
					"disclosure_level":     compMV.DisclosureLevel,
					"shared_content":       compMV.SharedContent,
					"approved_by_provider": compMV.ApprovedByProvider,
					"scope_json":           string(compMV.Scope),
					"basis_pos":            v0.BasisPos,
					"title":                v0.Title,
					"content":              v0.Content,
					"tags_json":            string(tagJSON),
					"confidence":           v0.Confidence,
					"deleted":              restoreDeleted,
					"updated_at":           store.Ms(now),
				}, "mem_id = ?", t.mv.MemID); err != nil {
					return err
				}
				if restoreDeleted {
					if err := tx.UnindexMemoryText(ctx, t.mv.MemID); err != nil {
						return err
					}
				} else {
					if err := tx.IndexMemoryText(ctx, t.mv.MemID, memoryDocText(v0.Title, v0.Content, v0.Tags)); err != nil {
						return err
					}
				}
				if _, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND target_id = ?", "memory", t.mv.MemID); err != nil {
					return err
				}
				if err := store.Insert(ctx, tx, &store.EntityPublish{
					BatID: maintBatID, PublishedAt: now, EntityType: "memory", EntityID: t.mv.MemID, VerID: newVerID, Op: "rollback",
				}); err != nil {
					return err
				}
			}
		}

		derived, derivedMems, err := findDerivedMemoriesTx(ctx, tx, revokedVerIDs)
		if err != nil {
			return err
		}
		affectedMems := append(append([]string(nil), revokedMemIDs...), derivedMems...)
		lost, err := invalidateInjectedSessionsTx(ctx, tx, affectedMems)
		if err != nil {
			return err
		}
		out.Revoked = revokedMemIDs
		out.DerivedWarnings = derived
		out.LostSessions = lost
		if s.OnPublished != nil { if err := s.OnPublished(ctx, tx); err != nil { return err } }
		return tx.InsertDecision(ctx, store.Decision{
			At: now, Module: "07", SubjectType: "batch", SubjectID: batID,
			Outcome: "revoked", Reason: "MEM_BATCH_REVOKED",
			Detail: map[string]any{"maint_bat": maintBatID, "revoked": len(revokedMemIDs), "skipped": len(moved), "derived": derived, "reason": reason},
		})
	})
	return out, err
}

// findDerivedMemoriesTx 同时检查持久化合并血缘（memory_versions.merged_from_json）与 source_links(source_type='memory_ver')，
// 返回依赖被撤销源版本的派生版本 ID 与对应记忆实体 ID，供维护告警与受影响会话重建使用（MR-05 / M-C09）。
func findDerivedMemoriesTx(ctx context.Context, tx *store.Tx, verIDs []string) ([]string, []string, error) {
	if len(verIDs) == 0 {
		return nil, nil, nil
	}
	verSet := make(map[string]bool, len(verIDs))
	for _, v := range verIDs {
		verSet[v] = true
	}
	var outVers []string
	var outMems []string
	addDerived := func(verID, memID string) {
		if verID != "" && !slices.Contains(outVers, verID) {
			outVers = append(outVers, verID)
		}
		if memID != "" && !slices.Contains(outMems, memID) {
			outMems = append(outMems, memID)
		}
	}
	// 1. 检查 memory_versions.merged_from_json（合并写入持久化血缘）
	mergedVers, err := store.List[store.MemoryVersion](ctx, tx, "", 0, "merged_from_json <> '' AND merged_from_json <> '[]'")
	if err != nil {
		return nil, nil, err
	}
	for _, mv := range mergedVers {
		if mv.Op == "delete" {
			continue
		}
		for _, ref := range mv.MergedFrom {
			if verSet[ref.VerID] {
				addDerived(mv.VerID, mv.MemID)
				break
			}
		}
	}
	// 2. 兼容检查 source_links(source_type='memory_ver')
	lks, err := store.List[store.SourceLink](ctx, tx, "", 0, "source_type = ? AND source_ref IN ?", "memory_ver", verIDs)
	if err != nil {
		return nil, nil, err
	}
	for _, lk := range lks {
		if lk.OwnerType != "memory_ver" {
			continue
		}
		memID := ""
		mv, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id = ?", lk.OwnerID)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			memID = mv.MemID
		}
		addDerived(lk.OwnerID, memID)
	}
	return outVers, outMems, nil
}

func invalidateInjectedSessionsTx(ctx context.Context, tx *store.Tx, memIDs []string) (int, error) {
	if len(memIDs) == 0 {
		return 0, nil
	}
	injs, err := store.List[store.Injection](ctx, tx, "", 0, "kind IN ? AND item_key IN ?", []string{"memory", "private_memory"}, memIDs)
	if err != nil || len(injs) == 0 {
		return 0, err
	}
	sesSet := map[string]bool{}
	var sesIDs []string
	for _, x := range injs {
		if x.SesID != "" && !sesSet[x.SesID] {
			sesSet[x.SesID] = true
			sesIDs = append(sesIDs, x.SesID)
		}
	}
	if len(sesIDs) == 0 {
		return 0, nil
	}
	n, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "lost"}, "ses_id IN ? AND state = ?", sesIDs, "active")
	return int(n), err
}
