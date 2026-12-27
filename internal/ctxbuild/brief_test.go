package ctxbuild

import (
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestChatBriefContextFiltersThirdPartyPrivateEpisodes(t *testing.T) {
	f := setup(t)
	maintChat := core.PrivateChat(maint)
	otherPriv := core.PrivateChat(other)

	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, maintChat, core.ChatPrivate, "维护者", f.now); err != nil {
			return err
		}
		if err := store.Insert(f.ctx, tx, &store.MindDoc{
			DocID: "overview:2026-11-07", DocKind: "overview", VerID: "ver_ov1",
			Content: "昨天群里讨论了新版本更新。", UpdatedAt: f.now,
		}); err != nil {
			return err
		}
		for _, ep := range []store.Episode{
			{EpID: "ep_g", VerID: "v1", SesID: "s1", Chat: f.g, Summary: "测试群里大家聊了冬至吃饺子", Topics: []string{}, Speakers: []string{}, ReflectedDay: "2026-11-07", ToTime: f.now, CreatedAt: f.now, UpdatedAt: f.now},
			{EpID: "ep_m", VerID: "v2", SesID: "s2", Chat: maintChat, Summary: "维护者问了新配置的效果", Topics: []string{}, Speakers: []string{}, ReflectedDay: "2026-11-07", ToTime: f.now, CreatedAt: f.now, UpdatedAt: f.now},
			{EpID: "ep_p", VerID: "v3", SesID: "s3", Chat: otherPriv, Summary: "第三方绝密私聊内容SECRET_XYZ", Topics: []string{}, Speakers: []string{}, ReflectedDay: "2026-11-07", ToTime: f.now, CreatedAt: f.now, UpdatedAt: f.now},
		} {
			if err := store.Insert(f.ctx, tx, &ep); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	res, err := f.b.Build(f.ctx, BuildSpec{
		Att: "att_brief", Ses: "ses_brief", NewSession: true,
		Chat: maintChat, Kind: "chat_brief", BriefDay: "2026-11-07",
	})
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(res.Prompt)
	for _, want := range []string{"每日早间向维护者汇报", "昨天群里讨论了新版本更新", "测试群", "冬至吃饺子", "维护者问了新配置的效果"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected %q in chat_brief prompt, got:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "SECRET_XYZ") {
		t.Fatalf("third-party private episode leaked into maintainer brief prompt:\n%s", prompt)
	}
}

func TestCheckReadOnlyPrompt(t *testing.T) {
	f := setup(t)
	res, err := f.b.Build(f.ctx, BuildSpec{
		Att: "att_ro", Ses: "ses_ro", NewSession: true,
		Chat: f.g, Kind: "chat_check", ReadOnlyCheck: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(res.Prompt)
	if !strings.Contains(prompt, "不可主动发言") || !strings.Contains(prompt, "[沉默]") {
		t.Fatalf("expected read-only check notice in prompt, got:\n%s", prompt)
	}
}

func TestForwardRichRenderAndQuoteSummary(t *testing.T) {
	f := setup(t)
	var fwdSeq, repSeq int64
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		var err error
		fwdSeq, _, err = tx.InsertMessage(f.ctx, store.Message{
			Chat: f.g, Kind: core.KindChat, Sender: core.QQPerson(other), SenderName: "群友A",
			PlatformID: "p_fwd_1",
			Segments:      []core.Segment{{Type: "forward", Data: map[string]any{"forward_id": "fw_1"}}},
			ForwardState:  "done", ForwardCount: 2,
			PlatformTime:  f.now, ReceivedAt: f.now,
		})
		if err != nil {
			return err
		}
		if err := tx.SetForward(f.ctx, fwdSeq, "done", 2, []store.ForwardNode{
			{Idx: 0, ClaimedName: "MapleZero", Time: f.now, Segments: []core.Segment{
				{Type: "text", Data: map[string]any{"text": "啥子回去吧"}},
				{Type: "image", Data: map[string]any{"summary": "[动画表情]"}},
				{Type: "json", Data: map[string]any{"source": "哔哩哔哩", "title": "演示视频"}},
				{Type: "json", Data: map[string]any{"title": "带链接", "url": "https://example.com/a?utm_source=x&id=2"}},
			}},
			{Idx: 1, ClaimedName: "幻月", Time: f.now, Segments: []core.Segment{
				{Type: "forward", Data: map[string]any{"nested": true, "count": 4}},
			}},
		}); err != nil {
			return err
		}
		repSeq, _, err = tx.InsertMessage(f.ctx, store.Message{
			Chat: f.g, Kind: core.KindChat, Sender: core.QQPerson(other), SenderName: "群友B",
			PlatformID: "p_rep_1",
			AtMe:          true, ReplyToSeq: fwdSeq,
			Segments: []core.Segment{
				{Type: "reply", Data: map[string]any{"platform_id": "1"}},
				{Type: "text", Data: map[string]any{"text": "这是什么"}},
			},
			Text: "这是什么", PlatformTime: f.now, ReceivedAt: f.now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res, err := f.b.Build(f.ctx, BuildSpec{
		Att: "att_fwd", Ses: "ses_fwd", NewSession: true,
		Chat: f.g, Kind: "chat_mention", FromSeq: 0, ToSeq: repSeq, Triggers: []int64{repSeq},
	})
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(res.Prompt)
	for _, want := range []string{"啥子回去吧", "[图片：动画表情]", "[分享：哔哩哔哩 · 演示视频]", "[分享：带链接] 链接：https://example.com/a?id=2", "[聊天记录（4条）]", "[引用 m" + itoa(fwdSeq) + "：[聊天记录（2条）]]"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("expected %q in rendered prompt, got:\n%s", want, prompt)
		}
	}
}

func TestShareCardURL(t *testing.T) {
	const base = "[分享：来源 · 标题 · 介绍]"
	for raw, suffix := range map[string]string{
		"https://EXAMPLE.org/a/?utm_source=x&id=3&b=1#top": " 链接：https://example.org/a?b=1&amp;id=3",
		"http://example.org/?spm=x": " 链接：http://example.org",
		"": "", "javascript:alert(1)": "", "https:///bad": "", "ftp://example.org": "",
		"https://example.org/" + strings.Repeat("x", 261): "",
	} {
		data := map[string]any{"source": "来源", "title": "标题", "desc": "介绍"}
		if raw != "" {
			data["url"] = raw
		}
		got, _ := (&renderer{}).body(store.Message{Segments: []core.Segment{{Type: "json", Data: data}}})
		if got != base+suffix {
			t.Errorf("%q: %q", raw, got)
		}
	}
	if !strings.Contains(CtxGuideV3, "<web_page>") || !strings.Contains(CtxGuideV3, "web_fetch") {
		t.Fatal("missing web page guidance")
	}
}

func TestPlanGuide(t *testing.T) {
	if strings.Count(CtxGuideV3, "plan_create") != 1 || !strings.Contains(CtxGuideV3, "避免滥用或重复创建") {
		t.Fatal("missing or repeated plan guidance")
	}
}
