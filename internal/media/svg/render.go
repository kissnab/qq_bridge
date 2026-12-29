package svg

import (
	"context"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

type Options struct {
	ResvgBin  string
	FontsDir  string
	CacheDir  string
	MaxEdge   int
	MaxPixels int
	Timeout   time.Duration
}

type Renderer struct {
	opts Options
	sem  chan struct{}
}

func limits(edge, pixels int) (int, int) {
	if edge <= 0 || edge > MaxRenderEdge {
		edge = MaxRenderEdge
	}
	if pixels <= 0 || pixels > MaxRenderPixels {
		pixels = MaxRenderPixels
	}
	return edge, pixels
}

func NewRenderer(opts Options) *Renderer {
	if opts.ResvgBin == "" {
		opts.ResvgBin = "resvg"
	}
	if opts.FontsDir == "" {
		opts.FontsDir = "/usr/share/fonts/opentype/noto"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 3 * time.Second
	}
	opts.MaxEdge, opts.MaxPixels = limits(opts.MaxEdge, opts.MaxPixels)
	return &Renderer{opts: opts, sem: make(chan struct{}, 1)}
}

func ComputeTargetSize(meta Metadata, maxEdge, maxPixels int) (int, int) {
	edge, pixels := limits(maxEdge, maxPixels)
	w, h := meta.Width, meta.Height
	if !meta.HasSize || !(w > 0 && h > 0) || math.IsInf(w, 0) || math.IsInf(h, 0) {
		return edge, 0
	}
	ratio := min(w, h) / max(w, h)
	long := min(edge, pixels)
	for long > 1 && float64(long*long)*ratio > float64(pixels) {
		long--
	}
	short := min(pixels/long, max(1, int(math.Round(float64(long)*ratio))))
	if w < h {
		return short, long
	}
	return long, short
}

func (r *Renderer) checkPNG(path string) (int, int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	w, h := cfg.Width, cfg.Height
	return w, h, err == nil && format == "png" && w > 0 && h > 0 &&
		w <= r.opts.MaxEdge && h <= r.opts.MaxEdge && w*h <= r.opts.MaxPixels
}

// RenderToPNG requires a validated SVG and a caller-owned cache directory.
func (r *Renderer) RenderToPNG(ctx context.Context, svgPath, sha256Hex string, meta Metadata) (string, int, int, error) {
	select {
	case <-ctx.Done():
		return "", 0, 0, ctx.Err()
	case r.sem <- struct{}{}:
	}
	defer func() { <-r.sem }()
	if err := ctx.Err(); err != nil {
		return "", 0, 0, err
	}
	o := r.opts
	if len(sha256Hex) != 64 || o.CacheDir == "" {
		return "", 0, 0, ErrRenderFailed
	}
	if _, err := hex.DecodeString(sha256Hex); err != nil {
		return "", 0, 0, ErrRenderFailed
	}
	cache, err := filepath.Abs(o.CacheDir)
	if err != nil {
		return "", 0, 0, ErrRenderFailed
	}
	path := filepath.Join(cache, fmt.Sprintf("%s_%d.png", sha256Hex, o.MaxEdge))
	if w, h, ok := r.checkPNG(path); ok {
		return path, w, h, nil
	}
	bin, err := exec.LookPath(o.ResvgBin)
	if err != nil {
		return "", 0, 0, ErrRenderUnavailable
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return "", 0, 0, ErrRenderUnavailable
	}
	input, err := filepath.Abs(svgPath)
	if err != nil || os.MkdirAll(cache, 0700) != nil {
		return "", 0, 0, ErrRenderFailed
	}
	tmp, err := os.MkdirTemp(cache, ".render-*")
	if err != nil {
		return "", 0, 0, ErrRenderFailed
	}
	defer os.RemoveAll(tmp)
	res := filepath.Join(tmp, "resources")
	if os.Mkdir(res, 0500) != nil {
		return "", 0, 0, ErrRenderFailed
	}
	args := []string{"--resources-dir", res, "--background", "white", "--languages", "zh-CN,zh,en", "--quiet"}
	if info, err := os.Stat(o.FontsDir); err == nil && info.IsDir() {
		fonts, err := filepath.Abs(o.FontsDir)
		if err != nil {
			return "", 0, 0, ErrRenderFailed
		}
		args = append(args, "--skip-system-fonts", "--use-fonts-dir", fonts)
		for _, flag := range []string{"--font-family", "--sans-serif-family", "--serif-family", "--monospace-family"} {
			args = append(args, flag, "Noto Sans CJK SC")
		}
	}
	w, h := ComputeTargetSize(meta, o.MaxEdge, o.MaxPixels)
	args = append(args, "-w", strconv.Itoa(w))
	if h > 0 {
		args = append(args, "-h", strconv.Itoa(h))
	}
	out := filepath.Join(tmp, "out.png")
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append(args, input, out)...)
	cmd.Dir = res
	cmd.Env = []string{"LC_ALL=C.UTF-8", "LANG=C.UTF-8"}
	if cmd.Run() != nil {
		return "", 0, 0, ErrRenderFailed
	}
	w, h, ok := r.checkPNG(out)
	if !ok || os.Rename(out, path) != nil {
		return "", 0, 0, ErrRenderFailed
	}
	return path, w, h, nil
}
