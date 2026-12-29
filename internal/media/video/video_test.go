package video

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mock(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "mock")
	t.Setenv("BUSINESS_SECRET", "hidden")
	header := `#!/bin/sh
set -eu
test "$LC_ALL" = C.UTF-8
test "$LANG" = C.UTF-8
test -z "${BUSINESS_SECRET-}"
case " $* " in *" -protocol_whitelist file "*) ;; *) exit 12;; esac
for last do :; done
`
	if err := os.WriteFile(bin, []byte(header+script), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestProbe(t *testing.T) {
	p := Prober{FFprobeBin: mock(t, `cat "$last"`)}
	path := filepath.Join(t.TempDir(), "video")
	const cover = `{"codec_type":"video","disposition":{"attached_pic":1},"width":10,"height":10}`
	const audio = `{"codec_type":"audio","codec_name":"aac"}`
	const streamJSON = `{"codec_type":"video","codec_name":"h264","width":640,"height":480,"duration":"3.45","tags":{"rotate":"90"}}`
	for _, tc := range []struct {
		streams, duration string
		want              error
	}{
		{cover + "," + audio + "," + streamJSON, "N/A", nil},
		{audio + "," + strings.Replace(streamJSON, `"tags":{"rotate":"90"}`, `"side_data_list":[{"rotation":-90}]`, 1), "3.45", nil},
		{audio, "1", ErrInvalidVideo}, {cover, "1", ErrInvalidVideo}, {streamJSON, "0", ErrInvalidVideo},
		{streamJSON, "180.01", ErrTooLong}, {strings.Replace(streamJSON, "640", "8193", 1), "3", ErrTooLarge},
	} {
		data := `{"format":{"format_name":"mp4","duration":"` + tc.duration + `"},"streams":[` + tc.streams + `]}`
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		r, err := p.Probe(t.Context(), path)
		if err != tc.want {
			t.Fatal(tc, r, err)
		}
		if err == nil && (r.Format != "mp4" || r.VideoCodec != "h264" || !r.HasAudio || r.AudioCodec != "aac" || r.DisplayWidth != 480 || r.DisplayHeight != 640 || r.DurationMs != 3450 || r.Rotation%180 != 90) {
			t.Fatal(r)
		}
	}
	if _, err := (Prober{FFprobeBin: path + ".missing"}).Probe(t.Context(), path); err != ErrProbeUnavailable {
		t.Fatal(err)
	}
}

func TestTranscodeFallbackAndCache(t *testing.T) {
	bin := mock(t, `
echo "$*" >> "$0.log"
case "$*" in
 *"-crf 28 -maxrate 600k -bufsize 1200k"*"-r 24"*) truncate -s 12582913 "$last";;
 *"-crf 33 -maxrate 350k -bufsize 700k"*"-r 12"*) printf mp4 > "$last";;
 *) exit 3;;
esac`)
	tr := &Transcoder{FFmpegBin: bin, CacheDir: t.TempDir()}
	sum := strings.Repeat("a", 64)
	for range 2 {
		path, size, err := tr.Transcode480p(t.Context(), "input", sum)
		if err != nil || size != 3 || path != filepath.Join(tr.CacheDir, sum+"_480p.mp4") {
			t.Fatal(path, size, err)
		}
	}
	log, err := os.ReadFile(bin + ".log")
	if err != nil || strings.Count(string(log), "libx264") != 2 || !strings.Contains(string(log), "480") || !strings.Contains(string(log), "+faststart") {
		t.Fatal(string(log), err)
	}
	entries, err := os.ReadDir(tr.CacheDir)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}

func TestTranscodeErrorsAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   error
	}{
		{`truncate -s 12582913 "$last"`, ErrEncodedTooLarge},
		{`touch "$last"`, ErrTranscodeFailed},
		{`exit 1`, ErrTranscodeFailed},
		{`exec sleep 5`, context.DeadlineExceeded},
	} {
		tr := &Transcoder{FFmpegBin: mock(t, tc.script), CacheDir: t.TempDir()}
		if tc.want == context.DeadlineExceeded {
			tr.Timeout = 100 * time.Millisecond
		}
		if _, _, err := tr.Transcode480p(t.Context(), "input", strings.Repeat("b", 64)); !errors.Is(err, tc.want) {
			t.Fatal(tc, err)
		}
		if entries, err := os.ReadDir(tr.CacheDir); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
	}
}

func TestTranscodeSingleWorker(t *testing.T) {
	tr := &Transcoder{CacheDir: t.TempDir(), FFmpegBin: mock(t, `
mkdir "$0.busy"
sleep 0.1
rmdir "$0.busy"
echo ok > "$last"`)}
	errs := make(chan error, 3)
	for _, char := range []string{"a", "b", "c"} {
		go func() { _, _, err := tr.Transcode480p(t.Context(), "input", strings.Repeat(char, 64)); errs <- err }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	tr.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := tr.Transcode480p(ctx, "input", strings.Repeat("d", 64)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	<-tr.sem
}
