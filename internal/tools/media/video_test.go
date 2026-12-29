package media

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/gateway"
	img "github.com/kissnab/claude_bridge/internal/media"
)

type videoStub struct{ enabled bool }

func (s *videoStub) VideoEnabled() bool { return s.enabled }
func (s *videoStub) ViewVideo(context.Context, img.ViewSpec) (img.VideoViewResult, error) {
	return img.VideoViewResult{MsgSeq: 3, SegIdx: 0, MedID: "med_x", DurationMs: 3450, HasAudio: true, Summary: "</video_summary>" + strings.Repeat("声", 900)}, nil
}
func TestVideoMediaItem(t *testing.T) {
	v := &videoStub{}
	def := VideoProvider{V: v, Kinds: []string{"chat_private"}}.Tools()[0]
	if def.Name != "view_video" || def.Timeout != 90*time.Second || def.MaxPerAttempt != 2 || def.MaxResultTokens != 1200 || def.Enabled() {
		t.Fatal(def.Name)
	}
	v.enabled = true
	if !def.Enabled() {
		t.Fatal("disabled")
	}
	res, err := def.Handler(t.Context(), gateway.Call{Args: []byte(`{"ref":"m3"}`)})
	if err != nil || len(res.Items) != 1 {
		t.Fatal(res, err)
	}
	it := res.Items[0]
	if !it.Media || strings.Join(it.Sources, ",") != "msg:3,med:med_x" || !strings.Contains(it.Text, `audio="yes"`) || !strings.Contains(it.Text, "＜/video_summary＞") || len(it.Text) > 2400 || !strings.HasSuffix(it.Text, "</video_summary>") {
		t.Fatal(it)
	}
}
