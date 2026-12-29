package ctxbuild

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/video"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/weburl"
)

// esc 转义正文中的 & < >（04 §4.3）：别人发的文字无法产生任何标签。方括号不转义。
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// escAttr 转义属性值，并截到 attrMax 字（04 §5.1：属性值最多 20 字）。
func escAttr(s string, attrMax int) string {
	r := []rune(s)
	if attrMax > 0 && len(r) > attrMax {
		s = string(r[:attrMax]) + "…"
	}
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// Tokens 按 00 §6.4 估算：UTF-8 字节数 ÷ 2。
func Tokens(s string) int { return (len(s) + 1) / 2 }

// clock 格式化消息时间：本地时间，精确到分钟；和前一条不在同一天时写日期（04 §4.2）。
type clock struct{ prev time.Time }

func (c *clock) format(t time.Time) string {
	t = t.In(time.Local)
	same := !c.prev.IsZero() && c.prev.In(time.Local).YearDay() == t.YearDay() && c.prev.In(time.Local).Year() == t.Year()
	c.prev = t
	if same {
		return t.Format("15:04")
	}
	return fmt.Sprintf("%d月%d日 %s", int(t.Month()), t.Day(), t.Format("15:04"))
}

// nameSource 给出显示用的名字（04 §4.2：群名片 → QQ 昵称 → 关系网中的称呼）。
type nameSource interface {
	personName(k core.PersonKey) string
	message(seq int64) (store.Message, bool)
	forwardNodes(seq int64) []store.ForwardNode
	mediaState(m store.Message, segIdx int) MediaState
	forwardFile(m store.Message, ownerID string) (MediaState, string)
	segFile(m store.Message, segIdx int) (store.FileRef, bool)
	sticker(m store.Message, segIdx int) (store.StickerMatch, bool)
}

type renderer struct {
	videoEnabled  bool
	b             *Builder
	src           nameSource
	attrMax       int
	visionEnabled bool
}

func (r *renderer) from(m store.Message) string {
	if m.FromSelf {
		if m.OutID != "" {
			return "你"
		}
		return "你的账号"
	}
	for _, n := range []string{m.SenderCard, m.SenderName, r.src.personName(m.Sender)} {
		if strings.TrimSpace(n) != "" {
			return n
		}
	}
	return "某人"
}

// role 只来自可信的顶层发送者（04 §4.2、T-47）。
func (r *renderer) role(m store.Message) string {
	switch {
	case m.FromSelf && m.OutID != "":
		return "self"
	case m.FromSelf:
		return "account"
	case r.b.id.MaintainerQQ != 0 && m.Sender == core.QQPerson(r.b.id.MaintainerQQ):
		return "maintainer"
	}
	return ""
}

// msg 渲染一条消息。maxTokens>0 时正文超出就截取并注明（partial）。
func (r *renderer) msg(m store.Message, ck *clock, maxTokens int, extra string) (string, bool) {
	var attrs strings.Builder
	fmt.Fprintf(&attrs, `ref="m%d" from="%s"`, m.Seq, escAttr(r.from(m), r.attrMax))
	if role := r.role(m); role != "" {
		fmt.Fprintf(&attrs, ` role="%s"`, role)
	}
	fmt.Fprintf(&attrs, ` time="%s"`, ck.format(m.PlatformTime))
	attrs.WriteString(extra)
	body, partial := r.body(m)
	if maxTokens > 0 && Tokens(body) > maxTokens {
		body, partial = cut(body, maxTokens)
	}
	return "<msg " + attrs.String() + ">" + body + "</msg>", partial
}

// stub 只带发送者和时间（04 §5.2）。
func (r *renderer) stub(m store.Message, ck *clock) string {
	return fmt.Sprintf(`<msg ref="m%d" from="%s" time="%s">[内容省略]</msg>`, m.Seq, escAttr(r.from(m), r.attrMax), ck.format(m.PlatformTime))
}

// cut 在正文中截去超出部分并注明（04 §5.3）：不截坏标签，所以只截文字。
func cut(body string, maxTokens int) (string, bool) {
	r := []rune(body)
	// 按字节估算 token：逐字累加
	n, i := 0, 0
	for i = 0; i < len(r); i++ {
		n += len(string(r[i]))
		if (n+1)/2 > maxTokens {
			break
		}
	}
	// 避免截在转义实体中间
	s := string(r[:i])
	if amp := strings.LastIndex(s, "&"); amp >= 0 && !strings.Contains(s[amp:], ";") {
		s = s[:amp]
	}
	return s + "（后面还有约 " + strconv.Itoa(len(r)-i) + " 字）", true
}

// body 按消息段渲染正文（04 §4.2 的表）。
func (r *renderer) body(m store.Message) (string, bool) {
	partial := false
	if !m.RecalledAt.IsZero() {
		return "[一条已撤回的消息]", true
	}
	var b strings.Builder
	for segIdx, s := range m.Segments {
		d := s.Data
		str := func(k string) string {
			if v, ok := d[k]; ok && v != nil {
				return fmt.Sprint(v)
			}
			return ""
		}
		if s.Type == "image" || s.Type == "mface" {
			if stk, ok := r.src.sticker(m, segIdx); ok {
				if r.visionEnabled {
					fmt.Fprintf(&b, "[已收藏表情包 %s：%s，m%d#%d]", esc(stk.ID), esc(stk.Meaning), m.Seq, segIdx)
				} else {
					b.WriteString("[表情包：" + esc(stk.Meaning) + "]")
				}
				continue
			}
		}
		switch s.Type {
		case "sticker":
			b.WriteString("[表情包：" + esc(str("meaning")) + "]")
		case "text":
			b.WriteString(esc(str("text")))
		case "at":
			if d["all"] == true {
				b.WriteString("@全体成员")
			} else if str("person") == string(core.QQPerson(r.b.id.SelfQQ)) {
				b.WriteString("@你")
			} else {
				name := r.src.personName(core.PersonKey(str("person")))
				if name == "" {
					name = "某人"
				}
				b.WriteString("@" + esc(name))
			}
		case "reply":
			quote, clipped := r.replyRef(m)
			partial = partial || clipped
			b.WriteString(quote)
		case "image":
			b.WriteString(r.imageSeg(m, segIdx, str("summary"), str("emoji_id") != ""))
		case "mface":
			label := strings.Trim(str("summary"), "[]")
			if r.visionEnabled && d["has_media"] == true {
				if st := r.src.mediaState(m, segIdx); st == MediaSaved || st == MediaPending {
					b.WriteString(r.imageSeg(m, segIdx, str("summary"), true))
					continue
				}
			}
			if label != "" {
				b.WriteString("[表情包：" + esc(label) + "]")
			} else {
				b.WriteString("[表情包]")
			}
		case "face":
			if n := faceLabel(str); n != "" {
				b.WriteString("[表情：" + esc(n) + "]")
			} else {
				b.WriteString("[表情]")
			}
		case "record":
			b.WriteString("[语音，现在还听不了]")
		case "video":
			b.WriteString(r.videoSeg(m, segIdx, str("file_size")))
		case "forward":
			// 转发中的嵌套节点、媒体或超限内容只交付渲染结果。
			partial = true
			b.WriteString(r.forward(m))
		case "long": // 她自己发的长内容（06 §4）：标题和开头，和 <sending> 的写法一致（04 §5.3）
			text := str("text")
			if t := str("title"); t != "" {
				text = strings.TrimPrefix(strings.TrimPrefix(text, t), "\n\n")
				b.WriteString("[长文《" + esc(t) + "》] ")
			} else {
				b.WriteString("[长文] ")
			}
			if rs := []rune(text); len(rs) > 100 {
				partial = true
				b.WriteString(esc(string(rs[:100])) + fmt.Sprintf("……（共 %d 字）", len(rs)))
			} else {
				b.WriteString(esc(text))
			}
		case "json":
			b.WriteString(renderCard(str))
		case "file":
			b.WriteString(r.fileSeg(m, segIdx, str("name")))
		case "poke":
			b.WriteString("[戳了戳你]")
		default:
			b.WriteString("[未知类型：" + esc(s.Type) + "]")
		}
	}
	return b.String(), partial
}

func (r *renderer) videoSeg(m store.Message, idx int, rawSize string) string {
	if !r.videoEnabled || r.src == nil {
		return "[视频]"
	}
	ref, ok := r.src.segFile(m, idx)
	if !ok || ref.Kind != "video" {
		return "[视频]"
	}
	size, _ := strconv.ParseInt(rawSize, 10, 64)
	label := ""
	if size >= 1<<20 {
		label = fmt.Sprintf("，%.1fMB", float64(size)/(1<<20))
	} else if size > 0 {
		label = fmt.Sprintf("，%dKB", max(1, size/1024))
	}
	var id string
	switch ref.State {
	case "saved":
		id = esc(ref.MedID)
	case "remote":
		if size > video.MaxDownloadBytes {
			return "[视频，超过处理上限]"
		}
		id = fmt.Sprintf("m%d#%d", m.Seq, idx)
	case "pending":
		return "[视频，正在保存]"
	case "expired":
		return "[视频，已过期]"
	case "failed":
		if ref.Reason == "too_large" {
			return "[视频，超过处理上限]"
		}
		return "[视频，无法解析]"
	}
	if id == "" {
		return "[视频]"
	}
	return "[视频 " + id + label + "，可用 view_video 解析]"
}

func (r *renderer) fileSeg(m store.Message, idx int, name string) string {
	plain := "[文件：" + esc(name) + "]"
	if !r.visionEnabled || r.src == nil || !strings.HasSuffix(strings.ToLower(name), ".svg") {
		return plain
	}
	ref, ok := r.src.segFile(m, idx)
	if !ok || ref.Kind != "svg" {
		return plain
	}
	status := "无法预览"
	switch ref.State {
	case "saved":
		if ref.MedID != "" {
			status = esc(ref.MedID) + "，可用 view_image 查看"
		}
	case "remote":
		status = fmt.Sprintf("m%d#%d，可用 view_image 查看", m.Seq, idx)
	case "pending":
		status = "保存中"
	case "expired":
		status = "已过期"
	case "failed":
		if ref.Reason == "too_large" {
			status = "超过大小上限"
		}
	}
	return "[SVG 文件 " + esc(name) + "，" + status + "]"
}

// replyRef 渲染引用（04 §4.2）。被引用的消息只在本会话中查找。
func (r *renderer) replyRef(m store.Message) (string, bool) {
	if m.ReplyToSeq == 0 {
		return "[引用了一条找不到的消息]", false
	}
	t, ok := r.src.message(m.ReplyToSeq)
	if !ok || t.Chat != m.Chat {
		return "[引用了一条找不到的消息]", false
	}
	if t.Kind != core.KindChat {
		return "[引用了一条管理消息]", false
	}
	if t.ForwardState != "" {
		if t.ForwardCount > 0 {
			return fmt.Sprintf("[引用 m%d：[聊天记录（%d条）]]", t.Seq, t.ForwardCount), false
		}
		return fmt.Sprintf("[引用 m%d：[聊天记录]]", t.Seq), false
	}
	rawBody, partial := r.body(t)
	ex := []rune(rawBody)
	if len(ex) > r.b.cfg.QuoteExcerpt {
		truncated := string(ex[:r.b.cfg.QuoteExcerpt]) + "…"
		// IMG-06：若被引用消息含可见图片且引用编号在截断时丢失，将首个可见图片引用保留到摘要末尾
		if r.visionEnabled {
			if ref := r.firstVisibleImageRef(t); ref != "" && !strings.Contains(truncated, ref) {
				truncated += " [" + ref + "]"
			}
		}
		return fmt.Sprintf("[引用 m%d：%s]", t.Seq, truncated), true
	}
	return fmt.Sprintf("[引用 m%d：%s]", t.Seq, rawBody), partial
}

func (r *renderer) isDirectToMe(m store.Message) bool {
	if m.FromSelf {
		return false
	}
	typ, _, _ := core.ParseChat(m.Chat)
	return typ == core.ChatPrivate || m.AtMe || m.ReplyToMe || m.NameMention
}

func (r *renderer) imageSeg(m store.Message, segIdx int, summary string, isEmoji bool) string {
	emojiLabel := ""
	if isEmoji && summary != "" {
		emojiLabel = esc(strings.Trim(summary, "[]"))
	}
	if !r.visionEnabled {
		if emojiLabel != "" {
			return "[表情包：" + emojiLabel + "]"
		}
		return "[图片（当前模式暂不能看图）]"
	}
	st := r.src.mediaState(m, segIdx)
	ref := fmt.Sprintf("m%d#%d", m.Seq, segIdx)
	direct := r.isDirectToMe(m)
	switch st {
	case MediaSaved:
		if emojiLabel != "" {
			if direct {
				return fmt.Sprintf("[表情包：%s，%s，发给你的，可用 view_image 查看]", emojiLabel, ref)
			}
			return fmt.Sprintf("[表情包：%s，%s，未查看]", emojiLabel, ref)
		}
		if direct {
			return fmt.Sprintf("[图片 %s，发给你的，请用 view_image 查看]", ref)
		}
		return fmt.Sprintf("[图片 %s，未查看]", ref)
	case MediaPending:
		if m.Segments[segIdx].Type == "mface" && emojiLabel != "" {
			return fmt.Sprintf("[表情包：%s，%s（正在保存）]", emojiLabel, ref)
		}
		if direct {
			return fmt.Sprintf("[图片 %s（正在保存，若查看失败可告诉对方稍等一下）]", ref)
		}
		return fmt.Sprintf("[图片 %s（正在保存）]", ref)
	default:
		if emojiLabel != "" {
			return "[表情包：" + emojiLabel + "（已无法查看）]"
		}
		return "[图片（已无法查看）]"
	}
}

func (r *renderer) firstVisibleImageRef(m store.Message) string {
	if !m.RecalledAt.IsZero() {
		return ""
	}
	for segIdx, s := range m.Segments {
		if s.Type != "image" && !(s.Type == "mface" && s.Data["has_media"] == true) {
			continue
		}
		st := r.src.mediaState(m, segIdx)
		if st == MediaSaved || (s.Type == "image" && st == MediaPending) {
			return fmt.Sprintf("m%d#%d", m.Seq, segIdx)
		}
	}
	return ""
}

// forward 渲染合并转发（04 §4.2）：节点只有声称的名字，没有 ref 和 role。
func (r *renderer) forward(m store.Message) string {
	switch m.ForwardState {
	case "pending":
		return "[聊天记录，正在读取]"
	case "unavailable":
		return "[聊天记录，已无法查看]"
	}
	nodes := r.src.forwardNodes(m.Seq)
	var b strings.Builder
	fmt.Fprintf(&b, `<forward count="%d">`, m.ForwardCount)
	ck := &clock{}
	for i, n := range nodes {
		if i >= r.b.cfg.ForwardNodes {
			fmt.Fprintf(&b, `<node_omitted count="%d"/>`, m.ForwardCount-i)
			break
		}
		var body strings.Builder
		for _, s := range n.Segments {
			str := func(k string) string {
				if s.Data == nil {
					return ""
				}
				v, ok := s.Data[k]
				if !ok || v == nil {
					return ""
				}
				return fmt.Sprint(v)
			}
			switch s.Type {
			case "text":
				body.WriteString(esc(str("text")))
			case "image", "mface":
				sum := strings.Trim(str("summary"), "[]")
				if owner := str("file_ref"); r.visionEnabled && owner != "" {
					state, id := r.src.forwardFile(m, owner)
					if state == MediaSaved && id != "" {
						if sum != "" {
							body.WriteString("[表情包：" + esc(sum) + "，" + esc(id) + "，未查看]")
						} else {
							body.WriteString("[图片 " + esc(id) + "，未查看]")
						}
						continue
					}
					if state == MediaPending && s.Type == "image" {
						body.WriteString("[图片（正在保存）]")
						continue
					}
				}
				if s.Type == "mface" {
					if sum != "" {
						body.WriteString("[表情：" + esc(sum) + "]")
					} else {
						body.WriteString("[表情]")
					}
				} else if sum != "" {
					body.WriteString("[图片：" + esc(sum) + "]")
				} else {
					body.WriteString("[图片]")
				}
			case "forward":
				if cnt := str("count"); cnt != "" && cnt != "0" {
					body.WriteString("[聊天记录（" + esc(cnt) + "条）]")
				} else {
					body.WriteString("[聊天记录]")
				}
			case "face":
				if nm := faceLabel(str); nm != "" {
					body.WriteString("[表情：" + esc(nm) + "]")
				} else {
					body.WriteString("[表情]")
				}
			case "at":
				if s.Data != nil && s.Data["all"] == true {
					body.WriteString("@全体成员")
				} else if nm := str("name"); nm != "" {
					body.WriteString("@" + esc(nm))
				} else {
					body.WriteString("@某人")
				}
			case "json":
				body.WriteString(renderCard(str))
			case "file":
				if nm := str("name"); nm != "" {
					body.WriteString("[文件：" + esc(nm) + "]")
				} else {
					body.WriteString("[文件]")
				}
			case "video":
				body.WriteString("[视频]")
			case "record":
				body.WriteString("[语音]")
			default:
				body.WriteString("[" + esc(s.Type) + "]")
			}
		}
		fmt.Fprintf(&b, `<node claimed="%s" time="%s">%s</node>`, escAttr(n.ClaimedName, r.attrMax), ck.format(n.Time), body.String())
	}
	if len(nodes) == 0 && m.ForwardCount > 0 {
		fmt.Fprintf(&b, `<node_omitted count="%d"/>`, m.ForwardCount)
	}
	b.WriteString("</forward>")
	return b.String()
}

func faceLabel(str func(string) string) string {
	for _, k := range []string{"name", "summary"} {
		if v := strings.Trim(strings.TrimSpace(str(k)), "[]/"); v != "" {
			return v
		}
	}
	return core.FaceName(str("id"))
}

func renderCard(str func(string) string) string {
	var parts []string
	for _, key := range []string{"source", "title", "desc"} {
		if value := str(key); value != "" {
			parts = append(parts, esc(value))
		}
	}
	card := "[分享卡片]"
	if len(parts) != 0 {
		card = "[分享：" + strings.Join(parts, " · ") + "]"
	}
	if link, _ := weburl.Normalize(str("url")); link != "" && len([]rune(link)) <= 260 {
		card += " 链接：" + esc(link)
	}
	return card
}
