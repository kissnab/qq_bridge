package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// EntityHead 是所有可版本化实体的当前已发布版本指针（07 §2.1）。
type EntityHead struct {
	EntityType string    `gorm:"column:entity_type;primaryKey"`
	EntityID   string    `gorm:"column:entity_id;primaryKey"`
	VerID      string    `gorm:"column:ver_id"`
	Deleted    bool      `gorm:"column:deleted"`
	UpdatedAt  time.Time `gorm:"column:updated_at;serializer:millis"`
	UpdatedBat string    `gorm:"column:updated_bat"`
}

func (EntityHead) TableName() string { return "entity_heads" }

// BatchEntity 是批次对实体的读取/修改基线（07 §2.1）。
type BatchEntity struct {
	BatID       string `gorm:"column:bat_id;primaryKey"`
	EntityType  string `gorm:"column:entity_type;primaryKey"`
	EntityID    string `gorm:"column:entity_id;primaryKey"`
	BaseVerID   string `gorm:"column:base_ver_id"`
	StagedVerID string `gorm:"column:staged_ver_id"`
	Op          string `gorm:"column:op"`
}

func (BatchEntity) TableName() string { return "batch_entities" }

// BatchEntityOp 是单次工具调用的暂存前快照，用于调用级精确回滚（MR-03 / 07 §2.1）。
type BatchEntityOp struct {
	ID              int64     `gorm:"column:id;primaryKey;autoIncrement"`
	BatID           string    `gorm:"column:bat_id"`
	TcID            string    `gorm:"column:tc_id"`
	EntityType      string    `gorm:"column:entity_type"`
	EntityID        string    `gorm:"column:entity_id"`
	PrevExisted     bool      `gorm:"column:prev_existed"`
	PrevBaseVerID   string    `gorm:"column:prev_base_ver_id"`
	PrevStagedVerID string    `gorm:"column:prev_staged_ver_id"`
	PrevOp          string    `gorm:"column:prev_op"`
	NewStagedVerID  string    `gorm:"column:new_staged_ver_id"`
	NewOp           string    `gorm:"column:new_op"`
	CreatedAt       time.Time `gorm:"column:created_at;serializer:millis"`
}

func (BatchEntityOp) TableName() string { return "batch_entity_ops" }

// EntityPublish 是不可变发布流水表（MR-07 / 07 §2.1）。
type EntityPublish struct {
	PubSeq      int64     `gorm:"column:pub_seq;primaryKey;autoIncrement"`
	BatID       string    `gorm:"column:bat_id"`
	PublishedAt time.Time `gorm:"column:published_at;serializer:millis"`
	EntityType  string    `gorm:"column:entity_type"`
	EntityID    string    `gorm:"column:entity_id"`
	VerID       string    `gorm:"column:ver_id"`
	Op          string    `gorm:"column:op"`
}

func (EntityPublish) TableName() string { return "entity_publishes" }

// MergedRef 记录复盘合并时的源记忆与版本。
type MergedRef struct {
	MemID string `json:"mem_id"`
	VerID string `json:"ver_id"`
}

// MemoryVersion 是 memory_versions 表的一行（07 §2.2）。
type MemoryVersion struct {
	VerID              string          `gorm:"column:ver_id;primaryKey"`
	MemID              string          `gorm:"column:mem_id"`
	BatID              string          `gorm:"column:bat_id"`
	TcID               string          `gorm:"column:tc_id"`
	BaseVerID          string          `gorm:"column:base_ver_id"`
	Op                 string          `gorm:"column:op"`
	Category           string          `gorm:"column:category"`
	EvidenceKind       string          `gorm:"column:evidence_kind"`
	Provider           core.PersonKey  `gorm:"column:provider"`
	Subjects           []string        `gorm:"column:subjects_json;serializer:json"`
	SourceChat         core.ChatKey    `gorm:"column:source_chat"`
	Visibility         string          `gorm:"column:visibility"`
	Tier               string          `gorm:"column:tier"`
	ExpiresAt          int64           `gorm:"column:expires_at"` // UTC 毫秒，0 表示永不过期
	DisclosureLevel    string          `gorm:"column:disclosure_level"`
	SharedContent      string          `gorm:"column:shared_content"`
	ApprovedByProvider bool            `gorm:"column:approved_by_provider"`
	Scope              json.RawMessage `gorm:"column:scope_json;serializer:json"`
	BasisPos           int64           `gorm:"column:basis_pos"`
	Title              string          `gorm:"column:title"`
	Content            string          `gorm:"column:content"`
	Tags               []string        `gorm:"column:tags_json;serializer:json"`
	Confidence         float64         `gorm:"column:confidence"`
	MergedFrom         []MergedRef     `gorm:"column:merged_from_json;serializer:json"`
	RevokeReason       string          `gorm:"column:revoke_reason"`
	CreatedAt          time.Time       `gorm:"column:created_at;serializer:millis"`
}

func (MemoryVersion) TableName() string { return "memory_versions" }

// Memory 是 memories 表的当前已发布快照（07 §2.2）。
type Memory struct {
	MemID              string          `gorm:"column:mem_id;primaryKey"`
	VerID              string          `gorm:"column:ver_id"`
	Category           string          `gorm:"column:category"`
	EvidenceKind       string          `gorm:"column:evidence_kind"`
	Provider           core.PersonKey  `gorm:"column:provider"`
	Subjects           []string        `gorm:"column:subjects_json;serializer:json"`
	SourceChat         core.ChatKey    `gorm:"column:source_chat"`
	Visibility         string          `gorm:"column:visibility"`
	Tier               string          `gorm:"column:tier"`
	ExpiresAt          int64           `gorm:"column:expires_at"` // UTC 毫秒，0 表示永不过期
	DisclosureLevel    string          `gorm:"column:disclosure_level"`
	SharedContent      string          `gorm:"column:shared_content"`
	ApprovedByProvider bool            `gorm:"column:approved_by_provider"`
	Scope              json.RawMessage `gorm:"column:scope_json;serializer:json"`
	BasisPos           int64           `gorm:"column:basis_pos"`
	Title              string          `gorm:"column:title"`
	Content            string          `gorm:"column:content"`
	Tags               []string        `gorm:"column:tags_json;serializer:json"`
	Confidence         float64         `gorm:"column:confidence"`
	Deleted            bool            `gorm:"column:deleted"`
	CreatedAt          time.Time       `gorm:"column:created_at;serializer:millis"`
	UpdatedAt          time.Time       `gorm:"column:updated_at;serializer:millis"`
}

func (Memory) TableName() string { return "memories" }

// SourceLink 是 source_links 表的一行（07 §2.3）。
type SourceLink struct {
	OwnerType  string         `gorm:"column:owner_type;primaryKey"`
	OwnerID    string         `gorm:"column:owner_id;primaryKey"`
	SourceType string         `gorm:"column:source_type;primaryKey"`
	SourceRef  string         `gorm:"column:source_ref;primaryKey"`
	Provider   core.PersonKey `gorm:"column:provider"`
	SourceChat core.ChatKey   `gorm:"column:source_chat"`
	Visibility string         `gorm:"column:visibility"`
	Position   int64          `gorm:"column:position"`
}

func (SourceLink) TableName() string { return "source_links" }

// GrantRequest 是待确认公开授权单（MR-02 / 07 §2.4）。
type GrantRequest struct {
	ReqID          string         `gorm:"column:req_id;primaryKey"`
	ConfirmCode    string         `gorm:"column:confirm_code"`
	ConfirmChat    core.ChatKey   `gorm:"column:confirm_chat"`
	Provider       core.PersonKey `gorm:"column:provider"`
	MemID          string         `gorm:"column:mem_id"`
	MemVerID       string         `gorm:"column:mem_ver_id"`
	CoveredSources []string       `gorm:"column:covered_sources;serializer:json"`
	TargetScope    string         `gorm:"column:target_scope"`
	TargetChat     core.ChatKey   `gorm:"column:target_chat"`
	ConfirmAttID   string         `gorm:"column:confirm_att_id"`
	ConfirmMsgSeq  int64          `gorm:"column:confirm_msg_seq"`
	State          string         `gorm:"column:state"`
	ExpiresAt      time.Time      `gorm:"column:expires_at;serializer:millis"`
	CreatedAt      time.Time      `gorm:"column:created_at;serializer:millis"`
}

func (GrantRequest) TableName() string { return "grant_requests" }

// Grant 是公开授权记录（07 §2.4）。
type Grant struct {
	GrantID          string         `gorm:"column:grant_id;primaryKey"`
	ReqID            string         `gorm:"column:req_id"`
	MemID            string         `gorm:"column:mem_id"`
	MemVerID         string         `gorm:"column:mem_ver_id"`
	CoveredSources   []string       `gorm:"column:covered_sources;serializer:json"`
	Provider         core.PersonKey `gorm:"column:provider"`
	Action           string         `gorm:"column:action"`
	TargetScope      string         `gorm:"column:target_scope"`
	TargetChat       core.ChatKey   `gorm:"column:target_chat"`
	EvidenceSeq      int64          `gorm:"column:evidence_seq"`
	EvidenceChat     core.ChatKey   `gorm:"column:evidence_chat"`
	EvidenceTextHash string         `gorm:"column:evidence_text_hash"`
	CreatedAt        time.Time      `gorm:"column:created_at;serializer:millis"`
	AttID            string         `gorm:"column:att_id"`
}

func (Grant) TableName() string { return "grants" }

// MemoryVector 是 memory_vectors 表的一行（07 §2.5）。
type MemoryVector struct {
	TargetType string    `gorm:"column:target_type;primaryKey"`
	TargetID   string    `gorm:"column:target_id;primaryKey"`
	VerID      string    `gorm:"column:ver_id"`
	Model      string    `gorm:"column:model;primaryKey"`
	Dim        int       `gorm:"column:dim"`
	VecBlob    []byte    `gorm:"column:vec_blob"`
	CreatedAt  time.Time `gorm:"column:created_at;serializer:millis"`
}

func (MemoryVector) TableName() string { return "memory_vectors" }

// MemoryAccess 是 memory_access 审计记录（07 §2.6）。
type MemoryAccess struct {
	ID         int64        `gorm:"column:id;primaryKey;autoIncrement"`
	At         time.Time    `gorm:"column:at;serializer:millis"`
	AttID      string       `gorm:"column:att_id"`
	TcID       string       `gorm:"column:tc_id"`
	Chat       core.ChatKey `gorm:"column:chat"`
	MemID      string       `gorm:"column:mem_id"`
	VerID      string       `gorm:"column:ver_id"`
	Outcome    string       `gorm:"column:outcome"`
	ReasonCode string       `gorm:"column:reason_code"`
	ScoreFTS   float64      `gorm:"column:score_fts"`
	ScoreVec   float64      `gorm:"column:score_vec"`
	ScoreFinal float64      `gorm:"column:score_final"`
}

func (MemoryAccess) TableName() string { return "memory_access" }

// SelfNoteVersion 是 self_note_versions 表的一行（07 §2.7）。
type SelfNoteVersion struct {
	VerID      string       `gorm:"column:ver_id;primaryKey"`
	NoteID     string       `gorm:"column:note_id"`
	BatID      string       `gorm:"column:bat_id"`
	TcID       string       `gorm:"column:tc_id"`
	BaseVerID  string       `gorm:"column:base_ver_id"`
	Op         string       `gorm:"column:op"`
	SourceChat core.ChatKey `gorm:"column:source_chat"`
	BasisPos   int64        `gorm:"column:basis_pos"`
	Content    string       `gorm:"column:content"`
	Status     string       `gorm:"column:status"`
	CreatedAt  time.Time    `gorm:"column:created_at;serializer:millis"`
}

func (SelfNoteVersion) TableName() string { return "self_note_versions" }

// SelfNote 是 self_notes 表的一行（07 §2.7）。
type SelfNote struct {
	NoteID     string       `gorm:"column:note_id;primaryKey"`
	VerID      string       `gorm:"column:ver_id"`
	SourceChat core.ChatKey `gorm:"column:source_chat"`
	BasisPos   int64        `gorm:"column:basis_pos"`
	Content    string       `gorm:"column:content"`
	Status     string       `gorm:"column:status"`
	Deleted    bool         `gorm:"column:deleted"`
	CreatedAt  time.Time    `gorm:"column:created_at;serializer:millis"`
	UpdatedAt  time.Time    `gorm:"column:updated_at;serializer:millis"`
}

func (SelfNote) TableName() string { return "self_notes" }

// IndexMemoryText 在写事务中更新 memories_fts 的全文索引（复用 Bigrams）。
func (t *Tx) IndexMemoryText(ctx context.Context, memID, text string) error {
	if err := t.q(ctx).Exec(`DELETE FROM memories_fts WHERE mem_id = ?`, memID).Error; err != nil {
		return err
	}
	tokens := Bigrams(text)
	if tokens == "" {
		return nil
	}
	return t.q(ctx).Exec(`INSERT INTO memories_fts(mem_id, tokens) VALUES (?, ?)`, memID, tokens).Error
}

// UnindexMemoryText 在写事务中移除 memories_fts 的全文索引。
func (t *Tx) UnindexMemoryText(ctx context.Context, memID string) error {
	return t.q(ctx).Exec(`DELETE FROM memories_fts WHERE mem_id = ?`, memID).Error
}

// MemoryFTSHit 是 memories_fts 召回的单条命中。
type MemoryFTSHit struct {
	MemID string
	Rank  float64 // SQLite FTS5 bm25() 返回负值，越小越相关
}

// SearchMemoriesFTS 用 Bigrams 召回匹配查询词的已发布记忆 ID。
// 采用 OR 匹配以支持多词短语召回，并在应用层结合词元覆盖度计算归一化分。
func SearchMemoriesFTS(ctx context.Context, q Querier, query string, limit int) ([]MemoryFTSHit, error) {
	terms := strings.Fields(Bigrams(query))
	if len(terms) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(terms))
	quoted := make([]string, 0, len(terms))
	for _, s := range terms {
		if seen[s] {
			continue
		}
		seen[s] = true
		quoted = append(quoted, `"`+strings.ReplaceAll(s, `"`, `""`)+`"`)
		if len(quoted) >= 24 {
			break
		}
	}
	if limit <= 0 {
		limit = 24
	}
	var rows []struct {
		MemID string  `gorm:"column:mem_id"`
		Rank  float64 `gorm:"column:rank"`
	}
	err := q.gormDB(ctx).Raw(`SELECT f.mem_id, bm25(memories_fts) AS rank
		FROM memories_fts f
		JOIN memories m ON m.mem_id = f.mem_id
		WHERE memories_fts MATCH ? AND m.deleted = 0
		ORDER BY rank ASC
		LIMIT ?`, strings.Join(quoted, " OR "), limit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]MemoryFTSHit, len(rows))
	for i, r := range rows {
		out[i] = MemoryFTSHit{MemID: r.MemID, Rank: r.Rank}
	}
	return out, nil
}
