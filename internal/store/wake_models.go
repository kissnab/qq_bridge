package store

import (
	"encoding/json"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Trigger 是唤醒的一个触发（03 §3.1）。
type Trigger struct {
	ChatEpoch int64 `json:"chat_epoch,omitempty"`
	Floor       bool            `json:"floor,omitempty"`
	Reason      core.ReasonCode `json:"reason"`
	MsgSeq      int64           `json:"msg_seq,omitempty"`
	Sender      core.PersonKey  `json:"sender,omitempty"`
	Deadline    int64           `json:"deadline,omitempty"` // 毫秒；0 表示不过期
	RequestedAt int64           `json:"requested_at"`
	Kind        string          `json:"kind"` // 这个触发对应的唤醒类型
}

// Wake 是 wakes 表的一行（03 §10.1）。
type Wake struct {
	ID              string       `gorm:"column:wak_id;primaryKey"`
	Kind            string       `gorm:"column:kind"`
	Chat            core.ChatKey `gorm:"column:chat"`
	Priority        int          `gorm:"column:priority"`
	State           string       `gorm:"column:state"`
	Triggers        []Trigger    `gorm:"column:triggers_json;serializer:json"`
	CreatedAt       time.Time    `gorm:"column:created_at;serializer:millis"`
	NotBefore       time.Time    `gorm:"column:not_before;serializer:millis"`
	FirstTriggerAt  time.Time    `gorm:"column:first_trigger_at;serializer:millis"`
	RangeFromSeq    int64        `gorm:"column:range_from_seq;serializer:nullint"`
	RangeToSeq      int64        `gorm:"column:range_to_seq;serializer:nullint"`
	StartedAt       time.Time    `gorm:"column:started_at;serializer:millis"`
	EndedAt         time.Time    `gorm:"column:ended_at;serializer:millis"`
	AttemptsCounted int          `gorm:"column:attempts_counted"`
	DeferReason     string       `gorm:"column:defer_reason"`
	EndReason       string       `gorm:"column:end_reason"`
	MergedInto      string       `gorm:"column:merged_into"`
	Probe           bool         `gorm:"column:probe"`
	OriginPerson    string       `gorm:"column:origin_person"`
	OriginReason    string       `gorm:"column:origin_reason"`
}

func (Wake) TableName() string { return "wakes" }

// Attempt 是 attempts 表的一行（03 §10.2）。
type Attempt struct {
	ID              string    `gorm:"column:att_id;primaryKey"`
	WakID           string    `gorm:"column:wak_id"`
	Seq             int       `gorm:"column:seq"`
	RangeFromSeq    int64     `gorm:"column:range_from_seq"`
	RangeToSeq      int64     `gorm:"column:range_to_seq"`
	SesID           string    `gorm:"column:ses_id"`
	SessionDecision string    `gorm:"column:session_decision"`
	Model           string    `gorm:"column:model"`
	Provider        string    `gorm:"column:provider"`
	BatID           string    `gorm:"column:bat_id"`
	ManifestID      string    `gorm:"column:ctx_manifest_id"`
	State           string    `gorm:"column:state"`
	Delivery        string    `gorm:"column:delivery"`
	ErrorClass      string    `gorm:"column:error_class"`
	Counted         bool      `gorm:"column:counted"`
	StartedAt       time.Time `gorm:"column:started_at;serializer:millis"`
	EndedAt         time.Time `gorm:"column:ended_at;serializer:millis"`
}

func (Attempt) TableName() string { return "attempts" }

// Session 是 sessions 表的一行（03 §6.1）。
type Session struct {
	ExposureComplete bool `gorm:"column:exposure_complete"`
	SummaryAttempts int `gorm:"column:summary_attempts"`
	ID                      string          `gorm:"column:ses_id;primaryKey"`
	Chat                    core.ChatKey    `gorm:"column:chat"`
	Provider                string          `gorm:"column:provider"`
	ClaudeSessionID         string          `gorm:"column:claude_session_id"` // 外部会话 ID（不限 Claude）
	Model                   string          `gorm:"column:model"`
	SystemHash              string          `gorm:"column:system_hash"`
	SystemParts             json.RawMessage `gorm:"column:system_parts_json;serializer:json"`
	State                   string          `gorm:"column:state"`
	OpenedAt                time.Time       `gorm:"column:opened_at;serializer:millis"`
	LastUsedAt              time.Time       `gorm:"column:last_used_at;serializer:millis"`
	ClosedAt                time.Time       `gorm:"column:closed_at;serializer:millis"`
	CloseReason             string          `gorm:"column:close_reason"`
	ContextTokens           int64           `gorm:"column:context_tokens"`
	ModelUsage              json.RawMessage `gorm:"column:model_usage_json;serializer:json"`
	FirstPrivateInjectionAt time.Time       `gorm:"column:first_private_injection_at;serializer:millis"`
	LastWake                string          `gorm:"column:last_wake"`
}

func (Session) TableName() string { return "sessions" }

// ChatState 是 chat_state 表的一行（03 §10.3）。
type ChatState struct {
	Chat         core.ChatKey `gorm:"column:chat;primaryKey"`
	ProcessedSeq int64        `gorm:"column:processed_seq"`
	MutedUntil   time.Time    `gorm:"column:muted_until;serializer:millis"`
	LastWakeAt   time.Time    `gorm:"column:last_wake_at;serializer:millis"`
	LastReplyAt  time.Time    `gorm:"column:last_reply_at;serializer:millis"`
}

func (ChatState) TableName() string { return "chat_state" }

// Pause 是全局暂停（03 §4.2）。
type Pause struct {
	ID    int       `gorm:"column:id;primaryKey"`
	Until time.Time `gorm:"column:until_at;serializer:millis"`
	By    string    `gorm:"column:by_who"`
	At    time.Time `gorm:"column:at;serializer:millis"`
}

func (Pause) TableName() string { return "pauses" }

// BrainState 是全局共享大脑阻断状态（05 §6.3），只有一行。
type BrainState struct {
	ID       int       `gorm:"column:id;primaryKey"`
	State    string    `gorm:"column:state"`
	Ver      int64     `gorm:"column:ver"`
	Since    time.Time `gorm:"column:since;serializer:millis"`
	Reason   string    `gorm:"column:reason"`
	RetryAt  time.Time `gorm:"column:retry_at;serializer:millis"`
	ProbeAtt string    `gorm:"column:probe_att"`
	CheckAtt string    `gorm:"column:check_att"`
	Backoff  int64     `gorm:"column:probe_backoff_ms"`
}

func (BrainState) TableName() string { return "brain_state" }

// BrainRuntime 是持久化的大脑热切换运行时状态（只有一行）。
type BrainRuntime struct {
	ID           int       `gorm:"column:id;primaryKey"`
	Provider     string    `gorm:"column:provider"`
	Gen          int64     `gorm:"column:gen"`
	ModelChat    string    `gorm:"column:model_chat"`
	ModelChatLow string    `gorm:"column:model_chat_low"`
	ModelDigest  string    `gorm:"column:model_digest"`
	ModelCheck   string    `gorm:"column:model_check"`
	UpdatedBy    string    `gorm:"column:updated_by"`
	UpdatedAt    time.Time `gorm:"column:updated_at;serializer:millis"`
}

func (BrainRuntime) TableName() string { return "brain_runtime" }

// BrainProviderState 是各驱动自己的私有故障与租约状态。
type BrainProviderState struct {
	Provider string    `gorm:"column:provider;primaryKey"`
	State    string    `gorm:"column:state"`
	Ver      int64     `gorm:"column:ver"`
	Since    time.Time `gorm:"column:since;serializer:millis"`
	Reason   string    `gorm:"column:reason"`
	RetryAt  time.Time `gorm:"column:retry_at;serializer:millis"`
	ProbeAtt string    `gorm:"column:probe_att"`
	CheckAtt string    `gorm:"column:check_att"`
	Backoff  int64     `gorm:"column:probe_backoff_ms"`
}

func (BrainProviderState) TableName() string { return "brain_provider_states" }

// AttemptRun 是一段运行的记录（05 §8.2）。
type AttemptRun struct {
	AttID           string          `gorm:"column:att_id;primaryKey"`
	RunNo           int             `gorm:"column:run_no;primaryKey"`
	Kind            string          `gorm:"column:kind"`
	Provider        string          `gorm:"column:provider"`
	ClaudeSessionID string          `gorm:"column:claude_session_id"`
	Resumed         bool            `gorm:"column:resumed"`
	Delivered       bool            `gorm:"column:delivered"`
	UsageKnown      bool            `gorm:"column:usage_known"`
	StartedAt       time.Time       `gorm:"column:started_at;serializer:millis"`
	EndedAt         time.Time       `gorm:"column:ended_at;serializer:millis"`
	ExitStatus      string          `gorm:"column:exit_status"`
	LocalStop       string          `gorm:"column:local_stop"`
	InitOK          *bool           `gorm:"column:init_ok"`
	Result          json.RawMessage `gorm:"column:result_json;serializer:json"`
	Usage           json.RawMessage `gorm:"column:usage_json;serializer:json"`
	ModelUsageBase  json.RawMessage `gorm:"column:model_usage_base_json;serializer:json"`
	ModelUsageEnd   json.RawMessage `gorm:"column:model_usage_end_json;serializer:json"`
	ErrorClass      string          `gorm:"column:error_class"`
	InvalidRule     string          `gorm:"column:invalid_rule"`
	LogPath         string          `gorm:"column:log_path"`
}

func (AttemptRun) TableName() string { return "attempt_runs" }

// Batch 是变更批次（00 §5.2）。
type Batch struct {
	ID          string    `gorm:"column:bat_id;primaryKey"`
	AttID       string    `gorm:"column:att_id"`
	State       string    `gorm:"column:state"`
	CreatedAt   time.Time `gorm:"column:created_at;serializer:millis"`
	CommittedAt time.Time `gorm:"column:committed_at;serializer:millis"`
	PublishedAt time.Time `gorm:"column:published_at;serializer:millis"`
}

func (Batch) TableName() string { return "change_batches" }

// OutboxDep 是一次回复的发送依赖（06 §9.2）。
type OutboxDep struct {
	AttID    string `gorm:"column:att_id;primaryKey"`
	DepOutID string `gorm:"column:dep_out_id;primaryKey"`
}

func (OutboxDep) TableName() string { return "outbox_deps" }

// Manifest 是上下文清单（04 §9.1）。
type Manifest struct {
	ID          string       `gorm:"column:manifest_id;primaryKey"`
	AttID       string       `gorm:"column:att_id"`
	SesID       string       `gorm:"column:ses_id"`
	Chat        core.ChatKey `gorm:"column:chat"`
	Mode        string       `gorm:"column:mode"`
	Delivery    string       `gorm:"column:delivery"`
	EstTokens   int64        `gorm:"column:est_tokens"`
	SystemHash  string       `gorm:"column:system_hash"`
	CreatedAt   time.Time    `gorm:"column:created_at;serializer:millis"`
	SubmittedAt time.Time    `gorm:"column:submitted_at;serializer:millis"`
	SettledAt   time.Time    `gorm:"column:settled_at;serializer:millis"`
}

func (Manifest) TableName() string { return "context_manifests" }

// ManifestItem 是清单中的一项（04 §9.2）。
type ManifestItem struct {
	DeliveryVerified bool `gorm:"column:delivery_verified"`
	RenderedExcerpt string `gorm:"column:rendered_excerpt"`
	ManifestID string `gorm:"column:manifest_id;primaryKey"`
	Idx        int    `gorm:"column:idx;primaryKey"`
	Section    string `gorm:"column:section"`
	Kind       string `gorm:"column:item_kind"`
	Key        string `gorm:"column:item_key"`
	Ref        string `gorm:"column:item_ref"`
	Outcome    string `gorm:"column:outcome"`
	Reason     string `gorm:"column:reason_code"`
	Tokens     int    `gorm:"column:tokens"`
}

func (ManifestItem) TableName() string { return "context_items" }

// Injection 是会话中带过的一项（04 §9.3）。
type Injection struct {
	ID      int64     `gorm:"column:id;primaryKey;autoIncrement"`
	SesID   string    `gorm:"column:ses_id"`
	Kind    string    `gorm:"column:kind"`
	Key     string    `gorm:"column:item_key"`
	Ref     string    `gorm:"column:item_ref"`
	Outcome string    `gorm:"column:outcome"`
	AttID   string    `gorm:"column:att_id"`
	At      time.Time `gorm:"column:at;serializer:millis"`
}

func (Injection) TableName() string { return "session_injections" }

// NoticeAck 是会话已确认的发送结果版本（04 §9.6）。
type NoticeAck struct {
	SesID     string    `gorm:"column:ses_id;primaryKey"`
	OutID     string    `gorm:"column:out_id;primaryKey"`
	ResultVer int       `gorm:"column:result_ver"`
	AttID     string    `gorm:"column:att_id"`
	At        time.Time `gorm:"column:at;serializer:millis"`
}

func (NoticeAck) TableName() string { return "notice_acks" }

// HeldMessage 是暂缓渲染的回声（04 §9.8）。
type HeldMessage struct {
	Chat       core.ChatKey `gorm:"column:chat;primaryKey"`
	MsgSeq     int64        `gorm:"column:msg_seq;primaryKey"`
	HeldAt     time.Time    `gorm:"column:held_at;serializer:millis"`
	FirstAttID string       `gorm:"column:first_att_id"`
}

func (HeldMessage) TableName() string { return "held_messages" }

// AttemptRef 是本次尝试中 history_search 返回过的消息（04 §9.7）。
type AttemptRef struct {
	AttID  string `gorm:"column:att_id;primaryKey"`
	MsgSeq int64  `gorm:"column:msg_seq;primaryKey"`
	TcID   string `gorm:"column:tc_id"`
}

func (AttemptRef) TableName() string { return "attempt_refs" }

// FollowupState 是接话跟进的窗口（02 §8.1）。
type FollowupState struct {
	Chat           core.ChatKey `gorm:"column:chat;primaryKey"`
	WindowUntil    time.Time    `gorm:"column:window_until;serializer:millis"`
	ChainStartedAt time.Time    `gorm:"column:chain_started_at;serializer:millis"`
	ClosedReason   string       `gorm:"column:closed_reason"`
}

func (FollowupState) TableName() string { return "followup_state" }

// Job 是一个定时任务（09 §7.1）。
type Job struct {
	ID           string          `gorm:"column:job_id;primaryKey"`
	Kind         string          `gorm:"column:kind"`
	DedupeKey    string          `gorm:"column:dedupe_key"`
	Chat         core.ChatKey    `gorm:"column:chat"`
	Payload      json.RawMessage `gorm:"column:payload_json;serializer:json"`
	State        string          `gorm:"column:state"`
	DueAt        time.Time       `gorm:"column:due_at;serializer:millis"`
	ExpiresAt    time.Time       `gorm:"column:expires_at;serializer:millis"`
	LeaseUntil   time.Time       `gorm:"column:lease_until;serializer:millis"`
	Attempts     int             `gorm:"column:attempts"`
	LastError    string          `gorm:"column:last_error"`
	FollowupSpec string          `gorm:"column:followup_spec"`
	CreatedBy    string          `gorm:"column:created_by"`
	CreatedAt    time.Time       `gorm:"column:created_at;serializer:millis"`
	StartedAt    time.Time       `gorm:"column:started_at;serializer:millis"`
	EndedAt      time.Time       `gorm:"column:ended_at;serializer:millis"`
}

func (Job) TableName() string { return "jobs" }

// ToolCall 是一次工具调用的记录（05 §8.1）。
type ToolCall struct {
	ID         string          `gorm:"column:tc_id;primaryKey"`
	AttID      string          `gorm:"column:att_id"`
	RunNo      int             `gorm:"column:run_no"`
	WakID      string          `gorm:"column:wak_id"`
	Chat       core.ChatKey    `gorm:"column:chat_key"`
	Tool       string          `gorm:"column:tool"`
	Args       string          `gorm:"column:args_json"`
	Status     string          `gorm:"column:status"`
	Reason     string          `gorm:"column:reason_code"`
	Meta       map[string]any  `gorm:"column:result_meta_json;serializer:json"`
	VersionIDs json.RawMessage `gorm:"column:version_ids"`
	Writer     string          `gorm:"column:writer_state"`
	Reserved   int64           `gorm:"column:reserved_bound"`
	StartedAt  time.Time       `gorm:"column:started_at;serializer:millis"`
	EndedAt    time.Time       `gorm:"column:ended_at;serializer:millis"`
}

func (ToolCall) TableName() string { return "tool_calls" }

// RelationSnapshot 是关系网条目的快照（04 §9.5）。
type RelationSnapshot struct {
	ID          string    `gorm:"column:snap_id;primaryKey"`
	Kind        string    `gorm:"column:kind"`
	Key         string    `gorm:"column:snap_key"`
	Path        string    `gorm:"column:path"`
	Hash        string    `gorm:"column:hash"`
	Content     string    `gorm:"column:content"`
	Parsed      string    `gorm:"column:parsed_json"`
	FirstSeenAt time.Time `gorm:"column:first_seen_at;serializer:millis"`
}

func (RelationSnapshot) TableName() string { return "relation_snapshots" }

// ChatDigest 是一份积压概要（04 §9.9）。
type ChatDigest struct {
	ID           string          `gorm:"column:dig_id;primaryKey"`
	Chat         core.ChatKey    `gorm:"column:chat"`
	Fingerprint  string          `gorm:"column:fingerprint"`
	InputHash    string          `gorm:"column:input_hash"`
	Sources      json.RawMessage `gorm:"column:sources_json"`
	OmittedTotal int             `gorm:"column:omitted_total"`
	Covered      int             `gorm:"column:covered"`
	FromTime     time.Time       `gorm:"column:from_time;serializer:millis"`
	ToTime       time.Time       `gorm:"column:to_time;serializer:millis"`
	RuleVer      string          `gorm:"column:rule_ver"`
	Model        string          `gorm:"column:model"`
	Text         string          `gorm:"column:text"`
	ForAttID     string          `gorm:"column:for_att_id"`
	CreatedAt    time.Time       `gorm:"column:created_at;serializer:millis"`
}

func (ChatDigest) TableName() string { return "chat_digests" }
