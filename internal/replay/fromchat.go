package replay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// FromChat 从她所在群的记录生成样例（11 §3.5、P-28）。只在本机。
// 只取 active 的群、kind=chat、未撤回的消息，最多 FromChatMax 条；所有人（包括维护者）都换成代号，她的话仍是她说的。
func (s *Service) FromChat(ctx context.Context, chat core.ChatKey, from, to time.Time, name string) (string, error) {
	typ, _, err := core.ParseChat(chat)
	if err != nil {
		return "", err
	}
	if typ != core.ChatGroup {
		return "", errors.New("只能从群的记录生成样例，不取私聊") // AC-11-17
	}
	c, ok, err := s.db.GetChat(ctx, chat)
	if err != nil {
		return "", err
	}
	if !ok || c.Status != store.ChatActive {
		return "", errors.New("这个群没有准入（active），不能取记录")
	}
	src, err := store.List[store.Message](ctx, s.db, "msg_seq", s.cfg.FromChatMax+1, "chat = ? AND kind = ? AND recalled_at = 0 AND platform_time >= ? AND platform_time <= ?",
		string(chat), string(core.KindChat), store.Ms(from), store.Ms(to))
	if err != nil {
		return "", err
	}
	if len(src) == 0 {
		return "", errors.New("这段时间没有消息")
	}
	if len(src) > s.cfg.FromChatMax {
		return "", fmt.Errorf("超过 %d 条，请缩小时间范围", s.cfg.FromChatMax)
	}
	id := core.NewID("smp")
	if name == "" {
		name = c.DisplayName // 只在本机的样例列表中
	}
	// 代号按人员键分配：同名的两个人得到两个代号（11 §3.6）
	an := newAnonymizer()
	aliasOf := map[core.PersonKey]string{}
	names := map[core.PersonKey][]string{}
	for _, m := range src {
		if m.FromSelf {
			continue
		}
		if _, ok := aliasOf[m.Sender]; !ok {
			aliasOf[m.Sender] = an.newAlias()
		}
		for _, n := range []string{m.SenderCard, m.SenderName} {
			if n != "" {
				names[m.Sender] = append(names[m.Sender], n)
			}
		}
	}
	for k, al := range aliasOf {
		p, _, _ := store.Get[store.Person](ctx, s.db, "person = ?", string(k))
		for _, n := range append(names[k], p.LatestNickname) {
			an.addName(n, al)
		}
	}
	seqOf := map[int64]int{}
	for i, m := range src {
		seqOf[m.Seq] = i + 1
	}
	selfKey := core.QQPerson(s.selfQQ(ctx))
	var msgs []store.SampleMessage
	var sources []store.SampleSource
	for i, m := range src {
		sm := store.SampleMessage{SmpID: id, Seq: i + 1, At: m.PlatformTime}
		switch {
		case m.FromSelf && m.OutID != "":
			sm.Speaker = "self"
		case m.FromSelf:
			sm.Speaker = "account"
		default:
			sm.Speaker, sm.Alias = "member", aliasOf[m.Sender]
		}
		var sig []string
		if m.AtMe {
			sig = append(sig, "at_me")
		}
		if m.ReplyToMe {
			sig = append(sig, "reply_to_me")
		}
		if m.NameMention {
			sig = append(sig, "name_mention")
		}
		sm.Signals = strings.Join(sig, ",")
		for _, sg := range m.Segments {
			switch sg.Type {
			case "at":
				p, _ := sg.Data["person"].(string)
				switch {
				case sg.Data["all"] == true:
					sm.Segments = append(sm.Segments, core.Segment{Type: "text", Data: map[string]any{"text": "@全体成员"}})
				case core.PersonKey(p) == selfKey:
					sm.Segments = append(sm.Segments, core.Segment{Type: "at", Data: map[string]any{"self": true}})
				case aliasOf[core.PersonKey(p)] != "":
					sm.Segments = append(sm.Segments, core.Segment{Type: "at", Data: map[string]any{"alias": aliasOf[core.PersonKey(p)]}})
				default:
					sm.Segments = append(sm.Segments, core.Segment{Type: "text", Data: map[string]any{"text": "@某人"}})
				}
			case "reply":
				if q, ok := seqOf[m.ReplyToSeq]; ok && m.ReplyToSeq != 0 {
					sm.Segments = append(sm.Segments, core.Segment{Type: "reply", Data: map[string]any{"seq": q}})
				} else {
					sm.Segments = append(sm.Segments, core.Segment{Type: "reply", Data: map[string]any{"missing": true}})
				}
			case "text":
				sm.Segments = append(sm.Segments, core.Segment{Type: "text", Data: map[string]any{"text": an.text(fmt.Sprint(sg.Data["text"]))}})
			case "long":
				sm.Segments = append(sm.Segments, core.Segment{Type: "long", Data: map[string]any{"text": an.text(fmt.Sprint(sg.Data["text"]))}})
			case "image":
				// 11 §3.7：已保存的图片复制到样例自己的目录，正式图片按保留期删除后样例仍能重现
				// V-C06：保留经样例匿名化处理的表情包摘要与 emoji_id
				imgData := map[string]any{}
				if sha := s.copyMedia(ctx, id, sg); sha != "" {
					imgData["sha256"] = sha
				} else {
					imgData["unavailable"] = true
				}
				if sm, ok := sg.Data["summary"].(string); ok && sm != "" {
					imgData["summary"] = an.text(sm)
				}
				if eid, ok := sg.Data["emoji_id"]; ok && eid != nil && fmt.Sprint(eid) != "" {
					imgData["emoji_id"] = fmt.Sprint(eid)
				}
				sm.Segments = append(sm.Segments, core.Segment{Type: "image", Data: imgData})
			case "face":
				sm.Segments = append(sm.Segments, core.Segment{Type: "face", Data: map[string]any{}})
			default:
				sm.Segments = append(sm.Segments, core.Segment{Type: "text", Data: map[string]any{"text": "[" + sg.Type + "]"}})
			}
		}
		msgs = append(msgs, sm)
		sources = append(sources, store.SampleSource{SmpID: id, Seq: i + 1, MsgSeq: m.Seq})
	}
	end := src[len(src)-1].PlatformTime
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.Sample{ID: id, Name: name, Source: "chat", State: StateDraft, Count: len(msgs), CreatedAt: s.clock.Now()}); err != nil {
			return err
		}
		for i := range msgs {
			if err := store.Insert(ctx, tx, &msgs[i]); err != nil {
				return err
			}
			if err := store.Insert(ctx, tx, &sources[i]); err != nil {
				return err
			}
		}
		for n, al := range an.alias {
			if err := store.Insert(ctx, tx, &store.SampleAlias{SmpID: id, Original: n, Alias: al}); err != nil {
				return err
			}
		}
		if err := s.autoPoints(ctx, tx, id, msgs); err != nil {
			return err
		}
		// 判断点上当时实际的结果（11 §4.1），生成样例时就确定，回放时不再读取正式数据库
		pts, err := store.List[store.SamplePoint](ctx, tx, "seq", 0, "smp_id = ?", id)
		if err != nil {
			return err
		}
		for _, p := range pts {
			if p.Kind != "mention" {
				continue
			}
			out, reply, err := s.baseline(ctx, tx, chat, src[p.Seq-1].Seq, end)
			if err != nil {
				return err
			}
			if err := store.Insert(ctx, tx, &store.SampleBaseline{SmpID: id, Seq: p.Seq, Outcome: out, Reply: an.text(reply)}); err != nil {
				return err
			}
		}
		return s.decide(ctx, tx, "sample", id, StateDraft, "SAMPLE_IMPORTED", map[string]any{"count": len(msgs), "source": "chat"})
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("样例 %s：%d 条，状态 draft。用 sample show 检查，再 approve", id, len(msgs)), nil
}

func (s *Service) selfQQ(context.Context) int64 { return s.run.Identity.SelfQQ }

// baseline 按正式记录确定这条消息当时的结果（11 §4.1）。
func (s *Service) baseline(ctx context.Context, q store.Querier, chat core.ChatKey, msgSeq int64, end time.Time) (string, string, error) {
	ws, err := store.List[store.Wake](ctx, q, "created_at", 0, "chat = ? AND state <> ?", string(chat), "merged")
	if err != nil {
		return "", "", err
	}
	var w *store.Wake
	for i := range ws {
		for _, t := range ws[i].Triggers {
			if t.MsgSeq == msgSeq {
				w = &ws[i]
			}
		}
	}
	if w == nil {
		return "not_woken", "", nil
	}
	switch w.State {
	case "abandoned", "cancelled":
		return "wake_failed", "", nil
	case "succeeded":
	default:
		return "not_woken", "", nil // 还没有结论（排队、延期）
	}
	att, ok, err := store.Get[store.Attempt](ctx, q, "wak_id = ? AND state = ?", w.ID, "succeeded")
	if err != nil || !ok {
		return "wake_failed", "", err
	}
	if att.StartedAt.After(end) {
		return "outside_sample", "", nil
	}
	outs, err := store.List[store.Outbox](ctx, q, "ordinal", 0, "att_id = ? AND source = ?", att.ID, "reply")
	if err != nil {
		return "", "", err
	}
	if len(outs) == 0 {
		return "silent", "", nil
	}
	var texts []string
	allSent := true
	for _, o := range outs {
		texts = append(texts, o.Text)
		if o.State != store.OutSent {
			allSent = false
		}
	}
	if allSent {
		return "replied_sent", strings.Join(texts, "\n"), nil
	}
	return "replied_unsent", strings.Join(texts, "\n"), nil
}

// copyMedia 把一个已保存的图片复制到 data/samples/<样例>/media/，记入 sample_media。没有保存过的返回空。
func (s *Service) copyMedia(ctx context.Context, smp string, sg core.Segment) string {
	medID, _ := sg.Data["med_id"].(string)
	if medID == "" {
		return ""
	}
	med, ok, err := store.Get[store.Media](ctx, s.db, "med_id = ?", medID)
	if err != nil || !ok {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "media", med.SHA256+med.Ext))
	if err != nil {
		return ""
	}
	dir := filepath.Join(s.dir, "samples", smp, "media")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	name := med.SHA256 + med.Ext
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		return ""
	}
	_ = s.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.InsertIgnore(ctx, tx, &store.SampleMedia{SmpID: smp, SHA256: med.SHA256, Name: name, Size: med.Size})
		return err
	})
	return med.SHA256
}
