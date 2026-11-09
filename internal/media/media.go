// Package media 是 10 的第一步：收到图片时就下载原图保存（01 §5.5、E08：链接约 1 小时就大量失效）。
// 只保存，不压缩、不描述、不交给模型；看图（10 的其余部分）以后在这些文件上做。
//
// 文件在 data/media/<sha256>.<扩展名>，同一张图只存一份；media 表记文件，media_refs 记每个图片段的结果，
// 消息段中写入 med_id（01 §5.4 的表）。下载失败只记原因，不重试，也不调用 get_image（E08）。
package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // DecodeConfig 用
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Config 是下载的参数 [初始值]。
type Config struct {
	Dir      string        // data/media
	Workers  int           // 同时下载几张
	Queue    int           // 排队上限；满了的记为失败
	MaxBytes int64         // 单张上限
	Timeout  time.Duration // 单张的下载超时
	Keep     time.Duration // 多久没再出现就删除（00 §4.4：90 天）
}

// DefaultConfig 返回初始值。
func DefaultConfig(dir string) Config {
	return Config{Dir: dir, Workers: 2, Queue: 200, MaxBytes: 20 << 20, Timeout: 30 * time.Second, Keep: 90 * 24 * time.Hour}
}

type job struct {
	seq int64
	idx int
	url string
}

// Service 下载并保存图片。实现 ingest.MediaSink。
type Service struct {
	db     *store.DB
	cfg    Config
	client *http.Client
	clock  core.Clock
	log    *slog.Logger
	jobs   chan job
}

// New 创建 Service。图片走直连：QQ 的流量不经代理（T-34）。
func New(db *store.DB, cfg Config, clock core.Clock, log *slog.Logger) *Service {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, cfg: cfg, clock: clock, log: log.With("module", "10"), jobs: make(chan job, cfg.Queue),
		client: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: cfg.Timeout}}
}

// Ingest 实现 ingest.MediaSink：排队，不阻塞消息处理。队列满时记为失败（链接很快失效，晚了也取不到）。
func (s *Service) Ingest(ctx context.Context, msgSeq int64, segIdx int, url string) {
	select {
	case s.jobs <- job{msgSeq, segIdx, url}:
	default:
		s.fail(context.WithoutCancel(ctx), job{msgSeq, segIdx, url}, "queue_full")
	}
}

// Run 运行下载的工作协程，直到 ctx 取消。取消时还在排队的不再下载。
func (s *Service) Run(ctx context.Context) {
	done := make(chan struct{})
	for i := 0; i < s.cfg.Workers; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for {
				select {
				case <-ctx.Done():
					return
				case j := <-s.jobs:
					s.save(ctx, j)
				}
			}
		}()
	}
	for i := 0; i < s.cfg.Workers; i++ {
		<-done
	}
}

var errNotAdmitted = errors.New("not_admitted")

func (s *Service) save(ctx context.Context, j job) {
	// 01 §5.5、B2-02：开始下载之前再看一次，会话已经停用就不下载
	m, err := s.db.GetMessage(ctx, j.seq)
	if err != nil {
		return
	}
	if c, ok, err := s.db.GetChat(ctx, m.Chat); err != nil || !ok || c.Status != store.ChatActive {
		s.fail(ctx, j, errNotAdmitted.Error())
		return
	}
	if j.url == "" {
		s.fail(ctx, j, "no_url")
		return
	}
	b, reason := s.download(ctx, j.url)
	if reason != "" {
		s.fail(ctx, j, reason)
		return
	}
	mime := http.DetectContentType(b)
	ext, ok := exts[mime]
	if !ok {
		s.fail(ctx, j, "not_image")
		return
	}
	h := sha256.Sum256(b)
	sum := hex.EncodeToString(h[:])
	var w, hgt int
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil {
		w, hgt = cfg.Width, cfg.Height
	}
	if err := s.writeFile(sum+ext, b); err != nil {
		s.log.Error("保存图片失败", "msg", j.seq, "err", err)
		s.fail(ctx, j, "write_failed")
		return
	}
	now := s.clock.Now()
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		med, found, err := store.Get[store.Media](ctx, tx, "sha256 = ?", sum)
		if err != nil {
			return err
		}
		if found {
			if _, err := store.Update[store.Media](ctx, tx, map[string]any{"last_seen_at": store.Ms(now)}, "med_id = ?", med.ID); err != nil {
				return err
			}
		} else {
			med = store.Media{ID: core.NewID("med"), SHA256: sum, MIME: mime, Ext: ext, Size: int64(len(b)), Width: w, Height: hgt, CreatedAt: now, LastSeenAt: now}
			if err := store.Insert(ctx, tx, &med); err != nil {
				return err
			}
		}
		if err := setRef(ctx, tx, store.MediaRef{MsgSeq: j.seq, SegIdx: j.idx, MedID: med.ID, State: "saved", At: now}); err != nil {
			return err
		}
		return setSegment(ctx, tx, j.seq, j.idx, med.ID)
	})
	if err != nil {
		s.log.Error("记录图片失败", "msg", j.seq, "err", err)
	}
}

var exts = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp", "image/bmp": ".bmp"}

// download 下载一张图。失败时返回原因（不含链接：链接中有临时凭证）。
func (s *Service) download(ctx context.Context, url string) ([]byte, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "bad_url"
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout") {
			return nil, "timeout"
		}
		return nil, "network"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Sprintf("http_%d", resp.StatusCode) // E08：失效的链接返回 400
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxBytes+1))
	if err != nil {
		return nil, "network"
	}
	if int64(len(b)) > s.cfg.MaxBytes {
		return nil, "too_large"
	}
	return b, ""
}

// writeFile 写入文件；已经存在（同一张图）就不再写。先写临时文件再改名，不会留下半个文件。
func (s *Service) writeFile(name string, b []byte) error {
	p := filepath.Join(s.cfg.Dir, name)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.cfg.Dir, ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (s *Service) fail(ctx context.Context, j job, reason string) {
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		return setRef(ctx, tx, store.MediaRef{MsgSeq: j.seq, SegIdx: j.idx, State: "failed", Reason: reason, At: s.clock.Now()})
	})
	if err != nil {
		s.log.Error("记录图片下载失败", "msg", j.seq, "err", err)
	}
	if reason != errNotAdmitted.Error() {
		s.log.Info("图片没有保存", "msg", j.seq, "seg", j.idx, "reason", reason)
	}
}

func setRef(ctx context.Context, tx *store.Tx, r store.MediaRef) error {
	if _, err := store.Delete[store.MediaRef](ctx, tx, "msg_seq = ? AND seg_idx = ?", r.MsgSeq, r.SegIdx); err != nil {
		return err
	}
	return store.Insert(ctx, tx, &r)
}

// setSegment 在消息段中记下 med_id（01 §5.4）。
func setSegment(ctx context.Context, tx *store.Tx, seq int64, idx int, medID string) error {
	m, err := tx.GetMessage(ctx, seq)
	if err != nil {
		return err
	}
	if idx < 0 || idx >= len(m.Segments) || m.Segments[idx].Type != "image" {
		return nil
	}
	if m.Segments[idx].Data == nil {
		m.Segments[idx].Data = map[string]any{}
	}
	m.Segments[idx].Data["med_id"] = medID
	b, err := json.Marshal(m.Segments)
	if err != nil {
		return err
	}
	_, err = store.Update[store.Message](ctx, tx, map[string]any{"segments_json": string(b)}, "msg_seq = ?", seq)
	return err
}

// Path 返回一张图的文件路径（以后看图用）。
func (s *Service) Path(m store.Media) string { return filepath.Join(s.cfg.Dir, m.SHA256+m.Ext) }

// Cleanup 删除超过保留期没有再出现的图片（00 §4.4：90 天），对应的结果改为 expired。返回删除的张数。
func (s *Service) Cleanup(ctx context.Context, now time.Time) (int, error) {
	old, err := store.List[store.Media](ctx, s.db, "", 0, "last_seen_at < ?", store.Ms(now.Add(-s.cfg.Keep)))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, m := range old {
		if err := os.Remove(s.Path(m)); err != nil && !os.IsNotExist(err) {
			s.log.Error("删除过期图片失败", "med", m.ID, "err", err)
			continue
		}
		err := s.db.Write(ctx, func(tx *store.Tx) error {
			if _, err := store.Update[store.MediaRef](ctx, tx, map[string]any{"state": "expired"}, "med_id = ?", m.ID); err != nil {
				return err
			}
			_, err := store.Delete[store.Media](ctx, tx, "med_id = ?", m.ID)
			return err
		})
		if err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
