// Package video probes and transcodes untrusted local video attachments.
package video

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

const (
	MaxDownloadBytes   = 32 << 20
	MaxDuration        = 180 * time.Second
	MaxTranscodedBytes = 12 << 20
	TargetShortEdge    = 480
	MaxDisplaySide     = 8192
	ProbeTimeout       = 10 * time.Second
	TranscodeTimeout   = 30 * time.Second
	VideoKeep          = 48 * time.Hour
	MaxVideoDiskMB     = 384
	DailyPerChatLimit  = 10
	DailyGlobalLimit   = 30
)

var (
	ErrTooLarge             = errors.New("too_large")
	ErrTooLong              = errors.New("too_long")
	ErrInvalidVideo         = errors.New("invalid_video")
	ErrProbeUnavailable     = errors.New("probe_unavailable")
	ErrTranscodeUnavailable = errors.New("transcode_unavailable")
	ErrTranscodeFailed      = errors.New("transcode_failed")
	ErrEncodedTooLarge      = errors.New("encoded_too_large")
)

// Exclude playlists and other demuxers that can open additional local files.
const formats = "mov,matroska,webm,avi,flv,mpeg,mpegts,ogg,asf,h264,hevc"

func command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"LC_ALL=C.UTF-8", "LANG=C.UTF-8"}
	cmd.WaitDelay = time.Second
	return cmd
}

func unavailable(err error) bool {
	var pathErr *os.PathError
	var execErr *exec.Error
	return errors.As(err, &pathErr) || errors.As(err, &execErr)
}
