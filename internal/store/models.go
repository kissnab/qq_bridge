package store

import (
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

type SessionExposure struct {
	ID         int64        `gorm:"column:id;primaryKey"`
	SesID      string       `gorm:"column:ses_id"`
	AttID      string       `gorm:"column:att_id"`
	SourceType string       `gorm:"column:source_type"`
	SourceRef  string       `gorm:"column:source_ref"`
	SourceVer  string       `gorm:"column:source_ver"`
	SourceChat core.ChatKey `gorm:"column:source_chat"`
	Visibility string       `gorm:"column:visibility"`
	Provider   string       `gorm:"column:provider"`
	CreatedAt  time.Time    `gorm:"column:created_at;serializer:millis"`
}

func (SessionExposure) TableName() string { return "session_exposures" }

type AttentionVersion struct {
	VerID       string       `gorm:"column:ver_id;primaryKey"`
	Chat        core.ChatKey `gorm:"column:chat"`
	BatID       string       `gorm:"column:bat_id"`
	TcID        string       `gorm:"column:tc_id"`
	BaseVerID   string       `gorm:"column:base_ver_id"`
	ChatEpoch   int64        `gorm:"column:chat_epoch"`
	IntervalMin int64        `gorm:"column:interval_min"`
	Note        string       `gorm:"column:note"`
	RequestedAt time.Time    `gorm:"column:requested_at;serializer:millis"`
	SetWak      string       `gorm:"column:set_wak"`
	CreatedAt   time.Time    `gorm:"column:created_at;serializer:millis"`
}

func (AttentionVersion) TableName() string { return "attention_versions" }

type AttentionState struct {
	Chat        core.ChatKey `gorm:"column:chat;primaryKey"`
	VerID       string       `gorm:"column:ver_id"`
	ChatEpoch   int64        `gorm:"column:chat_epoch"`
	IntervalMin int64        `gorm:"column:interval_min"`
	Note        string       `gorm:"column:note"`
	RequestedAt time.Time    `gorm:"column:requested_at;serializer:millis"`
	SetWak      string       `gorm:"column:set_wak"`
	UpdatedBat  string       `gorm:"column:updated_bat"`
	UpdatedAt   time.Time    `gorm:"column:updated_at;serializer:millis"`
}

func (AttentionState) TableName() string { return "attention_state" }

type AttentionRuntime struct {
	Chat          core.ChatKey `gorm:"column:chat;primaryKey"`
	ChatEpoch     int64        `gorm:"column:chat_epoch"`
	SettingVer    string       `gorm:"column:setting_ver"`
	NextDueAt     time.Time    `gorm:"column:next_due_at;serializer:millis"`
	LastPollAt    time.Time    `gorm:"column:last_poll_at;serializer:millis"`
	LastReadAt    time.Time    `gorm:"column:last_read_at;serializer:millis"`
	LastCheckAt   time.Time    `gorm:"column:last_check_at;serializer:millis"`
	LastReadSeq   int64        `gorm:"column:last_read_seq"`
	EmptyStreak   int64        `gorm:"column:empty_streak"`
	FailureStreak int64        `gorm:"column:failure_streak"`
	FloorDay      string       `gorm:"column:floor_day"`
	CooldownUntil time.Time    `gorm:"column:cooldown_until;serializer:millis"`
	PendingWak    string       `gorm:"column:pending_wak"`
	UpdatedAt     time.Time    `gorm:"column:updated_at;serializer:millis"`
}

func (AttentionRuntime) TableName() string { return "attention_runtime" }

type PlanVersion struct {
	VerID            string       `gorm:"column:ver_id;primaryKey"`
	PlanID           string       `gorm:"column:plan_id"`
	BatID            string       `gorm:"column:bat_id"`
	TcID             string       `gorm:"column:tc_id"`
	BaseVerID        string       `gorm:"column:base_ver_id"`
	Op               string       `gorm:"column:op"`
	TargetChat       core.ChatKey `gorm:"column:target_chat"`
	TargetEpoch      int64        `gorm:"column:target_epoch"`
	OriginKind       string       `gorm:"column:origin_kind"`
	OriginChat       core.ChatKey `gorm:"column:origin_chat"`
	OriginWak        string       `gorm:"column:origin_wak"`
	DueAt            time.Time    `gorm:"column:due_at;serializer:millis"`
	ExpiresAt        time.Time    `gorm:"column:expires_at;serializer:millis"`
	Note             string       `gorm:"column:note"`
	ExposureComplete bool         `gorm:"column:exposure_complete"`
	State            string       `gorm:"column:state"`
	FinishReason     string       `gorm:"column:finish_reason"`
	CreatedAt        time.Time    `gorm:"column:created_at;serializer:millis"`
}

func (PlanVersion) TableName() string { return "plan_versions" }

type Plan struct {
	PlanID           string       `gorm:"column:plan_id;primaryKey"`
	VerID            string       `gorm:"column:ver_id"`
	TargetChat       core.ChatKey `gorm:"column:target_chat"`
	TargetEpoch      int64        `gorm:"column:target_epoch"`
	OriginKind       string       `gorm:"column:origin_kind"`
	OriginChat       core.ChatKey `gorm:"column:origin_chat"`
	OriginWak        string       `gorm:"column:origin_wak"`
	DueAt            time.Time    `gorm:"column:due_at;serializer:millis"`
	ExpiresAt        time.Time    `gorm:"column:expires_at;serializer:millis"`
	Note             string       `gorm:"column:note"`
	ExposureComplete bool         `gorm:"column:exposure_complete"`
	State            string       `gorm:"column:state"`
	JobKey           string       `gorm:"column:job_key"`
	CreatedAt        time.Time    `gorm:"column:created_at;serializer:millis"`
	UpdatedAt        time.Time    `gorm:"column:updated_at;serializer:millis"`
	FinishedAt       time.Time    `gorm:"column:finished_at;serializer:millis"`
	FinishReason     string       `gorm:"column:finish_reason"`
}

func (Plan) TableName() string { return "plans" }

type PlanContactItem struct {
	PlanID     string       `gorm:"column:plan_id;primaryKey"`
	VerID      string       `gorm:"column:ver_id;primaryKey"`
	SourceType string       `gorm:"column:source_type;primaryKey"`
	SourceRef  string       `gorm:"column:source_ref;primaryKey"`
	SourceVer  string       `gorm:"column:source_ver;primaryKey"`
	SourceChat core.ChatKey `gorm:"column:source_chat"`
	Visibility string       `gorm:"column:visibility"`
	Provider   string       `gorm:"column:provider"`
}

func (PlanContactItem) TableName() string { return "plan_contact_items" }

type PlanDispatch struct {
	PlanID    string    `gorm:"column:plan_id;primaryKey"`
	VerID     string    `gorm:"column:ver_id;primaryKey"`
	WakID     string    `gorm:"column:wak_id"`
	AttID     string    `gorm:"column:att_id"`
	State     string    `gorm:"column:state"`
	CreatedAt time.Time `gorm:"column:created_at;serializer:millis"`
	UpdatedAt time.Time `gorm:"column:updated_at;serializer:millis"`
}

func (PlanDispatch) TableName() string { return "plan_dispatches" }

type PlanNotification struct {
	PlanID      string    `gorm:"column:plan_id;primaryKey"`
	VerID       string    `gorm:"column:ver_id;primaryKey"`
	Kind        string    `gorm:"column:kind;primaryKey"`
	NotifiedAt  time.Time `gorm:"column:notified_at;serializer:millis"`
	FreeTimeWak string    `gorm:"column:free_time_wak"`
}

func (PlanNotification) TableName() string { return "plan_notifications" }

type AutonomyEvent struct {
	EventKey    string       `gorm:"column:event_key;primaryKey"`
	BusinessDay string       `gorm:"column:business_day"`
	EventKind   string       `gorm:"column:event_kind"`
	Chat        core.ChatKey `gorm:"column:chat"`
	RefID       string       `gorm:"column:ref_id"`
	State       string       `gorm:"column:state"`
	CreatedAt   time.Time    `gorm:"column:created_at;serializer:millis"`
	UpdatedAt   time.Time    `gorm:"column:updated_at;serializer:millis"`
}

func (AutonomyEvent) TableName() string { return "autonomy_events" }

type ApprovalEvent struct {
	Fingerprint string    `gorm:"column:fingerprint;primaryKey"`
	Kind        string    `gorm:"column:kind"`
	TargetID    int64     `gorm:"column:target_id"`
	RequesterID int64     `gorm:"column:requester_id"`
	Flag        string    `gorm:"column:flag"`
	Comment     string    `gorm:"column:comment"`
	EventTime   time.Time `gorm:"column:event_time;serializer:millis"`
	ReceivedAt  time.Time `gorm:"column:received_at;serializer:millis"`
}

func (ApprovalEvent) TableName() string { return "approval_events" }

type AttemptExposure struct {
	AttID string `gorm:"column:att_id;primaryKey"`
	ExposureComplete bool `gorm:"column:exposure_complete"`
	UpdatedAt time.Time `gorm:"column:updated_at;serializer:millis"`
}

func (AttemptExposure) TableName() string { return "attempt_exposures" }

type Approval struct {
	ApvID           string    `gorm:"column:apv_id;primaryKey"`
	Revision        int64     `gorm:"column:revision"`
	Kind            string    `gorm:"column:kind"`
	TargetID        int64     `gorm:"column:target_id"`
	RequesterID     int64     `gorm:"column:requester_id"`
	Flag            string    `gorm:"column:flag"`
	Comment         string    `gorm:"column:comment"`
	State           string    `gorm:"column:state"`
	Action          string    `gorm:"column:action"`
	ActionID        string    `gorm:"column:action_id"`
	DecidedBy       int64     `gorm:"column:decided_by"`
	ActionStartedAt time.Time `gorm:"column:action_started_at;serializer:millis"`
	VerifyAttempts  int64     `gorm:"column:verify_attempts"`
	NextVerifyAt    time.Time `gorm:"column:next_verify_at;serializer:millis"`
	ExpiresAt       time.Time `gorm:"column:expires_at;serializer:millis"`
	CreatedAt       time.Time `gorm:"column:created_at;serializer:millis"`
	UpdatedAt       time.Time `gorm:"column:updated_at;serializer:millis"`
	TargetEpoch     int64     `gorm:"column:target_epoch"`
}

func (Approval) TableName() string { return "approvals" }

type ApprovalAction struct {
	ActionID   string    `gorm:"column:action_id;primaryKey"`
	ApvID      string    `gorm:"column:apv_id"`
	Revision   int64     `gorm:"column:revision"`
	Action     string    `gorm:"column:action"`
	DecidedBy  int64     `gorm:"column:decided_by"`
	State      string    `gorm:"column:state"`
	ErrorText  string    `gorm:"column:error_text"`
	CreatedAt  time.Time `gorm:"column:created_at;serializer:millis"`
	FinishedAt time.Time `gorm:"column:finished_at;serializer:millis"`
}

func (ApprovalAction) TableName() string { return "approval_actions" }
