package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

const (
	maxDecodeSide   = 16384
	maxDecodePixels = 40_000_000 // 40 MP 解压炸弹上限（10 §5.3）
	maxEncodedSoft  = 1 << 20    // 1 MiB：超出则降质量至 65 重编
	maxEncodedHard  = 2 << 20    // 2 MiB：仍超出则拒绝返回
	pendingWindow   = 60 * time.Second
)

// RefKey 标识一条消息顶层 segments 数组的零基段位。
type RefKey struct {
	Seq    int64
	SegIdx int
}

// ViewSpec 是看图请求的入参。
type ViewSpec struct {
	Chat core.ChatKey
	Ref  string
}

// PreparedImage 是已解码、缩放、压缩好的模型输入图片。
type PreparedImage struct {
	Data      []byte
	MIME      string
	OrigW     int
	OrigH     int
	Width     int
	Height    int
	EstTokens int64
	IsGIF     bool
}

// ViewResult 是 Viewer.View 的返回。Image 为 nil 时表示受控不可查看（Reason + Note 标明原因）。
type ViewResult struct {
	IsSVG     bool
	ExtraText string
	MsgSeq    int64
	SegIdx    int
	MedID     string
	Image     *PreparedImage
	Reason    core.ReasonCode
	Note      string
	ArgErr    string // 非空表示参数不合法（由 tools/media 转为 gateway.ArgError）
}

// Viewer 抽象生产空间与回放空间的看图实现（10 §5.2、§8.2）。
type Viewer interface {
	View(ctx context.Context, spec ViewSpec) (ViewResult, error)
}

// ParseRef 解析 "m1234#2" 或 "m1234"。
func ParseRef(ref string) (seq int64, segIdx int, hasIdx bool, err error) {
	s := strings.TrimSpace(ref)
	if !strings.HasPrefix(s, "m") || len(s) < 2 {
		return 0, 0, false, errors.New("ref 要写成 m1234#0 这样的图片编号")
	}
	body := s[1:]
	if i := strings.IndexByte(body, '#'); i >= 0 {
		seqStr, idxStr := body[:i], body[i+1:]
		seq, err = strconv.ParseInt(seqStr, 10, 64)
		if err != nil || seq <= 0 {
			return 0, 0, false, errors.New("ref 要写成 m1234#0 这样的图片编号")
		}
		segIdx, err = strconv.Atoi(idxStr)
		if err != nil || segIdx < 0 {
			return 0, 0, false, errors.New("ref 中的段号必须是非负整数，例如 m1234#0")
		}
		return seq, segIdx, true, nil
	}
	seq, err = strconv.ParseInt(body, 10, 64)
	if err != nil || seq <= 0 {
		return 0, 0, false, errors.New("ref 要写成 m1234#0 这样的图片编号")
	}
	return seq, 0, false, nil
}

// EstimateImageTokens 按 00 §6.4 公式估算压缩后图片的输入 token。
func EstimateImageTokens(w, h int) int64 {
	if w <= 0 || h <= 0 {
		return 200
	}
	return int64(math.Ceil(float64(w)*float64(h)/750.0*1.25)) + 200
}

// PrepareImage 读取磁盘原图，执行解压炸弹检查、GIF 取首帧、等比缩放与白底 JPEG 压缩（10 §5.3）。
// 生产空间与回放空间共用此函数。
func PrepareImage(path string, maxEdge, jpegQuality int) (*PreparedImage, core.ReasonCode, error) {
	if maxEdge <= 0 {
		maxEdge = 1024
	}
	if jpegQuality < 1 || jpegQuality > 100 {
		jpegQuality = 82
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "MEDIA_FILE_MISSING", nil
		}
		return nil, "MEDIA_UNAVAILABLE", err
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, "MEDIA_UNAVAILABLE", nil
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxDecodeSide || cfg.Height > maxDecodeSide || int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return nil, "MEDIA_DECODE_LIMIT", nil
	}

	var src image.Image
	isGIF := format == "gif"
	if isGIF {
		src, err = gif.Decode(bytes.NewReader(raw))
	} else {
		src, _, err = image.Decode(bytes.NewReader(raw))
	}
	if err != nil {
		return nil, "MEDIA_UNAVAILABLE", nil
	}

	b := src.Bounds()
	origW, origH := b.Dx(), b.Dy()
	if origW <= 0 || origH <= 0 {
		return nil, "MEDIA_UNAVAILABLE", nil
	}
	dstW, dstH := fitEdge(origW, origH, maxEdge)

	// 铺白底合成（透明 PNG/WebP 避免黑底），同时完成等比缩放
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	if dstW == origW && dstH == origH {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
	} else {
		// 先缩放到中间 RGBA 再与白底混合，保证半透明边缘无黑边
		scaled := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		draw.BiLinear.Scale(scaled, scaled.Bounds(), src, b, draw.Src, nil)
		draw.Draw(dst, dst.Bounds(), scaled, image.Point{}, draw.Over)
	}

	encoded, err := encodeJPEG(dst, jpegQuality)
	if err != nil {
		return nil, "MEDIA_UNAVAILABLE", err
	}
	if len(encoded) > maxEncodedSoft && jpegQuality > 65 {
		if smaller, err := encodeJPEG(dst, 65); err == nil {
			encoded = smaller
		}
	}
	if len(encoded) > maxEncodedHard {
		return nil, "MEDIA_ENCODE_TOO_LARGE", nil
	}

	return &PreparedImage{
		Data:      encoded,
		MIME:      "image/jpeg",
		OrigW:     origW,
		OrigH:     origH,
		Width:     dstW,
		Height:    dstH,
		EstTokens: EstimateImageTokens(dstW, dstH),
		IsGIF:     isGIF,
	}, "", nil
}

func fitEdge(w, h, maxEdge int) (int, int) {
	if w <= maxEdge && h <= maxEdge {
		return w, h
	}
	if w >= h {
		nh := int(math.Round(float64(h) * float64(maxEdge) / float64(w)))
		if nh < 1 {
			nh = 1
		}
		return maxEdge, nh
	}
	nw := int(math.Round(float64(w) * float64(maxEdge) / float64(h)))
	if nw < 1 {
		nw = 1
	}
	return nw, maxEdge
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

type ResolvedFile struct {
	SHA256   string
	MedID    string
	Kind     string
	MIME     string
	OrigName string
	Path     string
	MsgSeq   int64
	SegIdx   int
}

// ResolveFileForChat 只从本会话仍可见的引用解析文件。原名随引用走，避免泄露其他会话的文件名。
func (s *Service) ResolveFileForChat(ctx context.Context, chat core.ChatKey, medID string) (ResolvedFile, core.ReasonCode, error) {
	if medID == "" || chat == "" {
		return ResolvedFile{}, "MEDIA_NOT_FOUND", nil
	}
	ref, ok, err := s.db.VisibleFile(ctx, chat, medID)
	if err != nil {
		return ResolvedFile{}, "", err
	}
	if !ok {
		return ResolvedFile{}, "MEDIA_NOT_FOUND", nil
	}
	file := ResolvedFile{MedID: medID, MsgSeq: ref.MsgSeq, SegIdx: ref.SegIdx, OrigName: ref.OrigName}
	switch ref.State {
	case "expired":
		return file, "MEDIA_EXPIRED", nil
	case "pending":
		if s.clock.Now().Sub(time.UnixMilli(ref.At)) < pendingWindow {
			return file, "MEDIA_PENDING", nil
		}
		return file, "MEDIA_UNAVAILABLE", nil
	case "saved":
	default:
		return file, "MEDIA_UNAVAILABLE", nil
	}
	m, found, err := store.Get[store.Media](ctx, s.db, "med_id = ?", medID)
	if err != nil {
		return ResolvedFile{}, "", err
	}
	if !found {
		return file, "MEDIA_FILE_MISSING", nil
	}
	file.Kind, file.MIME, file.Path, file.SHA256 = m.Kind, m.MIME, s.Path(m), m.SHA256
	if info, err := os.Stat(file.Path); os.IsNotExist(err) {
		return file, "MEDIA_FILE_MISSING", nil
	} else if err != nil || !info.Mode().IsRegular() {
		return file, "MEDIA_UNAVAILABLE", nil
	}
	return file, "", nil
}

// IsImageCandidate 用于按消息选图，避免无图表情占用图片名额。
func IsImageCandidate(seg core.Segment) bool {
	return seg.Type == "image" || (seg.Type == "mface" && (seg.Data["has_media"] == true || seg.Data["med_id"] != nil))
}

// View 实现生产空间的看图查询与预处理（10 §5.2）。
func (s *Service) View(ctx context.Context, spec ViewSpec) (ViewResult, error) {
	if id := strings.TrimSpace(spec.Ref); strings.HasPrefix(id, "med_") {
		file, reason, err := s.ResolveFileForChat(ctx, spec.Chat, id)
		res := ViewResult{MsgSeq: file.MsgSeq, SegIdx: -1, MedID: file.MedID, Reason: reason}
		if err != nil || reason != "" {
			return res, err
		}
		if file.Kind == "svg" {
			file.SegIdx = -1
			return s.prepareSVG(ctx, file)
		}
		if file.Kind != "image" {
			res.Reason = "MEDIA_UNAVAILABLE"
			res.Note = "暂不支持用 view_image 查看该文件类型。"
			return res, nil
		}
		res.Image, res.Reason, err = PrepareImage(file.Path, s.cfg.MaxEdge, s.cfg.JPEGQuality)
		return res, err
	}
	seq, segIdx, hasIdx, err := ParseRef(spec.Ref)
	if err != nil {
		return ViewResult{ArgErr: err.Error()}, nil
	}
	m, err := s.db.GetMessage(ctx, seq)
	if err != nil {
		return ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_VISIBLE"}, nil
	}
	if m.Chat != spec.Chat || m.Kind != core.KindChat || !m.RecalledAt.IsZero() {
		return ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_VISIBLE"}, nil
	}
	if hasIdx {
		if segIdx < 0 || segIdx >= len(m.Segments) || (m.Segments[segIdx].Type != "image" && m.Segments[segIdx].Type != "mface" && !isSVG(m.Segments[segIdx])) {
			return ViewResult{MsgSeq: seq, SegIdx: segIdx, ArgErr: fmt.Sprintf("m%d#%d 不是图片段", seq, segIdx)}, nil
		}
	} else {
		var idxs []int
		for i, seg := range m.Segments {
			if IsImageCandidate(seg) || isSVG(seg) {
				idxs = append(idxs, i)
			}
		}
		switch len(idxs) {
		case 0:
			return ViewResult{MsgSeq: seq, Reason: "MEDIA_NOT_FOUND"}, nil
		case 1:
			segIdx = idxs[0]
		default:
			return ViewResult{MsgSeq: seq, ArgErr: fmt.Sprintf("m%d 里有多张图，请用 m%d#序号 指定要看哪张", seq, seq)}, nil
		}
	}

	if isSVG(m.Segments[segIdx]) {
		return s.viewSVG(ctx, m, segIdx)
	}
	ref, found, err := store.Get[store.MediaRef](ctx, s.db, "msg_seq = ? AND seg_idx = ?", seq, segIdx)
	if err != nil {
		return ViewResult{}, err
	}
	now := s.clock.Now()
	if !found {
		if seg := m.Segments[segIdx]; seg.Type == "mface" && seg.Data["has_media"] != true {
			return ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: "MEDIA_NOT_FOUND"}, nil
		}
		if now.Sub(m.ReceivedAt) < pendingWindow {
			return ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: "MEDIA_PENDING", Note: "这张图还在保存中，稍后再试。"}, nil
		}
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, Reason: "MEDIA_UNAVAILABLE", Note: "这张图当时没保存下来，看不到了。"}, nil
	}
	switch ref.State {
	case "expired":
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: ref.MedID, Reason: "MEDIA_EXPIRED", Note: "这张图已经过期清理，看不到了。"}, nil
	case "failed":
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: ref.MedID, Reason: "MEDIA_UNAVAILABLE", Note: "这张图当时没保存下来，看不到了。"}, nil
	case "saved":
	default:
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: ref.MedID, Reason: "MEDIA_UNAVAILABLE", Note: "这张图暂时无法查看。"}, nil
	}

	med, found, err := store.Get[store.Media](ctx, s.db, "med_id = ?", ref.MedID)
	if err != nil {
		return ViewResult{}, err
	}
	if !found {
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: ref.MedID, Reason: "MEDIA_FILE_MISSING", Note: "这张图的文件已丢失，看不到了。"}, nil
	}
	prep, reason, err := PrepareImage(s.Path(med), s.cfg.MaxEdge, s.cfg.JPEGQuality)
	if err != nil {
		return ViewResult{}, err
	}
	if reason != "" {
		if reason == "MEDIA_FILE_MISSING" {
			s.log.Error("图片文件丢失", "med", med.ID, "msg", seq, "seg", segIdx)
		}
		note := "这张图暂时无法查看。"
		switch reason {
		case "MEDIA_FILE_MISSING":
			note = "这张图的文件已丢失，看不到了。"
		case "MEDIA_DECODE_LIMIT":
			note = "这张图尺寸过大，无法读取。"
		case "MEDIA_ENCODE_TOO_LARGE":
			note = "这张图压缩后仍然过大，无法查看。"
		}
		return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: med.ID, Reason: reason, Note: note}, nil
	}
	return ViewResult{MsgSeq: seq, SegIdx: segIdx, MedID: med.ID, Image: prep}, nil
}

// BatchStatus 批量查询一批消息中各图片段的当前状态（实现 ctxbuild 所需状态查询）。
func (s *Service) BatchStatus(ctx context.Context, seqs []int64, receivedAt map[int64]time.Time, now time.Time) (map[RefKey]string, error) {
	out := make(map[RefKey]string)
	if len(seqs) == 0 {
		return out, nil
	}
	refs, err := store.List[store.MediaRef](ctx, s.db, "", 0, "msg_seq IN ?", seqs)
	if err != nil {
		return nil, err
	}
	for _, r := range refs {
		out[RefKey{Seq: r.MsgSeq, SegIdx: r.SegIdx}] = r.State
	}
	return out, nil
}
