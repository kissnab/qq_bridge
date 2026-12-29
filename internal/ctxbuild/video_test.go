package ctxbuild

import (
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestVideoContext(t *testing.T) {
	now := time.Now()
	src := newSource(t.Context(), nil, nil, now)
	src.mediaLoaded[1] = true
	m := store.Message{Seq: 1, Chat: core.GroupChat(1), Segments: []core.Segment{{Type: "video", Data: map[string]any{"file_size": "327680"}}}}
	r := renderer{src: src, videoEnabled: true}
	if got, _ := r.body(m); got != "[视频]" {
		t.Fatal(got)
	}
	for _, tc := range []struct{ state, reason, want string }{
		{"remote", "", "[视频 m1#0，320KB，可用 view_video 解析]"},
		{"saved", "", "[视频 med_x，320KB，可用 view_video 解析]"},
		{"pending", "", "[视频，正在保存]"},
		{"expired", "", "[视频，已过期]"},
		{"failed", "too_large", "[视频，超过处理上限]"},
		{"failed", "invalid_video", "[视频，无法解析]"},
	} {
		src.segFiles["m1#0"] = store.FileRef{Chat: m.Chat, MsgSeq: 1, Kind: "video", MedID: "med_x", State: tc.state, Reason: tc.reason, At: now}
		r.videoEnabled = false
		if got, _ := r.body(m); got != "[视频]" {
			t.Fatal(got)
		}
		r.videoEnabled = true
		if got, _ := r.body(m); got != tc.want {
			t.Fatal(tc, got)
		}
		if tc.state == "remote" && r.videoSeg(m, 0, "33554433") != "[视频，超过处理上限]" {
			t.Fatal("missing limit")
		}
	}
}
