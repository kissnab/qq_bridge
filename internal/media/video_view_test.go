package media

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/video"
	"github.com/kissnab/claude_bridge/internal/store"
)

type fakeVideoAnalyzer struct {
	key    string
	calls  int
	during func()
}

func (a *fakeVideoAnalyzer) Enabled() bool         { return a.key != "" }
func (a *fakeVideoAnalyzer) ActiveRoleKey() string { return a.key }
func (a *fakeVideoAnalyzer) AnalyzeVideo(_ context.Context, in VideoAnalysisInput) (VideoAnalysisOutput, core.ReasonCode, string, error) {
	a.calls++
	if data, err := os.ReadFile(in.MP4Path); err != nil || string(data) != "mp4" || in.DurationMs != 3000 || !in.HasAudio {
		return VideoAnalysisOutput{}, "MEDIA_UNAVAILABLE", "", fmt.Errorf("bad input %+v", in)
	}
	if a.during != nil {
		a.during()
	}
	return VideoAnalysisOutput{Summary: "视频摘要", RoleKey: a.key}, "", "", nil
}

func videoFixture(t *testing.T) (*fx, *fakeVideoAnalyzer) {
	t.Helper()
	f := svgFixture(t)
	cfg := DefaultConfig(f.dir)
	cfg.VideoDailyPerChat = 1
	cfg.VideoDailyGlobal = 2
	dir := t.TempDir()
	cfg.FFprobeBin, cfg.FFmpegBin = filepath.Join(dir, "probe"), filepath.Join(dir, "encode")
	for path, script := range map[string]string{
		cfg.FFprobeBin: `echo '{"format":{"duration":"3"},"streams":[{"codec_type":"video","width":640,"height":480},{"codec_type":"audio"}]}'`,
		cfg.FFmpegBin: `for last do :; done
printf mp4 > "$last"`,
	} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		w.Write([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	}))
	t.Cleanup(srv.Close)
	f.s = New(f.db, cfg, nil, nil)
	f.s.SetHTTPClient(srv.Client())
	f.s.SetAttachmentResolver(svgResolver(func(ctx context.Context, q onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
		if q.SegType != "video" || q.File != "v.mp4" || q.FileID != "id" {
			t.Errorf("bad query %+v", q)
		}
		return onebot.ResolvedAttachment{URL: srv.URL}, nil
	}))
	a := &fakeVideoAnalyzer{key: "api:v/first:video"}
	f.s.SetVideoAnalyzer(a)
	return f, a
}

func (f *fx) videoMessage(chat core.ChatKey, size string) ViewSpec {
	f.t.Helper()
	now := time.Now()
	var id string
	err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(f.ctx, chat, core.ChatGroup, "", now); err != nil {
			return err
		}
		if _, _, err := tx.SetChatStatus(f.ctx, chat, store.ChatActive, "test", now); err != nil {
			return err
		}
		seq, _, err := tx.InsertMessage(f.ctx, store.Message{Chat: chat, PlatformID: core.NewID("v"), Sender: "qq:1", Kind: core.KindChat, Origin: "realtime", PlatformTime: now, ReceivedAt: now,
			Segments: []core.Segment{{Type: "video", Data: map[string]any{"file": "v.mp4", "file_id": "id", "file_size": size}}}})
		if err != nil {
			return err
		}
		id = fmt.Sprintf("m%d#0", seq)
		return store.Insert(f.ctx, tx, &store.FileRef{OwnerType: "message_seg", OwnerID: id, Chat: chat, MsgSeq: seq, Kind: "video", State: "remote", OrigName: "v.mp4", At: now})
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return ViewSpec{Chat: chat, Ref: id}
}

func (f *fx) viewVideo(spec ViewSpec) VideoViewResult {
	f.t.Helper()
	r, err := f.s.ViewVideo(f.ctx, spec)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestViewVideoDownloadCacheVisibilityAndTTL(t *testing.T) {
	f, a := videoFixture(t)
	spec := f.videoMessage(f.g, "24")
	f.s.SetVideoAnalyzer(nil)
	if r := f.viewVideo(spec); r.Note != VideoDisabledNote || r.Reason != "MEDIA_UNAVAILABLE" {
		t.Fatal(r)
	}
	f.s.SetVideoAnalyzer(a)
	other := core.GroupChat(22)
	if r := f.viewVideo(ViewSpec{Chat: other, Ref: spec.Ref}); r.Summary != "" || f.hits.Load() != 0 {
		t.Fatal(r)
	}
	first := f.viewVideo(spec)
	if first.Reason != "" || first.Summary != "视频摘要" || first.MedID == "" {
		t.Fatal(first)
	}
	for _, ref := range []string{first.MedID, spec.Ref, strings.TrimSuffix(spec.Ref, "#0")} {
		if got := f.viewVideo(ViewSpec{Chat: f.g, Ref: ref}); got != first {
			t.Fatal(got)
		}
		if r := f.viewVideo(ViewSpec{Chat: other, Ref: ref}); r.Summary != "" {
			t.Fatal(r)
		}
	}
	if a.calls != 1 || f.hits.Load() != 1 {
		t.Fatal(a.calls, f.hits.Load())
	}
	if err := os.Remove(f.s.cfg.FFprobeBin); err != nil {
		t.Fatal(err)
	}
	a.key = "api:v/second:video"
	if r := f.viewVideo(spec); r.Summary == "" || a.calls != 2 {
		t.Fatal(r, a.calls)
	}
	p, ok, err := store.Get[store.MediaProbe](f.ctx, f.db, "med_id=?", first.MedID)
	if err != nil || !ok || p.State != "ok" || p.ProbedAt.IsZero() || !p.HasAudio {
		t.Fatal(p, err)
	}
	sums, err := store.List[store.MediaSummary](f.ctx, f.db, "", 0, "prompt_ver=?", "video_v1")
	if err != nil || len(sums) != 2 || sums[0].LastUsedAt.IsZero() || sums[0].CreatedAt.IsZero() {
		t.Fatal(sums, err)
	}
	if entries, err := os.ReadDir(f.s.transcoder.CacheDir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	cache := filepath.Join(f.s.transcoder.CacheDir, sums[0].SHA256+"_480p.mp4")
	if err := os.WriteFile(cache, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](f.ctx, tx, map[string]any{"recalled_at": store.Ms(time.Now())}, "msg_seq=?", first.MsgSeq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{first.MedID, spec.Ref} {
		if r := f.viewVideo(ViewSpec{Chat: f.g, Ref: ref}); r.Summary != "" || r.Reason == "" {
			t.Fatal(r)
		}
	}
	if n, err := f.s.Cleanup(f.ctx, time.Now().Add(49*time.Hour)); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.MediaSummary](f.ctx, f.db, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.MediaProbe](f.ctx, f.db, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

type videoClock struct{ now time.Time }

func (c *videoClock) Now() time.Time { return c.now }

func TestVideoLimits(t *testing.T) {
	f, _ := videoFixture(t)
	clock := &videoClock{time.Now()}
	f.s.clock = clock
	if r := f.viewVideo(f.videoMessage(f.g, "33554433")); r.Reason != "MEDIA_DECODE_LIMIT" || f.hits.Load() != 0 {
		t.Fatal(r)
	}
	if r := f.viewVideo(f.videoMessage(f.g, "")); r.Summary == "" {
		t.Fatal(r)
	}
	next := f.videoMessage(f.g, "")
	if r := f.viewVideo(next); r.Note != VideoDownloadLimitNote {
		t.Fatal(r)
	}
	if r := f.viewVideo(f.videoMessage(core.GroupChat(2), "")); r.Summary == "" {
		t.Fatal(r)
	}
	if r := f.viewVideo(f.videoMessage(core.GroupChat(3), "")); r.Note != VideoDownloadLimitNote {
		t.Fatal(r)
	}
	clock.now = clock.now.AddDate(0, 0, 1)
	if r := f.viewVideo(next); r.Summary == "" || f.hits.Load() != 3 {
		t.Fatal(r, f.hits.Load())
	}
}

func TestVideoEvictionDuringAnalysis(t *testing.T) {
	f, a := videoFixture(t)
	spec := f.videoMessage(f.g, "")
	a.during = func() {
		if n, err := f.s.Cleanup(f.ctx, time.Now().Add(video.VideoKeep+time.Hour)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
	if r := f.viewVideo(spec); a.calls != 1 || r.Summary != "" {
		t.Fatal(r)
	}
	if n, err := store.Count[store.MediaSummary](f.ctx, f.db, "1=1"); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestVideoDiskPool(t *testing.T) {
	f, _ := videoFixture(t)
	now := time.Now()
	if f.s.cfg.VideoMaxDiskMB != 384 || f.s.cfg.VideoKeep != 48*time.Hour {
		t.Fatal(f.s.cfg)
	}
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error {
		for i, kind := range []string{"image", "video", "video"} {
			m := store.Media{ID: fmt.Sprintf("med_%d", i), SHA256: fmt.Sprintf("%064x", i), Kind: kind, Size: 200 << 20, CreatedAt: now, LastSeenAt: now.Add(time.Duration(i) * time.Minute)}
			if err := store.Insert(f.ctx, tx, &m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.Cleanup(f.ctx, now); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := store.Count[store.Media](f.ctx, f.db, "med_id IN ?", []string{"med_0", "med_2"}); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestVideoPendingHandoffAndDuplicate(t *testing.T) {
	f, a := videoFixture(t)
	spec := f.videoMessage(f.g, "")
	resolver := f.s.attachmentResolver()
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.s.SetAttachmentResolver(svgResolver(func(ctx context.Context, _ onebot.AttachmentQuery) (onebot.ResolvedAttachment, error) {
		cancel()
		return onebot.ResolvedAttachment{}, ctx.Err()
	}))
	r, err := f.s.ViewVideo(ctx, spec)
	if err != nil || r.Reason != "MEDIA_PENDING" || len(f.s.jobs) != 1 {
		t.Fatal(r, err)
	}
	if dup := f.viewVideo(spec); dup.Reason != "MEDIA_PENDING" || len(f.s.jobs) != 1 {
		t.Fatal(dup)
	}
	f.s.SetAttachmentResolver(resolver)
	f.s.save(f.ctx, <-f.s.jobs)
	results := make(chan VideoViewResult, 4)
	for range 4 {
		go func() {
			got, err := f.s.ViewVideo(f.ctx, spec)
			if err != nil {
				t.Error(err)
			}
			results <- got
		}()
	}
	for range 4 {
		if got := <-results; got.Summary == "" {
			t.Error(got)
		}
	}
	if a.calls != 1 || f.hits.Load() != 1 || f.s.videoTotal != 1 {
		t.Fatal(a.calls, f.hits.Load(), f.s.videoTotal)
	}
}

func TestRejectedVideoProbeIsCached(t *testing.T) {
	f, a := videoFixture(t)
	spec := f.videoMessage(f.g, "")
	if err := os.WriteFile(f.s.cfg.FFprobeBin, []byte(`#!/bin/sh
echo '{"format":{"duration":"181"},"streams":[{"codec_type":"video","width":640,"height":480}]}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	r := f.viewVideo(spec)
	if r.Reason != "MEDIA_DECODE_LIMIT" {
		t.Fatal(r)
	}
	if err := os.Remove(f.s.cfg.FFprobeBin); err != nil {
		t.Fatal(err)
	}
	if got := f.viewVideo(spec); got.Reason != r.Reason || a.calls != 0 {
		t.Fatal(got)
	}
	if p, ok, err := store.Get[store.MediaProbe](f.ctx, f.db, "med_id=?", r.MedID); err != nil || !ok || p.State != "rejected" || p.Reason != "too_long" {
		t.Fatal(p, err)
	}
}
