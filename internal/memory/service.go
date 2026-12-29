// Package memory 实现 07-记忆与向量：记忆与想法便签的暂存/发布/回滚、混合检索、两步公开授权与维护撤销。
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// 写工具与业务错误码。
var (
	ErrWriteFenced          = errors.New("TOOL_WRITE_FENCED")
	ErrTargetForbidden      = errors.New("MEM_TARGET_FORBIDDEN")
	ErrConfirmChatForbidden = errors.New("GRANT_CONFIRM_CHAT_FORBIDDEN")
	ErrGrantNotConfirmed    = errors.New("GRANT_NOT_CONFIRMED")
	ErrGrantInvalidEvidence = errors.New("GRANT_INVALID_EVIDENCE")
)

// ConflictItem 描述发布或撤销时检测到的单条实体版本冲突。
type ConflictItem struct {
	EntityType string
	EntityID   string
	Expected   string
	Actual     string
	ActualBat  string
}

// ConflictError 表示发布或撤销时检测到前移冲突（00 §5.5 / MR-05）。
type ConflictError struct {
	Items []ConflictItem
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("MEM_CONFLICT: %d 个实体版本已前移", len(e.Items))
}

// WriteFence 在同一写事务内校验批次与工具调用仍处于允许写入状态（MR-03 / 07 §5.1）。
type WriteFence func(ctx context.Context, tx *store.Tx, tcID string) error

// Config 是记忆服务的检索与阈值配置。
type Config struct {
	FTSThreshold             float64
	VecThreshold             float64
	SpeakerTopicFTSThreshold float64
	SpeakerTopicVecThreshold float64
	GrantRequestTTL          time.Duration
}

// DefaultConfig 返回 07 §4.2 的初始值。
func DefaultConfig() Config {
	return Config{
		FTSThreshold:             0.15,
		VecThreshold:             0.58,
		SpeakerTopicFTSThreshold: 0.22,
		SpeakerTopicVecThreshold: 0.62,
		GrantRequestTTL:          30 * time.Minute,
	}
}

// ConfigFromEmbedding 从 config.EmbeddingConfig 构造记忆服务配置。
func ConfigFromEmbedding(ec config.EmbeddingConfig) Config {
	c := DefaultConfig()
	if ec.FTSThreshold > 0 {
		c.FTSThreshold = ec.FTSThreshold
	}
	if ec.VecThreshold > 0 {
		c.VecThreshold = ec.VecThreshold
	}
	if ec.SpeakerTopicFTSThreshold > 0 {
		c.SpeakerTopicFTSThreshold = ec.SpeakerTopicFTSThreshold
	}
	if ec.SpeakerTopicVecThreshold > 0 {
		c.SpeakerTopicVecThreshold = ec.SpeakerTopicVecThreshold
	}
	return c
}

// Service 是记忆与公开授权的核心业务服务。
type Service struct {
	PublishPlanTx func(context.Context, *store.Tx, store.BatchEntity, time.Time) error
	PublishAttentionTx func(context.Context, *store.Tx, store.BatchEntity, time.Time) error
	OnPublished func(context.Context, *store.Tx) error
	db    *store.DB
	cfg   Config
	clock core.Clock
	log   *slog.Logger
	vis   *visibility.Checker
	embed *EmbedClient
}

// New 创建记忆服务。embed 可为 nil（纯 FTS5 模式）。
func New(db *store.DB, cfg Config, embed *EmbedClient, clock core.Clock, log *slog.Logger) *Service {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	if cfg.FTSThreshold <= 0 {
		cfg.FTSThreshold = 0.15
	}
	if cfg.VecThreshold <= 0 {
		cfg.VecThreshold = 0.58
	}
	if cfg.SpeakerTopicFTSThreshold <= 0 {
		cfg.SpeakerTopicFTSThreshold = 0.22
	}
	if cfg.SpeakerTopicVecThreshold <= 0 {
		cfg.SpeakerTopicVecThreshold = 0.62
	}
	if cfg.GrantRequestTTL <= 0 {
		cfg.GrantRequestTTL = 30 * time.Minute
	}
	var emb visibility.Embedder
	if embed != nil && embed.Enabled() {
		emb = embed
	}
	vis := visibility.NewChecker(visibility.Config{
		SpeakerTopicFTSThreshold: cfg.SpeakerTopicFTSThreshold,
		SpeakerTopicVecThreshold: cfg.SpeakerTopicVecThreshold,
	}, emb)
	return &Service{db: db, cfg: cfg, clock: clock, log: log.With("module", "07"), vis: vis, embed: embed}
}

// Checker 返回底层可见性检查器（供外部或测试复用）。
func (s *Service) Checker() *visibility.Checker {
	if s == nil {
		return nil
	}
	return s.vis
}

// DefaultWriteFence 返回标准的单写事务写栅栏（MR-03）：
// 1. 校验 change_batches(bat_id).state == 'open'；
// 2. 若 tcID 非空，校验 tool_calls(tc_id).status == 'running'。
func DefaultWriteFence(batID string) WriteFence {
	return func(ctx context.Context, tx *store.Tx, tcID string) error {
		if batID == "" {
			return fmt.Errorf("%w: 缺少批次号", ErrWriteFenced)
		}
		bat, ok, err := store.Get[store.Batch](ctx, tx, "bat_id = ?", batID)
		if err != nil {
			return err
		}
		if !ok || bat.State != "open" {
			return fmt.Errorf("%w: 批次已关闭或不存在", ErrWriteFenced)
		}
		if tcID != "" {
			tc, ok, err := store.Get[store.ToolCall](ctx, tx, "tc_id = ?", tcID)
			if err != nil {
				return err
			}
			if !ok || tc.Status != "running" {
				return fmt.Errorf("%w: 工具调用已结束或被取消", ErrWriteFenced)
			}
		}
		return nil
	}
}

// StageEntityOp 在修改 batch_entities 前记录调用前快照到 batch_entity_ops，再更新 batch_entities（MR-03）。
func StageEntityOp(ctx context.Context, tx *store.Tx, batID, tcID, entityType, entityID, baseVerID, stagedVerID, op string, now time.Time) error {
	prev, existed, err := store.Get[store.BatchEntity](ctx, tx, "bat_id = ? AND entity_type = ? AND entity_id = ?", batID, entityType, entityID)
	if err != nil {
		return err
	}
	opRow := store.BatchEntityOp{
		BatID:          batID,
		TcID:           tcID,
		EntityType:     entityType,
		EntityID:       entityID,
		PrevExisted:    existed,
		NewStagedVerID: stagedVerID,
		NewOp:          op,
		CreatedAt:      now,
	}
	if existed {
		opRow.PrevBaseVerID = prev.BaseVerID
		opRow.PrevStagedVerID = prev.StagedVerID
		opRow.PrevOp = prev.Op
		// 保留该批次最初读取的基线 base_ver_id
		baseVerID = prev.BaseVerID
	}
	if err := store.Insert(ctx, tx, &opRow); err != nil {
		return err
	}
	if existed {
		_, err = store.Update[store.BatchEntity](ctx, tx, map[string]any{
			"staged_ver_id": stagedVerID,
			"op":            op,
		}, "bat_id = ? AND entity_type = ? AND entity_id = ?", batID, entityType, entityID)
		return err
	}
	be := store.BatchEntity{
		BatID:       batID,
		EntityType:  entityType,
		EntityID:    entityID,
		BaseVerID:   baseVerID,
		StagedVerID: stagedVerID,
		Op:          op,
	}
	return store.Insert(ctx, tx, &be)
}

// RollbackToolCall 按 batch_entity_ops(bat_id, tc_id) 倒序精确回滚单次工具调用的暂存（MR-03）。
func (s *Service) RollbackToolCall(ctx context.Context, batID, tcID string) error {
	if batID == "" || tcID == "" {
		return nil
	}
	return s.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		return RollbackToolCallTx(ctx, tx, batID, tcID)
	})
}

// RollbackToolCallTx 在已有写事务内执行单次工具调用的精确回滚（MR-03）。
func RollbackToolCallTx(ctx context.Context, tx *store.Tx, batID, tcID string) error {
	if batID == "" || tcID == "" {
		return nil
	}
	ops, err := store.List[store.BatchEntityOp](ctx, tx, "id DESC", 0, "bat_id = ? AND tc_id = ?", batID, tcID)
	if err != nil {
		return err
	}
	for _, op := range ops {
		if op.PrevExisted {
			if _, err := store.Update[store.BatchEntity](ctx, tx, map[string]any{
				"base_ver_id":   op.PrevBaseVerID,
				"staged_ver_id": op.PrevStagedVerID,
				"op":            op.PrevOp,
			}, "bat_id = ? AND entity_type = ? AND entity_id = ?", op.BatID, op.EntityType, op.EntityID); err != nil {
				return err
			}
		} else {
			if _, err := store.Delete[store.BatchEntity](ctx, tx, "bat_id = ? AND entity_type = ? AND entity_id = ?", op.BatID, op.EntityType, op.EntityID); err != nil {
				return err
			}
		}
	}
	if _, err := store.Delete[store.BatchEntityOp](ctx, tx, "bat_id = ? AND tc_id = ?", batID, tcID); err != nil {
		return err
	}
	if _, err := store.Delete[store.PlanContactItem](ctx, tx, "ver_id IN (SELECT ver_id FROM plan_versions WHERE bat_id=? AND tc_id=?)", batID, tcID); err != nil {
		return err
	}
	if _, err := store.Delete[store.PlanVersion](ctx, tx, "bat_id=? AND tc_id=?", batID, tcID); err != nil {
		return err
	}
	// 删除该 tc_id 产生的 memory_versions 与 source_links
	mvs, err := store.List[store.MemoryVersion](ctx, tx, "", 0, "bat_id = ? AND tc_id = ?", batID, tcID)
	if err != nil {
		return err
	}
	if len(mvs) > 0 {
		verIDs := make([]string, len(mvs))
		for i, mv := range mvs {
			verIDs[i] = mv.VerID
		}
		if _, err := store.Delete[store.SourceLink](ctx, tx, "owner_type = ? AND owner_id IN ?", "memory_ver", verIDs); err != nil {
			return err
		}
		if _, err := store.Delete[store.MemoryVersion](ctx, tx, "ver_id IN ?", verIDs); err != nil {
			return err
		}
	}
	if _, err := store.Delete[store.SourceLink](ctx, tx, "owner_type='mind_doc_ver' AND owner_id IN (SELECT ver_id FROM mind_doc_versions WHERE bat_id=? AND tc_id=?)", batID, tcID); err != nil {
		return err
	}
	if _, err := store.Delete[store.MindDocVersion](ctx, tx, "bat_id=? AND tc_id=?", batID, tcID); err != nil {
		return err
	}
	if _, err := store.Update[store.PersonFamiliarityEvent](ctx, tx, map[string]any{"state": "discarded"},
		"bat_id=? AND tc_id=? AND state='staged'", batID, tcID); err != nil {
		return err
	}
	// 删除该 tc_id 产生的 self_note_versions
	if _, err := store.Delete[store.SelfNoteVersion](ctx, tx, "bat_id = ? AND tc_id = ?", batID, tcID); err != nil {
		return err
	}
	return nil
}

// PublishBatchTx 在唤醒发布事务中原子发布本批次暂存的记忆与想法便签（00 §5.3、07 §2.1）。
func (s *Service) PublishBatchTx(ctx context.Context, tx *store.Tx, batID string, now time.Time) (int, error) {
	n, err := s.PublishEntitiesTx(ctx, tx, batID, now)
	if err == nil && n > 0 && s.OnPublished != nil {
		err = s.OnPublished(ctx, tx)
	}
	return n, err
}

// PublishEntitiesTx 共用写栅栏、版本冲突检查。复盘调用方负责同事务内投影文档及安排导出。
func (s *Service) PublishEntitiesTx(ctx context.Context, tx *store.Tx, batID string, now time.Time) (int, error) {
	if batID == "" {
		return 0, nil
	}
	ents, err := store.List[store.BatchEntity](ctx, tx, "entity_type, entity_id", 0, "bat_id = ? AND entity_type IN ?", batID, []string{"memory", "self_note", "mind_doc", "attention", "plan"})
	if err != nil || len(ents) == 0 {
		return 0, err
	}
	// 0. 写栅栏完整性检查（MR-03 / M-C08）：若存在仍处于 running 的工具调用写入了本批次暂存，拒绝发布
	ops, err := store.List[store.BatchEntityOp](ctx, tx, "id ASC", 0, "bat_id = ?", batID)
	if err != nil {
		return 0, err
	}
	checkedTC := map[string]bool{}
	for _, op := range ops {
		if op.TcID == "" || checkedTC[op.TcID] {
			continue
		}
		checkedTC[op.TcID] = true
		tc, ok, err := store.Get[store.ToolCall](ctx, tx, "tc_id = ?", op.TcID)
		if err != nil {
			return 0, err
		}
		if !ok || tc.Status == "running" {
			return 0, fmt.Errorf("%w: 批次包含未确认收尾的工具调用 %s", ErrWriteFenced, op.TcID)
		}
	}
	// 1. 冲突检查：所有目标实体的当前 entity_heads.ver_id 必须等于 base_ver_id
	var conflicts []ConflictItem
	for _, be := range ents {
		head, ok, err := store.Get[store.EntityHead](ctx, tx, "entity_type = ? AND entity_id = ?", be.EntityType, be.EntityID)
		if err != nil {
			return 0, err
		}
		actual := ""
		actualBat := ""
		if ok {
			actual = head.VerID
			actualBat = head.UpdatedBat
		}
		if be.BaseVerID != actual {
			conflicts = append(conflicts, ConflictItem{
				EntityType: be.EntityType,
				EntityID:   be.EntityID,
				Expected:   be.BaseVerID,
				Actual:     actual,
				ActualBat:  actualBat,
			})
		}
	}
	if len(conflicts) > 0 {
		return 0, &ConflictError{Items: conflicts}
	}

	// 2. 应用暂存版本到 entity_heads、主表、FTS5 与 entity_publishes
	published := 0
	for _, be := range ents {
		switch be.EntityType {
		case "plan":
			if s.PublishPlanTx == nil {
				return 0, ErrWriteFenced
			}
			if err := s.PublishPlanTx(ctx, tx, be, now); err != nil {
				return 0, err
			}
			published++
		case "attention":
			if s.PublishAttentionTx == nil {
				return 0, ErrWriteFenced
			}
			if err := s.PublishAttentionTx(ctx, tx, be, now); err != nil {
				return 0, err
			}
			published++
		case "memory":
			if err := publishMemoryEntityTx(ctx, tx, batID, be, now); err != nil {
				return 0, err
			}
			published++
		case "self_note":
			if err := publishNoteEntityTx(ctx, tx, batID, be, now); err != nil {
				return 0, err
			}
			published++
		}
	}
	return published, nil
}

func publishMemoryEntityTx(ctx context.Context, tx *store.Tx, batID string, be store.BatchEntity, now time.Time) error {
	mv, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id = ?", be.StagedVerID)
	if err != nil {
		return err
	}
	if !ok || mv.BatID != batID || mv.MemID != be.EntityID {
		return fmt.Errorf("暂存记忆版本不存在：%s", be.StagedVerID)
	}
	return PublishMemoryVersionTx(ctx, tx, mv, now)
}

// PublishMemoryVersionTx 将事务内已写入的版本投影到版本头、主表、全文索引和发布流水。
func PublishMemoryVersionTx(ctx context.Context, tx *store.Tx, mv store.MemoryVersion, now time.Time) error {
	batID := mv.BatID
	deleted := mv.Op == "delete"
	if err := UpsertEntityHeadTx(ctx, tx, "memory", mv.MemID, mv.VerID, deleted, now, batID); err != nil {
		return err
	}
	scope := mv.Scope
	if len(scope) == 0 {
		scope = json.RawMessage(`[]`)
	}
	cur, existed, err := store.Get[store.Memory](ctx, tx, "mem_id = ?", mv.MemID)
	if err != nil {
		return err
	}
	if existed {
		// 管理员可能在暂存后加锁，披露标注不会移动版本头。
		if !deleted && cur.DisclosureLevel == "strict_private" && mv.DisclosureLevel != "strict_private" {
			mv.DisclosureLevel, mv.SharedContent, mv.ApprovedByProvider = "strict_private", "", false
			if _, err := store.Update[store.MemoryVersion](ctx, tx, map[string]any{
				"disclosure_level": mv.DisclosureLevel, "shared_content": "", "approved_by_provider": false,
			}, "ver_id = ?", mv.VerID); err != nil {
				return err
			}
		}
		subJSON, _ := json.Marshal(nonNilStrings(mv.Subjects))
		tagJSON, _ := json.Marshal(nonNilStrings(mv.Tags))
		if _, err := store.Update[store.Memory](ctx, tx, map[string]any{
			"ver_id":               mv.VerID,
			"category":             mv.Category,
			"evidence_kind":        mv.EvidenceKind,
			"provider":             string(mv.Provider),
			"subjects_json":        string(subJSON),
			"source_chat":          string(mv.SourceChat),
			"visibility":           mv.Visibility,
			"tier":                 mv.Tier,
			"expires_at":           mv.ExpiresAt,
			"disclosure_level":     mv.DisclosureLevel,
			"shared_content":       mv.SharedContent,
			"approved_by_provider": mv.ApprovedByProvider,
			"scope_json":           string(scope),
			"basis_pos":            mv.BasisPos,
			"title":                mv.Title,
			"content":              mv.Content,
			"tags_json":            string(tagJSON),
			"confidence":           mv.Confidence,
			"deleted":              deleted,
			"updated_at":           store.Ms(now),
		}, "mem_id = ?", mv.MemID); err != nil {
			return err
		}
	} else {
		row := store.Memory{
			MemID:              mv.MemID,
			VerID:              mv.VerID,
			Category:           mv.Category,
			EvidenceKind:       mv.EvidenceKind,
			Provider:           mv.Provider,
			Subjects:           nonNilStrings(mv.Subjects),
			SourceChat:         mv.SourceChat,
			Visibility:         mv.Visibility,
			Tier:               mv.Tier,
			ExpiresAt:          mv.ExpiresAt,
			DisclosureLevel:    mv.DisclosureLevel,
			SharedContent:      mv.SharedContent,
			ApprovedByProvider: mv.ApprovedByProvider,
			Scope:              scope,
			BasisPos:           mv.BasisPos,
			Title:              mv.Title,
			Content:            mv.Content,
			Tags:               nonNilStrings(mv.Tags),
			Confidence:         mv.Confidence,
			Deleted:            deleted,
			CreatedAt:          mv.CreatedAt,
			UpdatedAt:          now,
		}
		if cur.CreatedAt.IsZero() && row.CreatedAt.IsZero() {
			row.CreatedAt = now
		}
		if err := store.Insert(ctx, tx, &row); err != nil {
			return err
		}
	}
	if deleted {
		if err := tx.UnindexMemoryText(ctx, mv.MemID); err != nil {
			return err
		}
		if _, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND target_id = ?", "memory", mv.MemID); err != nil {
			return err
		}
	} else {
		if err := tx.IndexMemoryText(ctx, mv.MemID, memoryDocText(mv.Title, mv.Content, mv.Tags)); err != nil {
			return err
		}
	}
	pub := store.EntityPublish{
		BatID:       batID,
		PublishedAt: now,
		EntityType:  "memory",
		EntityID:    mv.MemID,
		VerID:       mv.VerID,
		Op:          mv.Op,
	}
	return store.Insert(ctx, tx, &pub)
}

func publishNoteEntityTx(ctx context.Context, tx *store.Tx, batID string, be store.BatchEntity, now time.Time) error {
	nv, ok, err := store.Get[store.SelfNoteVersion](ctx, tx, "ver_id = ?", be.StagedVerID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("暂存想法版本不存在：%s", be.StagedVerID)
	}
	deleted := nv.Op == "delete"
	if err := UpsertEntityHeadTx(ctx, tx, "self_note", nv.NoteID, nv.VerID, deleted, now, batID); err != nil {
		return err
	}
	_, existed, err := store.Get[store.SelfNote](ctx, tx, "note_id = ?", nv.NoteID)
	if err != nil {
		return err
	}
	if existed {
		if _, err := store.Update[store.SelfNote](ctx, tx, map[string]any{
			"ver_id":      nv.VerID,
			"source_chat": string(nv.SourceChat),
			"basis_pos":   nv.BasisPos,
			"content":     nv.Content,
			"status":      nv.Status,
			"deleted":     deleted,
			"updated_at":  store.Ms(now),
		}, "note_id = ?", nv.NoteID); err != nil {
			return err
		}
	} else {
		row := store.SelfNote{
			NoteID:     nv.NoteID,
			VerID:      nv.VerID,
			SourceChat: nv.SourceChat,
			BasisPos:   nv.BasisPos,
			Content:    nv.Content,
			Status:     nv.Status,
			Deleted:    deleted,
			CreatedAt:  nv.CreatedAt,
			UpdatedAt:  now,
		}
		if row.CreatedAt.IsZero() {
			row.CreatedAt = now
		}
		if err := store.Insert(ctx, tx, &row); err != nil {
			return err
		}
	}
	pub := store.EntityPublish{
		BatID:       batID,
		PublishedAt: now,
		EntityType:  "self_note",
		EntityID:    nv.NoteID,
		VerID:       nv.VerID,
		Op:          nv.Op,
	}
	return store.Insert(ctx, tx, &pub)
}

func UpsertEntityHeadTx(ctx context.Context, tx *store.Tx, entityType, entityID, verID string, deleted bool, now time.Time, batID string) error {
	_, existed, err := store.Get[store.EntityHead](ctx, tx, "entity_type = ? AND entity_id = ?", entityType, entityID)
	if err != nil {
		return err
	}
	if existed {
		_, err = store.Update[store.EntityHead](ctx, tx, map[string]any{
			"ver_id":      verID,
			"deleted":     deleted,
			"updated_at":  store.Ms(now),
			"updated_bat": batID,
		}, "entity_type = ? AND entity_id = ?", entityType, entityID)
		return err
	}
	return store.Insert(ctx, tx, &store.EntityHead{
		EntityType: entityType,
		EntityID:   entityID,
		VerID:      verID,
		Deleted:    deleted,
		UpdatedAt:  now,
		UpdatedBat: batID,
	})
}

func memoryDocText(title, content string, tags []string) string {
	parts := make([]string, 0, 2+len(tags))
	if t := strings.TrimSpace(title); t != "" {
		parts = append(parts, t)
	}
	if c := strings.TrimSpace(content); c != "" {
		parts = append(parts, c)
	}
	for _, tg := range tags {
		if tg = strings.TrimSpace(tg); tg != "" {
			parts = append(parts, tg)
		}
	}
	return strings.Join(parts, " ")
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
