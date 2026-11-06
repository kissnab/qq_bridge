package ingest

import (
	"context"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// UpsertSelfResponse 是发送成功响应的入口（01 §5.8、06 §5.6 第 1 条）：在调用方的事务中，按（会话，平台消息 ID）
// 唯一写入她发出的消息。已存在（回声先到）时不改内容，只返回已有的序号。
func (p *Processor) UpsertSelfResponse(ctx context.Context, tx *store.Tx, chat core.ChatKey, platformID string, segs []core.Segment, at time.Time) (int64, bool, error) {
	if m, found, err := tx.FindByPlatform(ctx, chat, platformID); err != nil {
		return 0, false, err
	} else if found {
		return m.Seq, false, nil
	}
	var text strings.Builder
	for _, s := range segs {
		if s.Type == "text" {
			if t, ok := s.Data["text"].(string); ok {
				text.WriteString(t)
			}
		}
	}
	m := store.Message{Chat: chat, PlatformID: platformID, Sender: core.QQPerson(p.d.Identity.SelfQQ), FromSelf: true,
		SelfSource: core.SelfSendResponse, Kind: core.KindChat, Origin: "send_response", Segments: segs, Text: text.String(),
		PlatformTime: at, ReceivedAt: at}
	seq, created, err := tx.InsertMessage(ctx, m)
	if err != nil || !created {
		return seq, created, err
	}
	// 先到的引用它的消息：回填
	if _, err := tx.ResolveReplies(ctx, chat, platformID, seq, true); err != nil {
		return 0, false, err
	}
	return seq, true, nil
}
