package ingest

import (
	"context"
	"encoding/json"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// expandForward 收到合并转发时立即展开（01 §5.6）。节点只保存声称的名字，不保存 user_id；不下载节点中的图片。
func (p *Processor) expandForward(ctx context.Context, seq int64, k core.ChatKey, forwardID string) {
	resp, err := p.d.Channel.Do(ctx, "get_forward_msg", map[string]any{"message_id": forwardID})
	state := "unavailable"
	var nodes []store.ForwardNode
	total := 0
	if err == nil && resp.OK() {
		var d struct {
			Messages []struct {
				Time    int64               `json:"time"`
				Sender  onebot.Sender       `json:"sender"`
				Message []onebot.RawSegment `json:"message"`
			} `json:"messages"`
		}
		if json.Unmarshal(resp.Data, &d) == nil {
			state = "done"
			total = len(d.Messages)
			max := p.d.Config.Ingest.ForwardNodesMax
			for i, m := range d.Messages {
				if i >= max {
					break
				}
				var segs []core.Segment
				for _, s := range m.Message {
					seg := core.Segment{Type: s.Type}
					switch s.Type {
					case "text":
						seg.Data = map[string]any{"text": onebot.Str(s.Data["text"])}
					case "image":
						seg.Data = map[string]any{"summary": onebot.Str(s.Data["summary"])}
					case "forward":
						// 只展开一层：嵌套的转发只记“聊天记录”（01 §5.6）
						seg.Data = map[string]any{"nested": true}
					case "face":
						seg.Data = map[string]any{"id": onebot.Str(s.Data["id"])}
					}
					segs = append(segs, seg)
				}
				nodes = append(nodes, store.ForwardNode{Idx: i, ClaimedName: m.Sender.Nickname, Time: time.Unix(m.Time, 0), Segments: segs})
			}
		}
	}
	reason := core.ReasonCode("MSG_ENRICHED")
	if state == "unavailable" {
		reason = "FORWARD_UNAVAILABLE"
	} else if total > len(nodes) {
		reason = "FORWARD_LIMITED"
	}
	err = p.d.DB.Write(ctx, func(tx *store.Tx) error {
		m, err := tx.GetMessage(ctx, seq)
		if err != nil {
			return err
		}
		// 异步写入时复查准入（01 §5.2）
		ok, err := p.admitted(ctx, tx, k, m.PlatformTime, true, 0)
		if err != nil || !ok {
			return err
		}
		if err := tx.SetForward(ctx, seq, state, total, nodes); err != nil {
			return err
		}
		return p.decide(ctx, tx, "message", "m"+itoa(seq), state, reason, map[string]any{"nodes": len(nodes), "total": total})
	})
	if err != nil {
		p.d.Log.Error("保存转发展开结果失败", "msg_seq", seq, "err", err)
	}
}
