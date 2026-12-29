package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
)

func TestMediaAnalysisOneShot(t *testing.T) {
	home := t.TempDir()
	bin := writeFakeAgy(t, `
IFS= read -r line || true
root="`+inlineMediaRoot(home)+`"
files=("$root"/*.mp4)
test -s "${files[0]}"
[[ "$line" == *"${files[0]}"* && "$line" == *"客观摘要"* ]]
[[ "$*" == *"--add-dir $root"* ]]
test ! -e .agents/mcp_config.json
grep -Fq 'tools: [view_file]' .agents/agents/qq/agent.md
grep -Fq "read_file(${files[0]})" r0.agy-settings.json
grep -Fq 'mcp(*)' r0.agy-settings.json
if grep -Fq 'mcp(bridge/' r0.agy-settings.json; then exit 1; fi
echo '{"event":"init","conversation_id":"v","init":{"agent":"qq"}}'
echo '{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"view_file","tool_info":{"parameters":{"Path":"'${files[0]}'"}}}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"ok","num_turns":2}}'
`)
	d := New(Config{Bin: bin, AuthHome: home, ProxyCheck: func(context.Context) error { return nil }})
	defer d.Close()
	r := brain.InvokeRequest{Kind: "media_analysis", AttemptDir: t.TempDir(), MaxTurns: 3, Model: "video", Deadline: time.Now().Add(10 * time.Second),
		InlineImages: []brain.InlineImage{{MIME: "video/mp4", Data: []byte("video")}}, AllowedTools: []string{"view_image", "history_search"}, MCPServerURL: "http://localhost/unused"}
	res := d.Invoke(t.Context(), r, nil)
	if res.ErrorClass != brain.ErrNone || res.Text != "ok" {
		t.Fatal(res)
	}
	if entries, err := os.ReadDir(inlineMediaRoot(home)); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if inlineImageExt("audio/mpeg") != ".mp3" || inlineImageExt("audio/ogg") != ".ogg" {
		t.Fatal("audio extensions")
	}
	other := filepath.Join(inlineMediaRoot(home), "other.mp4")
	ev := []byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"tool","tool_name":"view_file","tool_info":{"parameters":{"Path":"` + other + `"}}}}`)
	stopped := ""
	d.handle(r, home, nil, ev, newRunState("v"), nil, func(reason string, _ brain.ErrorClass) { stopped = reason })
	if stopped != "unallowed_read_file" {
		t.Fatal(stopped)
	}
}
