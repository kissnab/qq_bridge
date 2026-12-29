package ops

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type fakeBrainAdmin struct {
	view     wake.BrainStatusView
	lastCall string
	snap     wake.RuntimeSnapshot
}

func (f *fakeBrainAdmin) BrainStatus(context.Context) (wake.BrainStatusView, error) {
	return f.view, nil
}
func (f *fakeBrainAdmin) SwitchBrain(_ context.Context, target string, ov wake.ModelOverrides, force bool, by string) (wake.RuntimeSnapshot, error) {
	f.lastCall = "use:" + target + ":" + ov.Chat + ":" + by
	f.snap.Provider = target
	f.snap.Gen++
	if ov.Chat != "" {
		f.snap.ModelChat = ov.Chat
	}
	return f.snap, nil
}
func (f *fakeBrainAdmin) SetBrainModels(_ context.Context, ov wake.ModelOverrides, by string) (wake.RuntimeSnapshot, error) {
	f.lastCall = "model:" + ov.Chat + ":" + ov.Digest + ":" + by
	f.snap.Gen++
	if ov.Chat != "" {
		f.snap.ModelChat = ov.Chat
	}
	if ov.Digest != "" {
		f.snap.ModelDigest = ov.Digest
	}
	return f.snap, nil
}
func (f *fakeBrainAdmin) ReloadBrain(_ context.Context, force bool) (wake.RuntimeSnapshot, error) {
	f.lastCall = "reload"
	f.snap.Gen++
	return f.snap, nil
}

type fakeChatAdmin struct{}

func (fakeChatAdmin) SetStatus(context.Context, core.ChatKey, store.ChatStatus, string) error {
	return nil
}

type fakeNotif struct{}

func (fakeNotif) SendSystem(context.Context, string) (string, error) { return "", nil }

func TestRegisterBrainAndStatus(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sw := NewStatusWriter(db, filepath.Join(t.TempDir(), "status.json"), nil, nil)
	sw.SetBrain(func(context.Context) (string, int64, string, string) {
		return "claude", 2, "healthy", "claude-opus-5-5"
	})
	o := New(db, fakeChatAdmin{}, NewAlerter(db, fakeNotif{}, nil, nil), fakeNotif{}, sw, core.Identity{SelfQQ: 1, MaintainerQQ: 2}, config.Defaults(), nil, nil)

	fb := &fakeBrainAdmin{
		snap: wake.RuntimeSnapshot{Provider: "claude", Gen: 1, ModelChat: "claude-opus-5-5", ModelChatLow: "claude-sonnet-5-5", ModelDigest: "claude-haiku-5-5", ModelCheck: "claude-haiku-5-5"},
		view: wake.BrainStatusView{
			Runtime:   wake.RuntimeSnapshot{Provider: "claude", Gen: 2, ModelChat: "claude-opus-5-5", ModelChatLow: "claude-sonnet-5-5", ModelDigest: "claude-haiku-5-5", ModelCheck: "claude-haiku-5-5"},
			Effective: store.BrainState{State: "healthy"},
			Shared:    store.BrainState{State: "healthy"},
			Providers: []wake.BrainProviderView{{Provider: "claude", Registered: true, State: "healthy"}},
		},
	}
	o.RegisterBrain(fb)

	st := o.Exec(ctx, EntryLocal, []string{"status"}, "ctl")
	if !strings.Contains(st, "大脑：claude（gen=2，状态=healthy，模型=claude-opus-5-5）") {
		t.Fatalf("unexpected status output: %s", st)
	}

	bs := o.Exec(ctx, EntryQQ, []string{"brain"}, "m1")
	if !strings.Contains(bs, "当前大脑：claude（gen=2") {
		t.Fatalf("unexpected /brain output: %s", bs)
	}

	cfg := config.Defaults()
	cfg.Brain.DigestProvider = "antigravity"
	fb.view.Runtime.ResolvedRoles, err = cfg.ResolveRoles(nil)
	if err != nil {
		t.Fatal(err)
	}
	sw.SetRuntime(func(context.Context) (wake.RuntimeSnapshot, string) {
		return fb.view.Runtime, "healthy"
	})
	for _, args := range [][]string{{"status"}, {"brain", "status"}} {
		got := o.Exec(ctx, EntryLocal, args, "ctl")
		if !strings.Contains(got, "digest=antigravity/") || !strings.Contains(got, "不能运行同步概要") ||
			!strings.Contains(got, "chat_check=claude/") || !strings.Contains(got, "healthcheck=claude/") {
			t.Fatal(got)
		}
	}
	if err := sw.Write(ctx); err != nil {
		t.Fatal(err)
	}
	stored, err := ReadStatusFile(sw.path)
	if err != nil || len(stored.Brain.ResolvedRoles) != 10 || stored.Brain.ResolvedRoles["media_analysis"].Source != "disabled" || stored.Brain.Runtime == nil ||
		stored.Brain.Runtime.ModelCheck != fb.view.Runtime.ModelCheck {
		t.Fatal(stored.Brain, err)
	}

	// QQ 执行 /brain use 需要二次确认
	qqUse := o.Exec(ctx, EntryQQ, []string{"brain", "use", "antigravity", "--force", "gemini-2.5-pro"}, "m2")
	if !strings.Contains(qqUse, "/confirm ") {
		t.Fatalf("expected QQ confirm prompt, got: %s", qqUse)
	}
	parts := strings.Fields(qqUse)
	code := ""
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "/confirm" {
			code = strings.TrimRight(parts[i+1], "。")
			break
		}
	}
	if code == "" {
		t.Fatalf("could not extract confirm code from %q", qqUse)
	}
	conf := o.Exec(ctx, EntryQQ, []string{"confirm", code}, "m3")
	if !strings.Contains(conf, "已切换大脑：antigravity") || fb.lastCall != "use:antigravity:gemini-2.5-pro:qq" {
		t.Fatalf("confirm output=%q lastCall=%q", conf, fb.lastCall)
	}

	// /brain model 直接热改
	mod := o.Exec(ctx, EntryLocal, []string{"brain", "model", "digest", "gemini-3-flash"}, "ctl")
	if !strings.Contains(mod, "gemini-3-flash") || fb.lastCall != "model::gemini-3-flash:ctl" {
		t.Fatalf("model output=%q lastCall=%q", mod, fb.lastCall)
	}
}
