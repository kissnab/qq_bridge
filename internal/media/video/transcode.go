package video

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type Transcoder struct {
	FFmpegBin, CacheDir string
	Timeout             time.Duration
	once                sync.Once
	sem                 chan struct{}
}

func (t *Transcoder) Transcode480p(ctx context.Context, inputPath, sha256Hex string) (string, int64, error) {
	if len(sha256Hex) != 64 {
		return "", 0, ErrInvalidVideo
	}
	if _, err := hex.DecodeString(sha256Hex); err != nil {
		return "", 0, ErrInvalidVideo
	}
	t.once.Do(func() { t.sem = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return "", 0, ctx.Err()
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
	}
	if ctx.Err() != nil {
		return "", 0, ctx.Err()
	}
	dir, bin, timeout := t.CacheDir, t.FFmpegBin, t.Timeout
	if dir == "" {
		dir = "data/media_cache/video"
	}
	if bin == "" {
		bin = "ffmpeg"
	}
	if timeout <= 0 {
		timeout = TranscodeTimeout
	}
	dst := filepath.Join(dir, sha256Hex+"_480p.mp4")
	if info, err := os.Lstat(dst); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= MaxTranscodedBytes {
		return dst, info.Size(), nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", 0, err
	}
	tmpDir, err := os.MkdirTemp(dir, ".tmp-")
	if err != nil {
		return "", 0, err
	}
	defer os.RemoveAll(tmpDir)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tmpOut := filepath.Join(tmpDir, "out.mp4")
	// Round the short edge down to even pixels for yuv420p. Uppercase V skips cover art.
	scale := fmt.Sprintf("scale='if(gt(iw,ih),-2,min(%d,trunc(iw/2)*2))':'if(gt(iw,ih),min(%d,trunc(ih/2)*2),-2)'", TargetShortEdge, TargetShortEdge)
	for _, q := range []struct{ crf, rate, buf, fps string }{{"28", "600k", "1200k", "24"}, {"33", "350k", "700k", "12"}} {
		cmd := command(ctx, bin, "-nostdin", "-y", "-protocol_whitelist", "file", "-format_whitelist", formats, "-i", inputPath,
			"-map", "0:V:0", "-map", "0:a:0?", "-sn", "-dn", "-t", strconv.Itoa(int(MaxDuration.Seconds())),
			"-vf", scale, "-c:v", "libx264", "-preset", "veryfast", "-crf", q.crf, "-maxrate", q.rate, "-bufsize", q.buf, "-pix_fmt", "yuv420p", "-r", q.fps,
			"-c:a", "aac", "-ac", "1", "-b:a", "48k", "-movflags", "+faststart", tmpOut)
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return "", 0, ctx.Err()
			}
			if unavailable(err) {
				return "", 0, ErrTranscodeUnavailable
			}
			return "", 0, ErrTranscodeFailed
		}
		info, err := os.Lstat(tmpOut)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return "", 0, ErrTranscodeFailed
		}
		if info.Size() > MaxTranscodedBytes {
			continue
		}
		if err := os.Rename(tmpOut, dst); err != nil {
			return "", 0, err
		}
		return dst, info.Size(), nil
	}
	return "", 0, ErrEncodedTooLarge
}
