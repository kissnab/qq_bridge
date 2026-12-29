package store

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

type Sticker struct {
	ID           string       `gorm:"column:stk_id;primaryKey" json:"stk_id"`
	SHA256       string       `gorm:"column:sha256" json:"sha256"`
	MIME         string       `gorm:"column:mime" json:"mime"`
	Ext          string       `gorm:"column:ext" json:"ext"`
	Size         int64        `gorm:"column:size" json:"size"`
	Width        int          `gorm:"column:width" json:"width"`
	Height       int          `gorm:"column:height" json:"height"`
	Meaning      string       `gorm:"column:meaning" json:"meaning"`
	Tags         string       `gorm:"column:tags" json:"tags"`
	OCRText      string       `gorm:"column:ocr_text" json:"ocr_text"`
	Source       string       `gorm:"column:source" json:"source"`
	SourceChat   core.ChatKey `gorm:"column:source_chat" json:"-"`
	SourceMsgSeq int64        `gorm:"column:source_msg_seq" json:"-"`
	UseCount     int          `gorm:"column:use_count" json:"use_count"`
	LastUsedAt   time.Time    `gorm:"column:last_used_at;serializer:millis" json:"last_used_at"`
	CreatedAt    time.Time    `gorm:"column:created_at;serializer:millis" json:"created_at"`
	UpdatedAt    time.Time    `gorm:"column:updated_at;serializer:millis;autoUpdateTime:false" json:"updated_at"`
}

func (Sticker) TableName() string { return "stickers" }

type StickerMatch struct {
	MsgSeq  int64
	SegIdx  int
	ID      string
	Meaning string
}

// StickerMatches 只投影释义和编号，避免将收藏来源带入跨群上下文。
func (db *DB) StickerMatches(ctx context.Context, seqs []int64) ([]StickerMatch, error) {
	var rows []StickerMatch
	err := db.read(ctx).Raw(`
		SELECT r.msg_seq, r.seg_idx, s.stk_id AS id, s.meaning
		FROM media_refs r JOIN media m ON m.med_id=r.med_id
		JOIN stickers s ON s.sha256=m.sha256
		WHERE r.msg_seq IN ? AND r.state='saved' AND m.kind='image'`, seqs).Scan(&rows).Error
	return rows, err
}
