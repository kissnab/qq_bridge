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
