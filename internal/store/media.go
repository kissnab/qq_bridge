package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

// Media 是按内容寻址的文件。同一个 sha256 只存一份。
type Media struct {
	ID         string    `gorm:"column:med_id;primaryKey"`
	Kind       string    `gorm:"column:kind;default:image"`
	OrigName   string    `gorm:"column:orig_name"`
	SHA256     string    `gorm:"column:sha256"`
	MIME       string    `gorm:"column:mime"`
	Ext        string    `gorm:"column:ext"`
	Size       int64     `gorm:"column:size"`
	Width      int       `gorm:"column:width"`
	Height     int       `gorm:"column:height"`
	CreatedAt  time.Time `gorm:"column:created_at;serializer:millis"`
	LastSeenAt time.Time `gorm:"column:last_seen_at;serializer:millis"`
}

func (Media) TableName() string { return "media" }

// MediaRef 是一个图片段的下载结果。
type MediaRef struct {
	MsgSeq int64     `gorm:"column:msg_seq;primaryKey"`
	SegIdx int       `gorm:"column:seg_idx;primaryKey"`
	MedID  string    `gorm:"column:med_id"`
	State  string    `gorm:"column:state"` // saved、failed、expired
	Reason string    `gorm:"column:reason"`
	At     time.Time `gorm:"column:at;serializer:millis"`
}

func (MediaRef) TableName() string { return "media_refs" }

// FileRef 由宿主类型和稳定宿主键定位。关联消息的引用随宿主撤回失效。
type FileRef struct {
	OwnerType string       `gorm:"column:owner_type;primaryKey"`
	OwnerID   string       `gorm:"column:owner_id;primaryKey"`
	Chat      core.ChatKey `gorm:"column:chat"`
	MsgSeq    int64        `gorm:"column:msg_seq"`
	MedID     string       `gorm:"column:med_id"`
	Kind      string       `gorm:"column:kind;default:image"`
	OrigName  string       `gorm:"column:orig_name"`
	State     string       `gorm:"column:state"`
	Reason    string       `gorm:"column:reason"`
	At        time.Time    `gorm:"column:at;serializer:millis"`
}

func (FileRef) TableName() string { return "file_refs" }

type VisibleFileRef struct {
	MsgSeq   int64
	SegIdx   int
	OrigName string
	State    string
	At       int64
}

// VisibleFile 在同一快照中筛掉跨会话、宿主缺失及已撤回的引用，再优先选可用的消息来源。
func (db *DB) VisibleFile(ctx context.Context, chat core.ChatKey, medID string) (VisibleFileRef, bool, error) {
	return visibleFile(ctx, db, chat, medID)
}

func (t *Tx) VisibleFile(ctx context.Context, chat core.ChatKey, medID string) (VisibleFileRef, bool, error) {
	return visibleFile(ctx, t, chat, medID)
}

func visibleFile(ctx context.Context, q Querier, chat core.ChatKey, medID string) (VisibleFileRef, bool, error) {
	var ref VisibleFileRef
	result := q.gormDB(ctx).Raw(`
SELECT * FROM (
    SELECT f.msg_seq, -1 AS seg_idx, f.orig_name, f.state, f.at
    FROM file_refs f
    LEFT JOIN messages m ON m.msg_seq = f.msg_seq AND m.chat = f.chat
    WHERE f.chat = ? AND f.med_id = ?
      AND (f.msg_seq = 0 OR (f.msg_seq > 0 AND m.recalled_at = 0 AND m.kind = ?))
    UNION ALL
    SELECT r.msg_seq, r.seg_idx, '', r.state, r.at
    FROM media_refs r JOIN messages m ON m.msg_seq = r.msg_seq
    WHERE m.chat = ? AND r.med_id = ? AND m.recalled_at = 0 AND m.kind = ?
)
ORDER BY CASE state WHEN 'saved' THEN 0 WHEN 'pending' THEN 1 WHEN 'expired' THEN 2 ELSE 3 END,
         (msg_seq > 0) DESC, at DESC, msg_seq DESC, seg_idx DESC
LIMIT 1`, chat, medID, core.KindChat, chat, medID, core.KindChat).Scan(&ref)
	return ref, result.RowsAffected > 0, result.Error
}

type MediaProbe struct {
	MedID         string    `gorm:"column:med_id;primaryKey"`
	Format        string    `gorm:"column:format"`
	VideoCodec    string    `gorm:"column:video_codec"`
	AudioCodec    string    `gorm:"column:audio_codec"`
	DurationMs    int64     `gorm:"column:duration_ms"`
	DisplayWidth  int       `gorm:"column:display_width"`
	DisplayHeight int       `gorm:"column:display_height"`
	Rotation      int       `gorm:"column:rotation"`
	HasAudio      bool      `gorm:"column:has_audio"`
	State         string    `gorm:"column:state"`
	Reason        string    `gorm:"column:reason"`
	ProbedAt      time.Time `gorm:"column:probed_at;serializer:millis"`
}

func (MediaProbe) TableName() string { return "media_probe" }

type MediaSummary struct {
	SHA256     string    `gorm:"column:sha256;primaryKey"`
	RoleKey    string    `gorm:"column:role_key;primaryKey"`
	PromptVer  string    `gorm:"column:prompt_ver;primaryKey"`
	Summary    string    `gorm:"column:summary"`
	DurationMs int64     `gorm:"column:duration_ms"`
	HasAudio   bool      `gorm:"column:has_audio"`
	CreatedAt  time.Time `gorm:"column:created_at;serializer:millis"`
	LastUsedAt time.Time `gorm:"column:last_used_at;serializer:millis"`
}

func (MediaSummary) TableName() string { return "media_summaries" }
