package ctxbuild

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestSVGContext(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "svg.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().Truncate(time.Millisecond)
	g := core.GroupChat(1)
	cases := []struct {
		state, reason, want string
	}{
		{"saved", "", "med_svg，可用 view_image 查看"},
		{"remote", "", "m2#0，可用 view_image 查看"},
		{"pending", "", "保存中"},
		{"expired", "", "已过期"},
		{"failed", "too_large", "超过大小上限"},
		{"failed", "unsafe_svg", "无法预览"},
		{"pending", "stale", "无法预览"},
	}
	var seqs []int64
	err = db.Write(ctx, func(tx *store.Tx) error {
		for i, tc := range cases {
			seq := int64(i + 1)
			seqs = append(seqs, seq)
			ref := store.FileRef{OwnerType: "message_seg", OwnerID: fmt.Sprintf("m%d#0", seq), MsgSeq: seq,
				Chat: g, Kind: "svg", State: tc.state, Reason: tc.reason, At: now}
			if tc.state == "saved" {
				ref.MedID = "med_svg"
			}
			if tc.reason == "stale" {
				ref.At = now.Add(-mediaPendingWindow)
			}
			if err := store.Insert(ctx, tx, &ref); err != nil {
				return err
			}
		}
		return store.Insert(ctx, tx, &store.FileRef{OwnerType: "forward_node", OwnerID: "m1:fn0#0",
			MsgSeq: 1, Chat: g, State: "saved", MedID: "med_node", At: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	src := newSource(ctx, db, dbMediaStatus{db: db}, now)
	if src.segFiles == nil || src.forwardFiles == nil || src.mediaLoaded == nil || src.mediaStates == nil {
		t.Fatal("missing source maps")
	}
	src.preloadMedia(seqs)
	if len(src.segFiles) != len(cases) || len(src.forwardFiles) != 1 {
		t.Fatal(src.segFiles, src.forwardFiles)
	}
	r := renderer{src: src}
	m := store.Message{Chat: g, Segments: []core.Segment{{Type: "file", Data: map[string]any{"name": "foo.svg"}}}}
	for i, tc := range cases {
		m.Seq = seqs[i]
		r.visionEnabled = true
		if got, _ := r.body(m); got != "[SVG 文件 foo.svg，"+tc.want+"]" {
			t.Fatal(tc, got)
		}
		r.visionEnabled = false
		if got, _ := r.body(m); got != "[文件：foo.svg]" {
			t.Fatal(got)
		}
	}
	r.visionEnabled = true
	m.Seq = 99
	if got, _ := r.body(m); got != "[文件：foo.svg]" {
		t.Fatal(got)
	}
	m.Seq, m.Chat = 1, core.GroupChat(2)
	if _, ok := src.segFile(m, 0); ok {
		t.Fatal("cross-chat ref")
	}
	m.Chat, m.RecalledAt = g, now
	if _, ok := src.segFile(m, 0); ok {
		t.Fatal("recalled ref")
	}
}
