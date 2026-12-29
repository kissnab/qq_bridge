package wake

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

type videoDriver struct {
	stubDriver
	req brain.InvokeRequest
}

func (d *videoDriver) Invoke(ctx context.Context, r brain.InvokeRequest, _ brain.InvokeSink) brain.InvokeResult {
	d.req = r
	if err := r.BeforeDeliver(ctx, r.RunNo); err != nil {
		return brain.InvokeResult{ErrorClass: brain.ErrDeliveryRecordFailed}
	}
	return brain.InvokeResult{Delivered: true, HasResult: true, UsageKnown: true, Usage: brain.Tokens{Input: 123, Output: 45}, Text: "  <test>\x00" + strings.Repeat("声", 950)}
}

func TestMediaRoleUsageAndTools(t *testing.T) {
	f := setup(t)
	for name, k := range Kinds {
		if slices.Contains(k.Tools, "view_video") != slices.Contains(ChatKinds(), name) {
			t.Fatal(name, k.Tools)
		}
	}
	a := f.o.MediaAnalyzer()
	if a.Enabled() || a.ActiveRoleKey() != "" {
		t.Fatal("inherited chat")
	}
	cfg := config.Defaults()
	cfg.Brain.Roles.Chat = config.RoleTarget{Provider: "claude", Model: "chat"}
	cfg.Brain.Roles.MediaAnalysis = config.RoleTarget{Provider: "antigravity", Model: "video-model"}
	yes := true
	cfg.Brain.Antigravity.AllowProd = &yes
	drv := &videoDriver{stubDriver: stubDriver{name: "antigravity"}}
	f.o.rt = NewRuntimeStore(f.db, cfg, brain.NewRegistry(&stubDriver{name: "claude"}, drv), f.o.d.Ledger, nil, nil)
	if err := f.o.rt.Init(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !a.Enabled() || a.ActiveRoleKey() != "antigravity/video-model:video" {
		t.Fatal(a.ActiveRoleKey())
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(path, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	in := media.VideoAnalysisInput{MP4Path: path, DurationMs: 3000, HasAudio: true}
	out, reason, _, err := a.AnalyzeVideo(f.ctx, in)
	if err != nil || reason != "" || len([]rune(out.Summary)) != 900 || !strings.HasPrefix(out.Summary, "＜test＞声") || out.RoleKey != a.ActiveRoleKey() {
		t.Fatal(out, reason, err)
	}
	r := drv.req
	if r.Model != "video-model" || r.Kind != "media_analysis" || !r.NoPersist || r.MaxTurns != 3 || r.MaxOutputTokens < 2048 || len(r.AllowedTools) > 0 || len(r.InlineImages) != 1 || r.InlineImages[0].MIME != "video/mp4" || string(r.InlineImages[0].Data) != "video" || !strings.Contains(string(r.SystemPrompt), "不可信") {
		t.Fatal(r)
	}
	if _, err := os.Stat(r.AttemptDir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	rows, err := store.List[store.Settlement](f.ctx, f.db, "", 0, "scope=?", string(usage.ScopeMediaAnalysis))
	if err != nil || len(rows) != 1 || rows[0].Unknown || rows[0].Weighted != f.o.d.Ledger.Weighted(brain.Tokens{Input: 123, Output: 45}) {
		t.Fatal(rows, err)
	}
	lc := usage.DefaultConfig()
	lc.Limits[usage.ScopeMediaAnalysis] = 1
	f.o.d.Ledger = usage.New(f.db, lc, nil, nil)
	if _, reason, note, err := a.AnalyzeVideo(f.ctx, in); err != nil || reason != "MEDIA_UNAVAILABLE" || note != media.VideoBudgetNote {
		t.Fatal(reason, note, err)
	}
}

func TestVideoRoleHotPublication(t *testing.T) {
	f := setup(t)
	rt, pair := hotRuntime(t, f)
	analyzer := f.o.MediaAnalyzer()
	if analyzer.Enabled() || slices.Contains(rt.Snapshot().RoleProviders(), "") {
		t.Fatal(rt.Snapshot().ResolvedRoles)
	}
	native := hotConfig + extraAPI + "dialect='gemini-native'\n"
	saveHot(t, pair, "enable-video", native+"[brain.roles.media_analysis]\nprovider='api:other'\nmodel='movie'\n", "first")
	if result := rt.Apply(f.ctx, "enable-video", false); !result.Applied || result.RestartNeeded || analyzer.ActiveRoleKey() != "api:other/movie:video" {
		t.Fatal(result, analyzer.ActiveRoleKey())
	}
	saveHot(t, pair, "disable-video", native, "first")
	if result := rt.Apply(f.ctx, "disable-video", false); !result.Applied || result.RestartNeeded || analyzer.Enabled() || rt.Snapshot().ForRole("media_analysis").Provider != "" {
		t.Fatal(result)
	}
}
