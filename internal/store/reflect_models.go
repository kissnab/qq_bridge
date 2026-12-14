package store

import (
	"encoding/json"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

type EpisodeVersion struct {
	VerID            string          `gorm:"column:ver_id;primaryKey"`
	EpID             string          `gorm:"column:ep_id"`
	BatID            string          `gorm:"column:bat_id"`
	BaseVerID        string          `gorm:"column:base_ver_id"`
	Op               string          `gorm:"column:op"`
	Chat             core.ChatKey    `gorm:"column:chat"`
	SesID            string          `gorm:"column:ses_id"`
	FromSeq          int64           `gorm:"column:from_seq"`
	ToSeq            int64           `gorm:"column:to_seq"`
	BasisPos         int64           `gorm:"column:basis_pos"`
	FromTime         time.Time       `gorm:"column:from_time;serializer:millis"`
	ToTime           time.Time       `gorm:"column:to_time;serializer:millis"`
	MsgCount         int             `gorm:"column:msg_count"`
	Model            string          `gorm:"column:model"`
	Summary          string          `gorm:"column:summary"`
	Topics           []string        `gorm:"column:topics_json;serializer:json"`
	Speakers         []string        `gorm:"column:speakers_json;serializer:json"`
	CreatedAt        time.Time       `gorm:"column:created_at;serializer:millis"`
}

func (EpisodeVersion) TableName() string {
	return "episode_versions"
}

type Episode struct {
	EpID             string          `gorm:"column:ep_id;primaryKey"`
	VerID            string          `gorm:"column:ver_id"`
	Chat             core.ChatKey    `gorm:"column:chat"`
	SesID            string          `gorm:"column:ses_id"`
	FromSeq          int64           `gorm:"column:from_seq"`
	ToSeq            int64           `gorm:"column:to_seq"`
	BasisPos         int64           `gorm:"column:basis_pos"`
	FromTime         time.Time       `gorm:"column:from_time;serializer:millis"`
	ToTime           time.Time       `gorm:"column:to_time;serializer:millis"`
	MsgCount         int             `gorm:"column:msg_count"`
	Summary          string          `gorm:"column:summary"`
	Topics           []string        `gorm:"column:topics_json;serializer:json"`
	Speakers         []string        `gorm:"column:speakers_json;serializer:json"`
	ReflectedDay     string          `gorm:"column:reflected_day"`
	Deleted          bool            `gorm:"column:deleted"`
	CreatedAt        time.Time       `gorm:"column:created_at;serializer:millis"`
	UpdatedAt        time.Time       `gorm:"column:updated_at;serializer:millis"`
}

func (Episode) TableName() string {
	return "episodes"
}

type MindDocVersion struct {
	VerID            string          `gorm:"column:ver_id;primaryKey"`
	DocID            string          `gorm:"column:doc_id"`
	DocKind          string          `gorm:"column:doc_kind"`
	BatID            string          `gorm:"column:bat_id"`
	TcID             string          `gorm:"column:tc_id"`
	BaseVerID        string          `gorm:"column:base_ver_id"`
	Op               string          `gorm:"column:op"`
	Content          string          `gorm:"column:content"`
	DeltaText        string          `gorm:"column:delta_text"`
	ChangeNote       string          `gorm:"column:change_note"`
	RiskFlags        []string        `gorm:"column:risk_flags;serializer:json"`
	CreatedAt        time.Time       `gorm:"column:created_at;serializer:millis"`
}

func (MindDocVersion) TableName() string {
	return "mind_doc_versions"
}

type MindDoc struct {
	DocID            string          `gorm:"column:doc_id;primaryKey"`
	DocKind          string          `gorm:"column:doc_kind"`
	VerID            string          `gorm:"column:ver_id"`
	Content          string          `gorm:"column:content"`
	UpdatedBat       string          `gorm:"column:updated_bat"`
	UpdatedAt        time.Time       `gorm:"column:updated_at;serializer:millis"`
}

func (MindDoc) TableName() string {
	return "mind_docs"
}

type MindExportState struct {
	ID               int64           `gorm:"column:id;primaryKey"`
	CurrentRev       int64           `gorm:"column:current_rev"`
	ExportedRev      int64           `gorm:"column:exported_rev"`
	LastExportedAt   time.Time       `gorm:"column:last_exported_at;serializer:millis"`
	LastError        string          `gorm:"column:last_error"`
}

func (MindExportState) TableName() string {
	return "mind_export_state"
}

type ReflectionRun struct {
	BusinessDay string `gorm:"column:business_day"`
	TriggerKind string `gorm:"column:trigger_kind"`
	RunID string `gorm:"column:run_id;primaryKey"`
	PrevCutoffAt     time.Time       `gorm:"column:prev_cutoff_at;serializer:millis"`
	CutoffAt         time.Time       `gorm:"column:cutoff_at;serializer:millis"`
	CutoffSeq        int64           `gorm:"column:cutoff_seq"`
	SnapshotFrozen   bool            `gorm:"column:snapshot_frozen"`
	InputSnapshot    json.RawMessage `gorm:"column:input_snapshot_json;serializer:json"`
	MemoriesConsumed int             `gorm:"column:memories_consumed"`
	WakID            string          `gorm:"column:wak_id"`
	BatID            string          `gorm:"column:bat_id"`
	State            string          `gorm:"column:state"`
	Scale            string          `gorm:"column:scale"`
	Retries          int             `gorm:"column:retries"`
	ErrorText        string          `gorm:"column:error_text"`
	StartedAt        time.Time       `gorm:"column:started_at;serializer:millis"`
	FinishedAt       time.Time       `gorm:"column:finished_at;serializer:millis"`
}

func (ReflectionRun) TableName() string {
	return "reflection_runs"
}

type DailyStat struct {
	Day              string          `gorm:"column:day;primaryKey"`
	MsgsReceived     int64           `gorm:"column:msgs_received"`
	MsgsSent         int64           `gorm:"column:msgs_sent"`
	WakesSucceeded   int64           `gorm:"column:wakes_succeeded"`
	WakesAbandoned   int64           `gorm:"column:wakes_abandoned"`
	ImagesViewed     int64           `gorm:"column:images_viewed"`
	MemoriesCreated  int64           `gorm:"column:memories_created"`
	MemoriesUpdated  int64           `gorm:"column:memories_updated"`
	MemoriesDeleted  int64           `gorm:"column:memories_deleted"`
	EpisodesCreated  int64           `gorm:"column:episodes_created"`
	SelfDocUpdated   int64           `gorm:"column:self_doc_updated"`
	InputTokens      int64           `gorm:"column:input_tokens"`
	OutputTokens     int64           `gorm:"column:output_tokens"`
	AlertsOpened     int64           `gorm:"column:alerts_opened"`
	GeneratedAt      time.Time       `gorm:"column:generated_at;serializer:millis"`
}

func (DailyStat) TableName() string {
	return "daily_stats"
}
