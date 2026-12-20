package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
)

func TestWriteSettingsAndAgentForVisionToggle(t *testing.T) {
	d := New(Config{Bin: "agy"})
	authHome := "/srv/data/agy/auth_home"

	// 1. 纯文本模式：必须保留 read_file(*) 全局禁令，agent.md 不附带 offload 提示
	dirText := t.TempDir()
	settingsText := filepath.Join(dirText, "settings.json")
	if err := d.writeSettingsForTools(settingsText, authHome, []string{"history_search"}); err != nil {
		t.Fatal(err)
	}
	rawText, err := os.ReadFile(settingsText)
	if err != nil {
		t.Fatal(err)
	}
	var cfgText struct {
		Permissions struct {
			Deny  []string `json:"deny"`
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(rawText, &cfgText); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cfgText.Permissions.Deny, "read_file(*)") {
		t.Fatalf("text mode must deny read_file(*), got deny=%v", cfgText.Permissions.Deny)
	}
	if err := writeAgentFile(dirText, []byte("base system"), false); err != nil {
		t.Fatal(err)
	}
	agentText, err := os.ReadFile(filepath.Join(dirText, ".agents", "agents", agentName, "agent.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agentText), "tools: []") || strings.Contains(string(agentText), "Resource offloaded") {
		t.Fatalf("text mode agent.md should keep tools: [] and no offload hint: %s", string(agentText))
	}

	// 2. 开启 view_image 模式：移除 read_file(*)，但必须显式封死敏感路径，且 agent.md 包含 offload 提示
	dirVis := t.TempDir()
	settingsVis := filepath.Join(dirVis, "settings.json")
	if err := d.writeSettingsForTools(settingsVis, authHome, []string{"history_search", "view_image"}); err != nil {
		t.Fatal(err)
	}
	rawVis, err := os.ReadFile(settingsVis)
	if err != nil {
		t.Fatal(err)
	}
	var cfgVis struct {
		Permissions struct {
			Deny  []string `json:"deny"`
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(rawVis, &cfgVis); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cfgVis.Permissions.Deny, "read_file(*)") {
		t.Fatalf("vision mode should not globally deny read_file(*)")
	}
	for _, want := range []string{
		"read_file(/etc)",
		"read_file(/srv/config.toml)",
		"read_file(/srv/data/agent.db)",
		"read_file(/srv/data/agy/auth_home/.config)",
	} {
		if !slices.Contains(cfgVis.Permissions.Deny, want) {
			t.Fatalf("vision mode missing sensitive deny rule %q in %v", want, cfgVis.Permissions.Deny)
		}
	}
	if err := writeAgentFile(dirVis, []byte("base system"), true); err != nil {
		t.Fatal(err)
	}
	agentVis, err := os.ReadFile(filepath.Join(dirVis, ".agents", "agents", agentName, "agent.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agentVis), "tools: [view_file]") || !strings.Contains(string(agentVis), "Resource offloaded") || !strings.Contains(string(agentVis), "view_file") {
		t.Fatalf("vision mode agent.md missing tools: [view_file] or offload hint: %s", string(agentVis))
	}
}

func TestIsAllowedOffloadMediaPath(t *testing.T) {
	home := "/srv/data/agy/auth_home"
	cases := []struct {
		path string
		want bool
	}{
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/steps/2/media_0.jpg", true},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/steps/12/media_1.PNG", true},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/mcp/bridge/view_image.json", true},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/mcp/other/secret.json", false},
		{"/etc/hostname", false},
		{"/srv/config.toml", false},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/logs/transcript.jsonl", false},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/steps/2/output.txt", false},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/steps/2/media_0.txt", false},
		{"/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-123/.system_generated/steps/../../settings.json", false},
		{"relative/path/media_0.jpg", false},
	}
	for _, tc := range cases {
		if got := isAllowedOffloadMediaPath(home, tc.path); got != tc.want {
			t.Errorf("isAllowedOffloadMediaPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestHandleReadFileStreamGuard(t *testing.T) {
	d := New(Config{Bin: "agy"})
	home := "/srv/data/agy/auth_home"
	okPath := "/srv/data/agy/auth_home/.gemini/antigravity-cli/brain/conv-1/.system_generated/steps/2/media_0.jpg"
	badPath := "/srv/config.toml"

	makeEv := func(path string) []byte {
		b, _ := json.Marshal(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 3,
				"state":      "ACTIVE",
				"step_type":  "tool",
				"tool_name":  "read_file",
				"tool_info": map[string]any{
					"name":       "read_file",
					"parameters": map[string]any{"Path": path},
				},
			},
		})
		return b
	}

	// 1. 开启 view_image + 合法 offload 图片路径 -> 放行
	var stopped string
	st := newRunState("conv-1")
	d.handle(brain.InvokeRequest{AllowedTools: []string{"mcp__bridge__view_image"}, MaxTurns: 8}, home, nil, makeEv(okPath), st, nil, func(reason string, _ brain.ErrorClass) {
		stopped = reason
	})
	if stopped != "" {
		t.Fatalf("expected valid offload media read to be allowed, got stop=%q", stopped)
	}

	// 2. 开启 view_image + 非法路径 -> 立即阻断
	var stopClass brain.ErrorClass
	st2 := newRunState("conv-1")
	d.handle(brain.InvokeRequest{AllowedTools: []string{"mcp__bridge__view_image"}, MaxTurns: 8}, home, nil, makeEv(badPath), st2, nil, func(reason string, cls brain.ErrorClass) {
		stopped, stopClass = reason, cls
	})
	if stopped != "unallowed_read_file" || stopClass != brain.ErrInvalidOutput {
		t.Fatalf("expected unallowed_read_file/invalid_output, got %q/%s", stopped, stopClass)
	}

	// 3. 纯文本模式（未开放 view_image）+ 哪怕是合法 media_0.jpg -> 立即阻断
	stopped, stopClass = "", ""
	st3 := newRunState("conv-1")
	d.handle(brain.InvokeRequest{AllowedTools: []string{"mcp__bridge__history_search"}, MaxTurns: 8}, home, nil, makeEv(okPath), st3, nil, func(reason string, cls brain.ErrorClass) {
		stopped, stopClass = reason, cls
	})
	if stopped != "unallowed_read_file" || stopClass != brain.ErrInvalidOutput {
		t.Fatalf("text mode must block all read_file, got %q/%s", stopped, stopClass)
	}
}

func TestStageInlineImagesAndGuard(t *testing.T) {
	home := t.TempDir()
	req := brain.InvokeRequest{
		AllowedTools: []string{"mcp__bridge__view_image"},
		Prompt:       []byte("看看这张图"),
		InlineImages: []brain.InlineImage{
			{Ref: "m100#0", MIME: "image/jpeg", Data: []byte("fake-jpg")},
			{Ref: "m100#1", MIME: "image/png", Data: []byte("fake-png")},
		},
	}
	staged, prompt, allowed := stageInlineImages(home, req)
	if len(staged) != 2 {
		t.Fatalf("expected 2 staged files, got %d", len(staged))
	}
	defer func() {
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}()
	if len(allowed) != 2 {
		t.Fatalf("expected 2 allowed paths, got %d", len(allowed))
	}
	if !strings.Contains(string(prompt), "m100#0:") || !strings.Contains(string(prompt), "view_file") {
		t.Fatalf("unexpected prompt: %s", string(prompt))
	}

	var stagedPath string
	for p := range allowed {
		stagedPath = p
		if strings.Contains(p, ".gemini") {
			t.Fatalf("staged file must stay outside .gemini protection boundary: %s", p)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("staged file missing: %v", err)
		}
	}

	d := New(Config{Bin: "agy"})
	settingsPath := filepath.Join(t.TempDir(), "settings.json")
	if err := d.writeSettingsForTools(settingsPath, home, []string{"view_image"}); err != nil {
		t.Fatal(err)
	}
	rawSettings, _ := os.ReadFile(settingsPath)
	if !strings.Contains(string(rawSettings), "read_file("+inlineMediaRoot(home)+"/*)") {
		t.Fatalf("expected read_file allow rule for inline_media in settings: %s", string(rawSettings))
	}
	args := d.args(req, home, settingsPath)
	foundAddDir := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--add-dir" && args[i+1] == inlineMediaRoot(home) {
			foundAddDir = true
		}
	}
	if !foundAddDir {
		t.Fatalf("expected --add-dir %q in args: %v", inlineMediaRoot(home), args)
	}

	makeEv := func(path string) []byte {
		b, _ := json.Marshal(map[string]any{
			"event": "step_update",
			"step_update": map[string]any{
				"step_index": 2,
				"state":      "ACTIVE",
				"step_type":  "tool",
				"tool_name":  "view_file",
				"tool_info":  map[string]any{"name": "view_file", "parameters": map[string]any{"Path": path}},
			},
		})
		return b
	}

	// 允许读取本次落盘的图片
	var stopped string
	d.handle(req, home, allowed, makeEv(stagedPath), newRunState("c1"), nil, func(reason string, _ brain.ErrorClass) { stopped = reason })
	if stopped != "" {
		t.Fatalf("expected staged inline image to be allowed, got %q", stopped)
	}
	// 同 inline_media 目录下其他会话的文件必须阻断
	otherPath := filepath.Join(inlineMediaRoot(home), "media_0_other.jpg")
	d.handle(req, home, allowed, makeEv(otherPath), newRunState("c1"), nil, func(reason string, _ brain.ErrorClass) { stopped = reason })
	if stopped != "unallowed_read_file" {
		t.Fatalf("expected other staged path blocked, got %q", stopped)
	}
}
