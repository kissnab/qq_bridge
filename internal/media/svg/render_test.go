package svg

import (
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTargetSize(t *testing.T) {
	for _, tc := range []struct {
		meta               Metadata
		edge, pixels, w, h int
	}{
		{Metadata{}, 0, 0, 1024, 0},
		{Metadata{20, 10, true}, 5000, 0, 1024, 512},
		{Metadata{1, 2, true}, 200, 5000, 50, 100},
		{Metadata{1, 1e8, true}, 0, 10, 1, 10},
	} {
		if w, h := ComputeTargetSize(tc.meta, tc.edge, tc.pixels); w != tc.w || h != tc.h {
			t.Fatal(tc, w, h)
		}
	}
}

func TestRenderer(t *testing.T) {
	t.Setenv("TEST_SECRET_KEY", "never pass me")
	dir := t.TempDir()
	bin := filepath.Join(dir, "mock")
	cache := filepath.Join(dir, "cache")
	input := filepath.Join(dir, "group123-secret.svg")
	if err := os.WriteFile(input, []byte("<svg/>"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
test "${TEST_SECRET_KEY+x}" = ""
test "$LANG" = C.UTF-8
test "$LC_ALL" = C.UTF-8
test "$1" = --resources-dir
test "$2" = "$PWD"
test -d "$2"
test -z "$(/bin/ls -A "$2")"
test "$(/usr/bin/stat -c %a "$2")" = 500
test "$3 $4 $5 $6 $7" = "--background white --languages zh-CN,zh,en --quiet"
test "$8" = --skip-system-fonts
test "$9" = --use-fonts-dir
shift 18
test "$1 $2 $3 $4" = "-w 1024 -h 512"
test -f "$5"
/bin/cp "$0.png" "$6"
`
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	fixture := func(w, h int) {
		t.Helper()
		f, err := os.Create(bin + ".png")
		if err != nil {
			t.Fatal(err)
		}
		err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, w, h)))
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
	r := NewRenderer(Options{ResvgBin: bin, FontsDir: dir, CacheDir: cache})
	sum := strings.Repeat("a", 64)
	render := func(hash string) (string, int, int, error) {
		return r.RenderToPNG(t.Context(), input, hash, Metadata{2, 1, true})
	}
	if _, _, _, err := render(sum); err != ErrRenderUnavailable {
		t.Fatal(err)
	}
	write(script)
	fixture(16, 8)
	path, w, h, err := render(sum)
	if err != nil || w != 16 || h != 8 || path != filepath.Join(cache, sum+"_1024.png") {
		t.Fatal(path, w, h, err)
	}
	write("#!/bin/sh\nexit 1\n")
	if hit, _, _, err := render(sum); err != nil || hit != path {
		t.Fatal(hit, err)
	}
	write(script)
	fixture(1025, 1)
	other := strings.Repeat("b", 64)
	if _, _, _, err := render(other); err != ErrRenderFailed {
		t.Fatal(err)
	}
	fixture(20, 10)
	r.opts.MaxPixels = 100
	write("#!/bin/sh\nfor last do :; done\n/bin/cp \"$0.png\" \"$last\"\n")
	if _, _, _, err := render(other); err != ErrRenderFailed {
		t.Fatal(err)
	}
	if cap(r.sem) != 1 {
		t.Fatal("expected single renderer")
	}
	r.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, _, _, err = r.RenderToPNG(ctx, input, other, Metadata{})
	<-r.sem
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	write("#!/bin/sh\nexec /bin/sleep 30\n")
	start := time.Now()
	if _, _, _, err := render(other); err != ErrRenderFailed || time.Since(start) < 2*time.Second || time.Since(start) > 10*time.Second {
		t.Fatal(err, time.Since(start))
	}
	if entries, err := os.ReadDir(cache); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatal(entries, err)
	}
}

func TestConcurrentCacheMiss(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mock")
	input := filepath.Join(dir, "input.svg")
	if err := os.WriteFile(input, []byte("<svg/>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
set -eu
for last do :; done
echo run >> "$0.calls"
/bin/cp "$0.png" "$last"
`), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(bin + ".png")
	if err != nil {
		t.Fatal(err)
	}
	err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 4, 4)))
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	r := NewRenderer(Options{ResvgBin: bin, CacheDir: filepath.Join(dir, "cache")})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	done := make(chan error, 8)
	for range cap(done) {
		go func() {
			<-start
			_, _, _, err := r.RenderToPNG(ctx, input, strings.Repeat("c", 64), Metadata{})
			done <- err
		}()
	}
	close(start)
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if calls, err := os.ReadFile(bin + ".calls"); err != nil || string(calls) != "run\n" {
		t.Fatal(string(calls), err)
	}
}
