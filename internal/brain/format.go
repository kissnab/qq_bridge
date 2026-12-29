// Package brain 是大脑（05 §2–§6）：运行 claude 子进程，读取输出流，计入用量，解析和校验她的回复，对错误分类。
package brain

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// FormatText 是系统提示词中的输出格式（05 §5.1）。P1 使用不含注意力一行的 format_v2a。
const (
	FormatV2a = "format_v2a"
	formatV2a = `输出格式：
- 每条要发的消息单独一行。
- 想引用某条消息时，在那一行开头只写 [引用 m3]（不要在方括号里附带原消息内容）。
- 不想说话时，只输出一行：[沉默]
- 要发很长的内容（比如讲故事）时，单独写成一段：第一行 [长文 标题=…]，最后一行 [/长文]。这段会整体发出，不会分成很多条。
- 不要输出其他内容。`
)

// FormatText 返回某个版本的输出格式文字。
func FormatText(version string) string {
	if version == FormatV2a {
		return formatV2a
	}
	return ""
}

// FormatFixPrompt 是格式校正运行的固定提示词（05 §5.4）。
const FormatFixPrompt = `<system_notice>上一条输出不符合格式，没有发出去。请只按输出格式重新给出要发的消息；不想说话就输出 [沉默]。这一步不要调用工具。</system_notice>`

// FormatFixPromptTooLong 是超限时的提示（05 §5.3）。
const FormatFixPromptTooLong = `<system_notice>上一条输出不符合格式，没有发出去：太长了，可以缩短，或者用 [长文] 整体发。请只按输出格式重新给出要发的消息；不想说话就输出 [沉默]。这一步不要调用工具。</system_notice>`

// ChatReply 是解析后的回复（05 §5.2）。
type ChatReply struct {
	Silent    bool
	Messages  []ReplyMessage
	Attention *AttentionSetting
	LongForm  *LongForm
	Notes     []string // 解析中去掉的东西的原因码（引用无效、注意力不支持等）
}

// ReplyMessage 是一条消息。
type ReplyMessage struct {
	StickerID string
	Text      string
	QuoteOf   int64 // msg_seq；0 表示不引用
}

// LongForm 是 [长文] 段（P-26）。
type LongForm struct {
	Title string
	Body  string
}

// AttentionSetting 是注意力设置（P3）。
type AttentionSetting struct {
	Minutes int
	Note    string
}

// RefResolver 判断她引用的编号能不能引用（04 §7.1）。
type RefResolver interface {
	Resolve(ref string) (seq int64, ok bool, reason string)
}

// Rules 是校验规则（05 §5.3）。都在配置中，按 E05、E09 的样本起步。
type Rules struct {
	Markers        []string // 工具调用一类的标记
	MetaPhrases    []string // 自言自语式的元话语
	MaxStickers    int
	MaxMessages    int
	MaxMessageLen  int
	MaxLongFormLen int
	AttentionMin   int
	AttentionMax   int
}

// DefaultRules 是初始值。
func DefaultRules() Rules {
	return Rules{
		Markers:        []string{"<invoke", "</invoke>", "<function_calls>", "</function_calls>", "<parameter", "<tool_use", "</tool_use>", "antml:"},
		MetaPhrases:    []string{"I shouldn't output", "Let me respond properly", "I need to stop and give", "I should respond", "Let me reconsider"},
		MaxMessages:    5,
		MaxMessageLen:  500,
		MaxLongFormLen: 5000,
		AttentionMin:   5,
		AttentionMax:   720,
	}
}

// Invalid 说明结果为什么无效。Rule 是命中的规则，用于调整规则。
type Invalid struct {
	Rule    string
	TooLong bool
}

func (i *Invalid) Error() string { return "输出无效：" + i.Rule }

var (
	stickerRe   = regexp.MustCompile(`^\[表情包\s+(stk_[A-Za-z0-9_-]+)\]$`)
	stickerLeak = regexp.MustCompile(`[\[【]表情包\s+stk_`)
	quoteHeadRe = regexp.MustCompile(`^(?:\[|【)引用\s*(m\d+)`)
	quoteLeakRe = regexp.MustCompile(`(?:\[|【)引用\s*m\d+`)
	attentionRe = regexp.MustCompile(`^\[注意力\s+分钟=(\d+)(?:\s+备注=(.*))?\]$`)
	longOpenRe  = regexp.MustCompile(`^\[长文(?:\s+标题=(.*))?\]$`)
	englishWord = regexp.MustCompile(`[A-Za-z]{2,}`)
)

// parseQuotePrefix 解析行首引用前缀。兼容标准写法 [引用 m3] 以及模型模仿上下文写出的
// [引用 m3：原消息摘录]（支持全/半角冒号与摘录内嵌套括号如 [引用 m3：[聊天记录（2条）]]）。
func parseQuotePrefix(line string) (ref, rest string, ok bool) {
	loc := quoteHeadRe.FindStringSubmatchIndex(line)
	if loc == nil {
		return "", "", false
	}
	ref = line[loc[2]:loc[3]]
	openBr, closeBr := '[', ']'
	if strings.HasPrefix(line, "【") {
		openBr, closeBr = '【', '】'
	}
	tail := strings.TrimLeft(line[loc[1]:], " \t")
	if tail == "" {
		return "", "", false
	}
	// 标准写法：[引用 m3] 正文
	if strings.HasPrefix(tail, string(closeBr)) {
		return ref, strings.TrimSpace(tail[len(string(closeBr)):]), true
	}
	// 模仿上下文写法：[引用 m3：摘录] 正文 / [引用 m3: 摘录] 正文
	var afterColon string
	switch {
	case strings.HasPrefix(tail, "："):
		afterColon = tail[len("："):]
	case strings.HasPrefix(tail, ":"):
		afterColon = tail[1:]
	default:
		return "", "", false
	}
	depth := 1
	for i, r := range afterColon {
		switch r {
		case openBr:
			depth++
		case closeBr:
			depth--
			if depth == 0 {
				return ref, strings.TrimSpace(afterColon[i+len(string(closeBr)):]), true
			}
		}
	}
	return "", "", false
}

// ParseOptions 是一次解析的上下文。
type ParseOptions struct {
	Refs           RefResolver
	AllowAttention bool // P1 没有支持注意力的唤醒类型
	ChineseContext bool // 上下文中汉字多于英文字母（英文分析泄漏的判断用）
}

// Parse 解析并校验最后一段运行的 result 文本（05 §5.2、§5.3）。返回 *Invalid 时结果无效。
func Parse(text string, opt ParseOptions, r Rules) (ChatReply, error) {
	var out ChatReply
	if rule := leaked(text, r); rule != "" {
		return out, &Invalid{Rule: rule}
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	// 注意力：只认最后一个非空行
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			last = i
			break
		}
	}
	var inLong *LongForm
	var longBody []string
	longCount, stickers := 0, 0
	silent := false
	controlOnly := true
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.Contains(line, "[注意力") && (inLong != nil || i != last || !attentionRe.MatchString(line)) {
			out.Notes = append(out.Notes, "ATTENTION_NOT_ALLOWED")
			continue
		}
		if stickerLeak.MatchString(line) && (inLong != nil || longOpenRe.MatchString(line)) {
			return out, &Invalid{Rule: "sticker_format"}
		}
		if inLong != nil {
			if line == "[/长文]" {
				inLong.Body = strings.Trim(strings.Join(longBody, "\n"), "\n")
				out.LongForm = inLong
				inLong = nil
				continue
			}
			longBody = append(longBody, strings.TrimRight(raw, " \t"))
			continue
		}
		if line == "" {
			continue
		}
		switch {
		case line == "[沉默]":
			silent = true
			continue
		case attentionRe.MatchString(line):
			if i != last {
				break // 不在最后一行：当作普通文本
			}
			m := attentionRe.FindStringSubmatch(line)
			if !opt.AllowAttention {
				out.Notes = append(out.Notes, "ATTENTION_NOT_ALLOWED")
				continue
			}
			n, _ := strconv.Atoi(m[1])
			if n < r.AttentionMin {
				n = r.AttentionMin
			}
			if n > r.AttentionMax {
				n = r.AttentionMax
			}
			note := []rune(strings.TrimSpace(m[2]))
			if len(note) > 100 {
				note = note[:100]
			}
			out.Attention = &AttentionSetting{Minutes: n, Note: string(note)}
			continue
		case longOpenRe.MatchString(line):
			longCount++
			if longCount > 1 {
				return out, &Invalid{Rule: "long_form_twice"}
			}
			m := longOpenRe.FindStringSubmatch(line)
			inLong = &LongForm{Title: strings.TrimSpace(m[1])}
			longBody = nil
			controlOnly = false
			continue
		case line == "[/长文]":
			return out, &Invalid{Rule: "long_form_unopened"}
		}
		msg := ReplyMessage{Text: line}
		if ref, rest, ok := parseQuotePrefix(line); ok {
			msg.Text = rest
			if msg.Text == "" {
				return out, &Invalid{Rule: "empty_message"}
			}
			if opt.Refs != nil {
				if seq, resolved, reason := opt.Refs.Resolve(ref); resolved {
					msg.QuoteOf = seq
				} else {
					out.Notes = append(out.Notes, reason) // 去掉引用、保留文本（05 §5.2）
				}
			}
		}
		if quoteLeakRe.MatchString(msg.Text) {
			return out, &Invalid{Rule: "quote_format"}
		}
		if stickerLeak.MatchString(msg.Text) {
			marker := msg.Text
			if strings.HasPrefix(marker, "【") && strings.HasSuffix(marker, "】") {
				marker = "[" + strings.TrimSuffix(strings.TrimPrefix(marker, "【"), "】") + "]"
			}
			match := stickerRe.FindStringSubmatch(marker)
			if match == nil {
				return out, &Invalid{Rule: "sticker_format"}
			}
			if stickers >= r.MaxStickers {
				out.Notes = append(out.Notes, "STICKER_LIMITED")
				continue
			}
			stickers++
			msg.Text, msg.StickerID = "", match[1]
		}
		controlOnly = false
		out.Messages = append(out.Messages, msg)
	}
	if inLong != nil {
		return out, &Invalid{Rule: "long_form_unclosed"}
	}
	if silent && (len(out.Messages) > 0 || out.LongForm != nil) {
		return out, &Invalid{Rule: "silent_and_messages"}
	}
	if !silent && controlOnly {
		return out, &Invalid{Rule: "control_only"}
	}
	if len(out.Messages) > r.MaxMessages {
		return out, &Invalid{Rule: "too_many_messages", TooLong: true}
	}
	for _, m := range out.Messages {
		if len([]rune(m.Text)) > r.MaxMessageLen {
			return out, &Invalid{Rule: "message_too_long", TooLong: true}
		}
		if opt.ChineseContext && englishLeak(m.Text) {
			return out, &Invalid{Rule: "english_analysis"}
		}
	}
	if out.LongForm != nil {
		if strings.TrimSpace(out.LongForm.Body) == "" {
			return out, &Invalid{Rule: "empty_long_form"}
		}
		if len([]rune(out.LongForm.Body)) > r.MaxLongFormLen {
			return out, &Invalid{Rule: "long_form_too_long", TooLong: true}
		}
	}
	out.Silent = silent
	return out, nil
}

// leaked 检查工具调用标记和元话语（05 §5.3）。06 发送前用同一份列表再检查一次。
func leaked(text string, r Rules) string {
	lower := strings.ToLower(text)
	for _, m := range r.Markers {
		if strings.Contains(lower, strings.ToLower(m)) {
			return "marker:" + m
		}
	}
	for _, p := range r.MetaPhrases {
		if strings.Contains(lower, strings.ToLower(p)) {
			return "meta:" + p
		}
	}
	return ""
}

// Leaked 供 06 发送前的最后检查使用。
func Leaked(text string, r Rules) bool {
	return stickerLeak.MatchString(text) || strings.Contains(text, "[注意力") || quoteLeakRe.MatchString(text) || leaked(text, r) != ""
}

// englishLeak：一条消息有 4 个以上英文单词，并且英文字母多于汉字（E09）。
func englishLeak(s string) bool {
	if len(englishWord.FindAllString(s, -1)) < 4 {
		return false
	}
	han, latin := 0, 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case r < unicode.MaxASCII && unicode.IsLetter(r):
			latin++
		}
	}
	return latin > han
}

// IsChinese 判断一段上下文中汉字是否多于英文字母（05 §5.3 的“中文对话”）。
func IsChinese(s string) bool {
	han, latin := 0, 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case r < unicode.MaxASCII && unicode.IsLetter(r):
			latin++
		}
	}
	return han > latin
}
