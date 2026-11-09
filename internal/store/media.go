package store

import "time"

// Media 是保存下来的一张图片（10）。同一个 sha256 只存一份。
type Media struct {
	ID         string    `gorm:"column:med_id;primaryKey"`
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
