package store

import (
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Sample 是一个样例（11 §8）。
type Sample struct {
	ID          string    `gorm:"column:smp_id;primaryKey"`
	Name        string    `gorm:"column:name"`
	Source      string    `gorm:"column:source"`
	State       string    `gorm:"column:state"`
	Count       int       `gorm:"column:count"`
	Flags       string    `gorm:"column:flags"`
	ContentHash string    `gorm:"column:content_hash"`
	CreatedAt   time.Time `gorm:"column:created_at;serializer:millis"`
	ApprovedAt  time.Time `gorm:"column:approved_at;serializer:millis"`
}

func (Sample) TableName() string { return "samples" }

// SampleMessage 是样例中匿名化并转换后的一条消息（11 §3.6）。
type SampleMessage struct {
	SmpID    string         `gorm:"column:smp_id;primaryKey"`
	Seq      int            `gorm:"column:seq;primaryKey"`
	Speaker  string         `gorm:"column:speaker"`
	Alias    string         `gorm:"column:alias"`
	At       time.Time      `gorm:"column:at;serializer:millis"`
	Segments []core.Segment `gorm:"column:segments_json;serializer:json"`
	Signals  string         `gorm:"column:signals"`
}

func (SampleMessage) TableName() string { return "sample_messages" }

// SampleSource 记下取自群记录的样例消息原来的 msg_seq，只在本机（11 §3.6）。
type SampleSource struct {
	SmpID  string `gorm:"column:smp_id;primaryKey"`
	Seq    int    `gorm:"column:seq;primaryKey"`
	MsgSeq int64  `gorm:"column:msg_seq"`
}

func (SampleSource) TableName() string { return "sample_sources" }

// SampleAlias 是昵称到代号的对照，只在本机，不导出（11 §3.3）。
type SampleAlias struct {
	SmpID    string `gorm:"column:smp_id;primaryKey"`
	Original string `gorm:"column:original;primaryKey"`
	Alias    string `gorm:"column:alias"`
}

func (SampleAlias) TableName() string { return "sample_aliases" }

// SamplePoint 是判断点（11 §4）。
type SamplePoint struct {
	SmpID string `gorm:"column:smp_id;primaryKey"`
	Seq   int    `gorm:"column:seq;primaryKey"`
	Kind  string `gorm:"column:kind"`
}

func (SamplePoint) TableName() string { return "sample_points" }

// SampleBaseline 是判断点上她当时实际的结果（11 §4.1）。
type SampleBaseline struct {
	SmpID   string `gorm:"column:smp_id;primaryKey"`
	Seq     int    `gorm:"column:seq;primaryKey"`
	Outcome string `gorm:"column:outcome"`
	Reply   string `gorm:"column:reply"`
}

func (SampleBaseline) TableName() string { return "sample_baselines" }

// SampleMedia 是样例自己的媒体（11 §3.7）。
type SampleMedia struct {
	SmpID  string `gorm:"column:smp_id;primaryKey"`
	SHA256 string `gorm:"column:sha256;primaryKey"`
	Name   string `gorm:"column:name"`
	Size   int64  `gorm:"column:size"`
}

func (SampleMedia) TableName() string { return "sample_media" }

// ReplayRun 是一次回放运行。
type ReplayRun struct {
	ID         string    `gorm:"column:rpl_id;primaryKey"`
	Samples    string    `gorm:"column:samples"`
	Candidates string    `gorm:"column:candidates"`
	State      string    `gorm:"column:state"`
	Reason     string    `gorm:"column:reason"`
	StartedAt  time.Time `gorm:"column:started_at;serializer:millis"`
	EndedAt    time.Time `gorm:"column:ended_at;serializer:millis"`
}

func (ReplayRun) TableName() string { return "replay_runs" }

// ReplayItem 是一个判断点上一个候选的结果。
type ReplayItem struct {
	RplID        string `gorm:"column:rpl_id;primaryKey"`
	SmpID        string `gorm:"column:smp_id;primaryKey"`
	Seq          int    `gorm:"column:seq;primaryKey"`
	Candidate    string `gorm:"column:candidate;primaryKey"`
	BaseHash     string `gorm:"column:base_hash"`
	CandHash     string `gorm:"column:cand_hash"`
	AttID        string `gorm:"column:att_id"`
	State        string `gorm:"column:state"`
	Silent       bool   `gorm:"column:silent"`
	Reply        string `gorm:"column:reply"`
	Messages     int    `gorm:"column:messages"`
	Quotes       int    `gorm:"column:quotes"`
	LongForm     bool   `gorm:"column:long_form"`
	MainInvalid  bool   `gorm:"column:main_invalid"`
	Fixed        bool   `gorm:"column:fixed"`
	ErrorClass   string `gorm:"column:error_class"`
	InputTokens  int64  `gorm:"column:input_tokens"`
	OutputTokens int64  `gorm:"column:output_tokens"`
	Label        string `gorm:"column:label"`
	DigestHash   string `gorm:"column:digest_hash"`
}

func (ReplayItem) TableName() string { return "replay_items" }

// ReplayScore 是盲评的一个分数。
type ReplayScore struct {
	RplID     string `gorm:"column:rpl_id;primaryKey"`
	SmpID     string `gorm:"column:smp_id;primaryKey"`
	Seq       int    `gorm:"column:seq;primaryKey"`
	Label     string `gorm:"column:label;primaryKey"`
	Candidate string `gorm:"column:candidate"`
	Score     int    `gorm:"column:score"`
	Tags      string `gorm:"column:tags"`
}

func (ReplayScore) TableName() string { return "replay_scores" }
