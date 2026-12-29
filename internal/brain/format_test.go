package brain

import (
	"errors"
	"strings"
	"testing"
)

type refs map[string]int64

func (r refs) Resolve(ref string) (int64, bool, string) {
	if s, ok := r[ref]; ok {
		return s, true, ""
	}
	return 0, false, "QUOTE_REF_UNKNOWN"
}

func parse(t *testing.T, text string) (ChatReply, *Invalid) {
	t.Helper()
	out, err := Parse(text, ParseOptions{Refs: refs{"m3": 3}, ChineseContext: true}, DefaultRules())
	var inv *Invalid
	if err != nil && !errors.As(err, &inv) {
		t.Fatal(err)
	}
	return out, inv
}

func TestParseValid(t *testing.T) {
	out, inv := parse(t, "哈哈好\n\n[引用 m3] 对的\n[引用 m9] 这个引用不存在\n[笑] 普通文字")
	if inv != nil {
		t.Fatal(inv)
	}
	if len(out.Messages) != 4 || out.Messages[1].QuoteOf != 3 || out.Messages[2].QuoteOf != 0 || out.Messages[3].Text != "[笑] 普通文字" {
		t.Fatalf("%+v", out)
	}
	if len(out.Notes) != 1 || out.Notes[0] != "QUOTE_REF_UNKNOWN" {
		t.Fatalf("notes %v", out.Notes)
	}
}

func TestParseSilentAndLong(t *testing.T) {
	out, inv := parse(t, "[沉默]")
	if inv != nil || !out.Silent {
		t.Fatalf("%+v %v", out, inv)
	}
	out, inv = parse(t, "好，讲一个\n[长文 标题=小狐狸]\n从前有一只狐狸。\n\n后来它回家了。\n[/长文]")
	if inv != nil || out.LongForm == nil || out.LongForm.Title != "小狐狸" || !strings.Contains(out.LongForm.Body, "\n\n") || len(out.Messages) != 1 {
		t.Fatalf("%+v %v", out, inv)
	}
}

func TestParseInvalid(t *testing.T) {
	cases := map[string]string{
		"好的\n<invoke name=\"x\">":                          "marker:<invoke",
		"[沉默]\n其实我想说":                                      "silent_and_messages",
		"1\n2\n3\n4\n5\n6":                                 "too_many_messages",
		"[长文]\n没有结尾":                                       "long_form_unclosed",
		"[长文]\na\n[/长文]\n[长文]\nb\n[/长文]":                   "long_form_twice",
		"[引用 m3]":                                          "empty_message",
		"It's 00:24, new to the group, not familiar here.": "english_analysis",
		"[注意力 分钟=20 备注=x]":                                 "control_only",
		strings.Repeat("长", 501):                           "message_too_long",
	}
	for text, rule := range cases {
		_, inv := parse(t, text)
		if inv == nil || inv.Rule != rule {
			t.Errorf("%q: got %v, want %s", text, inv, rule)
		}
	}
}

// P1 不支持注意力：忽略并记录，不当作消息
func TestParseAttentionIgnored(t *testing.T) {
	out, inv := parse(t, "好\n[注意力 分钟=20 备注=等会儿]")
	if inv != nil || len(out.Messages) != 1 || out.Attention != nil || out.Notes[0] != "ATTENTION_NOT_ALLOWED" {
		t.Fatalf("%+v %v", out, inv)
	}
}

// 纯英文的正常回复，在英文对话中不判为泄漏
func TestEnglishOKInEnglishContext(t *testing.T) {
	out, err := Parse("sure, see you there tomorrow then", ParseOptions{ChineseContext: false}, DefaultRules())
	if err != nil || len(out.Messages) != 1 {
		t.Fatal(err)
	}
}

func TestAttentionControlNeverSent(t *testing.T) {
	for _, line := range []string{"[注意力 分钟=20 备注=私密]", "[注意力 1]", "[注意力 调整到30"} {
		out, inv := parse(t, line+"\n你好")
		if inv != nil || len(out.Messages) != 1 || out.Messages[0].Text != "你好" || !Leaked(line, DefaultRules()) {
			t.Fatal(line, out, inv)
		}
	}
}

func TestParseQuoteWithExcerptAndLeakGuard(t *testing.T) {
	// 兼容模型模仿上下文写出带原文摘录、嵌套方括号、英文冒号或全角括号的引用前缀
	cases := []struct {
		in      string
		wantRef int64
		wantTxt string
	}{
		{"[引用 m3：而且你最近不是减肥]好算盘，替他胖两斤是吧", 3, "好算盘，替他胖两斤是吧"},
		{"[引用 m3: [聊天记录（2条）]] 这段挺有意思", 3, "这段挺有意思"},
		{"【引用 m3：昨天那句】收到了", 3, "收到了"},
		{"[引用 m9：不存在的原消息] 照样保留正文", 0, "照样保留正文"},
	}
	for _, tc := range cases {
		out, inv := parse(t, tc.in)
		if inv != nil {
			t.Fatalf("%q: unexpected invalid %v", tc.in, inv)
		}
		if len(out.Messages) != 1 || out.Messages[0].QuoteOf != tc.wantRef || out.Messages[0].Text != tc.wantTxt {
			t.Fatalf("%q: got %+v, want ref=%d txt=%q", tc.in, out.Messages, tc.wantRef, tc.wantTxt)
		}
	}

	// 空正文、未闭合或句中残留引用标记必须拦截，禁止裸发
	bad := map[string]string{
		"[引用 m3：只有摘录没正文]":       "empty_message",
		"[引用 m3：没有闭合括号 好算盘":      "quote_format",
		"前面说一句 [引用 m3：句中残留] 后面": "quote_format",
	}
	for in, wantRule := range bad {
		_, inv := parse(t, in)
		if inv == nil || inv.Rule != wantRule {
			t.Fatalf("%q: got %v, want %s", in, inv, wantRule)
		}
		if !Leaked(in, DefaultRules()) {
			t.Fatalf("%q: Leaked should return true", in)
		}
	}
}

func TestStickerReply(t *testing.T) {
	r := DefaultRules()
	opt := ParseOptions{Refs: refs{"m3": 3}}
	for _, line := range []string{"[表情包 stk_a-B_1]", "【表情包 stk_a-B_1】"} {
		if got, err := Parse(line, opt, r); err == nil || len(got.Messages) != 0 || len(got.Notes) != 1 {
			t.Fatal(got, err)
		}
		on := r
		on.MaxStickers = 1
		got, err := Parse("[引用 m3] "+line+"\n好呀\n"+line, opt, on)
		if err != nil || len(got.Messages) != 2 || got.Messages[0] != (ReplyMessage{StickerID: "stk_a-B_1", QuoteOf: 3}) ||
			got.Messages[1].Text != "好呀" || len(got.Notes) != 1 || got.Notes[0] != "STICKER_LIMITED" {
			t.Fatal(got, err)
		}
		for _, bad := range []string{line+"正文", "正文"+line, "1\n2\n3\n4\n5\n"+line, "[长文]\n"+line+"\n[/长文]"} {
			if got, err := Parse(bad, opt, on); err == nil {
				t.Fatal(bad, got)
			}
		}
	}
}
