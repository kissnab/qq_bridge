package video

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

type ProbeResult struct {
	Format, VideoCodec, AudioCodec        string
	DurationMs                            int64
	DisplayWidth, DisplayHeight, Rotation int
	HasAudio                              bool
}
type Prober struct{ FFprobeBin string }

type stream struct {
	Type          string `json:"codec_type"`
	Codec         string `json:"codec_name"`
	Width, Height int
	Duration      string
	Disposition   struct {
		Attached int `json:"attached_pic"`
	}
	Tags     struct{ Rotate string }
	SideData []struct{ Rotation *int } `json:"side_data_list"`
}

// Keep even malformed metadata from consuming unbounded memory.
type probeBuffer []byte

func (b *probeBuffer) Write(p []byte) (int, error) {
	if len(*b)+len(p) > 1<<20 {
		return 0, ErrInvalidVideo
	}
	*b = append(*b, p...)
	return len(p), nil
}

func (p Prober) Probe(ctx context.Context, inputPath string) (ProbeResult, error) {
	var r ProbeResult
	bin := p.FFprobeBin
	if bin == "" {
		bin = "ffprobe"
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	cmd := command(ctx, bin, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", formats, "-print_format", "json", "-show_format", "-show_streams", inputPath)
	var buf probeBuffer
	cmd.Stdout = &buf
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		if unavailable(err) {
			return r, ErrProbeUnavailable
		}
		return r, ErrInvalidVideo
	}
	var data struct {
		Format struct {
			Name     string `json:"format_name"`
			Duration string
		}
		Streams []stream
	}
	if json.Unmarshal(buf, &data) != nil {
		return r, ErrInvalidVideo
	}
	r.Format = data.Format.Name
	var v *stream
	for i := range data.Streams {
		s := &data.Streams[i]
		if s.Type == "audio" && !r.HasAudio {
			r.HasAudio = true
			r.AudioCodec = s.Codec
		}
		if s.Type == "video" && s.Disposition.Attached == 0 && v == nil {
			v = s
		}
	}
	if v == nil || v.Width <= 0 || v.Height <= 0 {
		return r, ErrInvalidVideo
	}
	r.VideoCodec, r.DisplayWidth, r.DisplayHeight = v.Codec, v.Width, v.Height
	if v.Width > MaxDisplaySide || v.Height > MaxDisplaySide {
		return r, ErrTooLarge
	}
	angle, _ := strconv.Atoi(strings.TrimSpace(v.Tags.Rotate))
	for _, side := range v.SideData {
		if side.Rotation != nil {
			angle = *side.Rotation
			break
		}
	}
	r.Rotation = (angle%360 + 360) % 360
	if r.Rotation == 90 || r.Rotation == 270 {
		r.DisplayWidth, r.DisplayHeight = v.Height, v.Width
	}
	duration := data.Format.Duration
	if duration == "" || duration == "N/A" {
		duration = v.Duration
	}
	sec, err := strconv.ParseFloat(duration, 64)
	if err != nil || math.IsNaN(sec) || sec <= 0 {
		return r, ErrInvalidVideo
	}
	if sec > MaxDuration.Seconds() {
		return r, ErrTooLong
	}
	r.DurationMs = int64(math.Round(sec * 1000))
	if r.DurationMs <= 0 {
		return r, ErrInvalidVideo
	}
	return r, nil
}
