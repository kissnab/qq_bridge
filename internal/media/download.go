package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/media/svg"
	"github.com/kissnab/claude_bridge/internal/netutil"
)

// SetHTTPClient 供本地 HTTP 测试注入客户端。nil 恢复安全直连。
func (s *Service) SetHTTPClient(c *http.Client) {
	if c == nil {
		c = netutil.NewSafeClient(netutil.SafeClientOptions{Timeout: s.cfg.Timeout, MaxRedirects: 5, MaxURLLen: 4096})
	}
	s.clientMu.Lock()
	s.client = c
	s.clientMu.Unlock()
}

type downloadedFile struct {
	tmpPath     string
	sha256Hex   string
	size        int64
	sniffedMIME string
}

func (s *Service) downloadToTemp(ctx context.Context, rawURL string, maxBytes int64) (downloadedFile, string) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return downloadedFile{}, "blocked_url"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return downloadedFile{}, "bad_url"
	}
	s.clientMu.RLock()
	client := s.client
	s.clientMu.RUnlock()
	resp, err := client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, netutil.ErrBlocked):
			return downloadedFile{}, "blocked_url"
		case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "Timeout"):
			return downloadedFile{}, "timeout"
		}
		return downloadedFile{}, "network"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return downloadedFile{}, fmt.Sprintf("http_%d", resp.StatusCode)
	}
	return s.writeTempStream(resp.Body, maxBytes)
}

type sniffBuffer []byte

func (b *sniffBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p[:min(len(p), 512-len(*b))]...)
	return len(p), nil
}

func (s *Service) writeTempStream(src io.Reader, maxBytes int64) (downloadedFile, string) {
	if maxBytes < 0 {
		return downloadedFile{}, "too_large"
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return downloadedFile{}, "write_failed"
	}
	tmp, err := os.CreateTemp(s.cfg.Dir, ".tmp-*")
	if err != nil {
		return downloadedFile{}, "write_failed"
	}
	if maxBytes < math.MaxInt64 {
		src = io.LimitReader(src, maxBytes+1)
	}
	var header sniffBuffer
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash, &header), src)
	closeErr := tmp.Close()
	if n > maxBytes || copyErr != nil || closeErr != nil {
		os.Remove(tmp.Name())
		var pathErr *os.PathError
		switch {
		case n > maxBytes:
			return downloadedFile{}, "too_large"
		case closeErr != nil, errors.As(copyErr, &pathErr), errors.Is(copyErr, io.ErrShortWrite):
			return downloadedFile{}, "write_failed"
		case errors.Is(copyErr, context.DeadlineExceeded):
			return downloadedFile{}, "timeout"
		default:
			return downloadedFile{}, "network"
		}
	}
	mime := http.DetectContentType(header)
	// 标准库将 EBML 统一识别为 WebM，QuickTime 则可能识别为二进制。
	switch {
	case len(header) >= 12 && string(header[4:12]) == "ftypqt  ":
		mime = "video/quicktime"
	case bytes.HasPrefix(header, []byte{0x1a, 0x45, 0xdf, 0xa3}) && bytes.Contains(header, []byte("matroska")):
		mime = "video/x-matroska"
	}
	return downloadedFile{tmp.Name(), hex.EncodeToString(hash.Sum(nil)), n, mime}, ""
}

var videoExts = map[string]string{
	"video/mp4": ".mp4", "video/webm": ".webm", "video/quicktime": ".mov", "video/x-matroska": ".mkv",
}

func (d downloadedFile) format(kind, name string) (mime, ext, reason string) {
	mime = d.sniffedMIME
	switch kind {
	case "image":
		ext = exts[mime]
		if ext == "" {
			return "", "", "not_image"
		}
	case "svg":
		if _, err := svg.ValidateFile(d.tmpPath); err != nil {
			switch err {
			case svg.ErrUnsafeSVG:
				return "", "", "unsafe_svg"
			case svg.ErrTooLarge:
				return "", "", "too_large"
			}
			return "", "", "not_svg"
		}
		return "image/svg+xml", ".svg", ""
	case "video":
		if ext = videoExts[mime]; ext == "" {
			// DetectContentType 不能识别所有容器，只允许白名单后缀。
			if d.size == 0 || mime != "application/octet-stream" && !strings.HasPrefix(mime, "video/") {
				return "", "", "not_video"
			}
			ext = ".bin"
			for _, suffix := range videoExts {
				if strings.EqualFold(filepath.Ext(name), suffix) {
					ext = suffix
					break
				}
			}
		}
	case "binary":
		ext = ".bin"
	case "audio", "text":
		if !strings.HasPrefix(mime, kind+"/") {
			return "", "", "invalid_content"
		}
		ext = ".bin"
	default:
		return "", "", "unsupported_kind"
	}
	return mime, ext, ""
}

type urlHint struct {
	raw     string
	expires time.Time
}

func (s *Service) RememberHintURL(ownerID, rawURL string) {
	if ownerID == "" || rawURL == "" || len(rawURL) > 4096 {
		return
	}
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	now := s.clock.Now()
	if s.hints == nil {
		s.hints = make(map[string]urlHint)
	}
	order := s.hintOrder[:0]
	for _, id := range s.hintOrder {
		if id == ownerID || !now.Before(s.hints[id].expires) {
			delete(s.hints, id)
			continue
		}
		order = append(order, id)
	}
	if len(order) >= 256 {
		delete(s.hints, order[0])
		order = order[1:]
	}
	s.hintOrder = append(order, ownerID)
	s.hints[ownerID] = urlHint{rawURL, now.Add(15 * time.Minute)}
}

func (s *Service) HintURL(ownerID string) (string, bool) {
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	h, ok := s.hints[ownerID]
	if !ok || !s.clock.Now().Before(h.expires) {
		delete(s.hints, ownerID)
		return "", false
	}
	return h.raw, true
}
