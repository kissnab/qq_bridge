package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
)

const maxForwardImages = 4

// FileSink 是支持通用文件入库的可选能力。
type FileSink interface {
	IngestFile(context.Context, media.FileIngestSpec)
}

type rawForwardItem struct {
	Time     int64           `json:"time"`
	Nickname string          `json:"nickname"`
	Sender   onebot.Sender   `json:"sender"`
	Message  json.RawMessage `json:"message"`
	Content  json.RawMessage `json:"content"`
}

func parseForwardSegments(raw json.RawMessage) []onebot.RawSegment {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var segs []onebot.RawSegment
	if json.Unmarshal(raw, &segs) == nil && len(segs) > 0 {
		return segs
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return []onebot.RawSegment{{Type: "text", Data: map[string]any{"text": text}}}
	}
	return nil
}

// expandForward 收到合并转发时立即展开（01 §5.6）。节点只保存声称的名字，不保存 user_id，图片按整条转发限额入库。
func (p *Processor) expandForward(ctx context.Context, seq int64, k core.ChatKey, forwardID string) {
	resp, err := p.d.Channel.Do(ctx, "get_forward_msg", map[string]any{"message_id": forwardID})
	state := "unavailable"
	var nodes []store.ForwardNode
	sink, _ := p.d.Media.(FileSink)
	var files []media.FileIngestSpec
	total := 0
	if err == nil && resp.OK() {
		var d struct {
			Messages []rawForwardItem `json:"messages"`
			Nodes    []rawForwardItem `json:"nodes"`
		}
		if json.Unmarshal(resp.Data, &d) == nil {
			items := d.Messages
			if len(items) == 0 {
				items = d.Nodes
			}
			state = "done"
			total = len(items)
			max := p.d.Config.Ingest.ForwardNodesMax
			for i, m := range items {
				if i >= max {
					break
				}
				rawSegs := parseForwardSegments(m.Message)
				if len(rawSegs) == 0 {
					rawSegs = parseForwardSegments(m.Content)
				}
				var segs []core.Segment
				for segIdx, s := range rawSegs {
					seg := core.Segment{Type: s.Type}
					switch s.Type {
					case "text":
						seg.Data = map[string]any{"text": onebot.Str(s.Data["text"])}
					case "image":
						if sum := onebot.Str(s.Data["summary"]); sum != "" {
							seg.Data = map[string]any{"summary": sum}
						}
						if url := onebot.Str(s.Data["url"]); sink != nil && url != "" && len(files) < maxForwardImages {
							id := fmt.Sprintf("m%d:fn%d#%d", seq, i, segIdx)
							if seg.Data == nil {
								seg.Data = map[string]any{}
							}
							seg.Data["file_ref"] = id
							files = append(files, media.FileIngestSpec{
								OwnerType: "forward_node", OwnerID: id, Chat: k, MsgSeq: seq,
								URL: url, OrigName: onebot.Str(s.Data["file"]), ExpectedKind: "image",
							})
						}
					case "forward":
						// 只展开一层：嵌套的转发只记“聊天记录”（01 §5.6），若协议端内嵌了子列表则附带条数
						seg.Data = map[string]any{"nested": true}
						if sub, ok := s.Data["content"].([]any); ok && len(sub) > 0 {
							seg.Data["count"] = len(sub)
						}
					case "face":
						seg.Data = map[string]any{"id": onebot.Str(s.Data["id"])}
						if raw, ok := s.Data["raw"].(map[string]any); ok {
							if ft := onebot.Str(raw["faceText"]); ft != "" {
								seg.Data["name"] = ft
							}
						}
					case "mface":
						if sum := onebot.Str(s.Data["summary"]); sum != "" {
							seg.Data = map[string]any{"summary": sum}
						}
					case "at":
						qq := onebot.Str(s.Data["qq"])
						if qq == "all" {
							seg.Data = map[string]any{"all": true}
						} else if name := onebot.Str(s.Data["name"]); name != "" {
							seg.Data = map[string]any{"name": name}
						}
					case "json":
						if card := parseCard(onebot.Str(s.Data["data"])); len(card) > 0 {
							seg.Data = card
						}
					case "file":
						if name := onebot.Str(s.Data["name"]); name != "" {
							seg.Data = map[string]any{"name": name}
						}
					}
					segs = append(segs, seg)
				}
				name := strings.TrimSpace(m.Sender.Nickname)
				if name == "" {
					name = strings.TrimSpace(m.Sender.Card)
				}
				if name == "" {
					name = strings.TrimSpace(m.Nickname)
				}
				nodes = append(nodes, store.ForwardNode{Idx: i, ClaimedName: name, Time: time.Unix(m.Time, 0), Segments: segs})
			}
		}
	}
	reason := core.ReasonCode("MSG_ENRICHED")
	if state == "unavailable" {
		reason = "FORWARD_UNAVAILABLE"
	} else if total > len(nodes) {
		reason = "FORWARD_LIMITED"
	}
	var stored bool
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
		for _, file := range files {
			ref := file.PendingRef(p.d.Clock.Now())
			if err := store.Put(ctx, tx, &ref); err != nil {
				return err
			}
		}
		stored = true
		return p.decide(ctx, tx, "message", "m"+itoa(seq), state, reason, map[string]any{"nodes": len(nodes), "total": total})
	})
	if err != nil {
		p.d.Log.Error("保存转发展开结果失败", "msg_seq", seq, "err", err)
		return
	}
	if stored {
		for _, file := range files {
			sink.IngestFile(ctx, file)
		}
	}
}
