// Package media 负责文件入库、内容去重、回收、访问校验与图片预处理。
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
	"sync"
	"time"

	_ "golang.org/x/image/webp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Config 是下载、清理与看图的参数 [初始值，10 §3.1]。
type Config struct {
	Dir         string        // data/media
	Workers     int           // 同时下载几张
	Queue       int           // 排队上限；满了的记为失败
	MaxBytes    int64         // 单张上限
	Timeout     time.Duration // 单张的下载超时
	Keep        time.Duration // 多久没再出现就删除（默认 720h = 30 天）
	MaxDiskMB   int           // 周期性容量回收阈值（MiB）；0 表示不限
	MaxEdge     int           // 给模型看图时的最大长边（像素）
	JPEGQuality int           // 转码 JPEG 质量（1..100）
}

// DefaultConfig 返回初始值。
func DefaultConfig(dir string) Config {
	return Config{
		Dir: dir, Workers: 2, Queue: 200, MaxBytes: 20 << 20, Timeout: 30 * time.Second,
		Keep: 720 * time.Hour, MaxDiskMB: 1024, MaxEdge: 1024, JPEGQuality: 82,
	}
}

// FileIngestSpec 描述文件来源。LocalBytes 非空时优先使用本地内容。
type FileIngestSpec struct {
	OwnerType    string
	OwnerID      string
	Chat         core.ChatKey
	MsgSeq       int64
	URL          string
	LocalBytes   []byte
	OrigName     string
	ExpectedKind string
}

// PendingRef 允许宿主和初始引用在同一事务内提交。
func (f FileIngestSpec) PendingRef(at time.Time) store.FileRef {
	kind := f.ExpectedKind
	if kind == "" {
		kind = "image"
	}
	return store.FileRef{
		OwnerType: f.OwnerType, OwnerID: f.OwnerID, Chat: f.Chat, MsgSeq: f.MsgSeq,
		Kind: kind, OrigName: f.OrigName, State: "pending", At: at,
	}
}

type job struct {
	seq  int64
	idx  int
	url  string
	file *FileIngestSpec
}

func (j job) record(ctx context.Context, tx *store.Tx, state, reason, id string, at time.Time) error {
	if j.file != nil {
		r := j.file.PendingRef(at)
		r.State, r.Reason, r.MedID = state, reason, id
		return store.Put(ctx, tx, &r)
	}
	return setRef(ctx, tx, store.MediaRef{MsgSeq: j.seq, SegIdx: j.idx, State: state, Reason: reason, MedID: id, At: at})
}

// Service 下载、清理并向看图工具提供图片。实现 ingest.MediaSink。
type Service struct {
	db        *store.DB
	cfg       Config
	client    *http.Client
	clock     core.Clock
	log       *slog.Logger
	jobs      chan job
	publishMu sync.Mutex // 串行化 save 发布关键段与 Cleanup 淘汰/孤儿扫描（IMG-01）

	// 测试钩子：用于确定性触发并发竞态用例（IMG-01）。
	beforeEvict        func(medID string)
	beforeOrphanRemove func(name string)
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
	s.enqueue(ctx, job{seq: msgSeq, idx: segIdx, url: url})
}

// IngestFile 复用顶层图片的队列与发布锁。
func (s *Service) IngestFile(ctx context.Context, spec FileIngestSpec) {
	j := job{seq: spec.MsgSeq, idx: -1, url: spec.URL, file: &spec}
	if c, ok, err := s.db.GetChat(ctx, spec.Chat); err != nil || !ok || c.Status != store.ChatActive {
		s.fail(context.WithoutCancel(ctx), j, errNotAdmitted.Error())
		return
	}
	if int64(len(spec.LocalBytes)) > s.cfg.MaxBytes {
		s.fail(ctx, j, "too_large")
		return
	}
	ref := spec.PendingRef(s.clock.Now())
	if err := s.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.InsertIgnore(ctx, tx, &ref)
		return err
	}); err != nil {
		s.log.Error("记录文件占位失败", "owner", spec.OwnerID, "err", err)
		return
	}
	spec.LocalBytes = bytes.Clone(spec.LocalBytes)
	s.enqueue(ctx, j)
}

func (s *Service) enqueue(ctx context.Context, j job) {
	select {
	case s.jobs <- j:
	default:
		s.fail(context.WithoutCancel(ctx), j, "queue_full")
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
	// 01 §5.5、B2-02：开始下载之前看一次，会话已经停用就不下载
	var chat core.ChatKey
	var b []byte
	kind, name := "image", ""
	if j.file != nil {
		chat, b, name = j.file.Chat, j.file.LocalBytes, j.file.OrigName
		if j.file.ExpectedKind != "" {
			kind = j.file.ExpectedKind
		}
	} else {
		m, err := s.db.GetMessage(ctx, j.seq)
		if err != nil {
			return
		}
		chat = m.Chat
	}
	if c, ok, err := s.db.GetChat(ctx, chat); err != nil || !ok || c.Status != store.ChatActive {
		s.fail(ctx, j, errNotAdmitted.Error())
		return
	}
	if len(b) == 0 {
		if j.url == "" {
			s.fail(ctx, j, "no_url")
			return
		}
		var reason string
		b, reason = s.download(ctx, j.url)
		if reason != "" {
			s.fail(ctx, j, reason)
			return
		}
	}
	mime := http.DetectContentType(b)
	ext := exts[mime]
	switch kind {
	case "image":
		if ext == "" {
			s.fail(ctx, j, "not_image")
			return
		}
	case "svg", "text", "audio", "binary":
		if ext == "" {
			ext = ".bin"
		}
	default:
		s.fail(ctx, j, "unsupported_kind")
		return
	}
	h := sha256.Sum256(b)
	sum := hex.EncodeToString(h[:])
	var w, hgt int
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err == nil {
		w, hgt = cfg.Width, cfg.Height
	}
	// 先写临时文件；正式文件和记录只在写事务中、重新确认会话仍准入之后才发布（01 §5.2 的异步写入复查，评审 IMG-01）
	tmp, err := s.writeTemp(b)
	if err != nil {
		s.log.Error("保存图片失败", "msg", j.seq, "err", err)
		s.fail(ctx, j, "write_failed")
		return
	}
	defer os.Remove(tmp) // 发布后改了名，这里删不到；没发布时清掉临时文件
	final := filepath.Join(s.cfg.Dir, sum+ext)
	s.publishMu.Lock()
	now := s.clock.Now()
	created, refused := false, false
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		// 下载期间会话可能被停用或退出：只记失败，不发布文件、不写 saved、不写 med_id
		if c, ok, err := tx.GetChat(ctx, chat); err != nil {
			return err
		} else if !ok || c.Status != store.ChatActive {
			refused = true
			return j.record(ctx, tx, "failed", errNotAdmitted.Error(), "", now)
		}
		if info, err := os.Stat(final); os.IsNotExist(err) {
			if err := os.Rename(tmp, final); err != nil {
				return err
			}
			created = true
		} else if err != nil {
			return err
		} else if !info.Mode().IsRegular() {
			return errors.New("文件路径不是普通文件")
		}
		med, found, err := store.Get[store.Media](ctx, tx, "sha256 = ?", sum)
		if err != nil {
			return err
		}
		if found {
			if _, err := store.Update[store.Media](ctx, tx, map[string]any{"last_seen_at": store.Ms(now)}, "med_id = ?", med.ID); err != nil {
				return err
			}
		} else {
			med = store.Media{ID: core.NewID("med"), Kind: kind, OrigName: name, SHA256: sum, MIME: mime, Ext: ext, Size: int64(len(b)), Width: w, Height: hgt, CreatedAt: now, LastSeenAt: now}
			if err := store.Insert(ctx, tx, &med); err != nil {
				return err
			}
		}
		if err := j.record(ctx, tx, "saved", "", med.ID, now); err != nil {
			return err
		}
		if j.file == nil {
			return setSegment(ctx, tx, j.seq, j.idx, med.ID)
		}
		return nil
	})
	if err != nil {
		if created { // 这次新发布的文件没有记录：删掉。已有记录（别的消息共用同一张图）的不动
			if _, found, lookupErr := store.Get[store.Media](context.WithoutCancel(ctx), s.db, "sha256 = ?", sum); lookupErr == nil && !found {
				os.Remove(final)
			}
		}
		s.publishMu.Unlock()
		s.log.Error("记录文件失败", "msg", j.seq, "err", err)
		if j.file != nil {
			s.fail(context.WithoutCancel(ctx), j, "write_failed")
		}
		return
	}
	s.publishMu.Unlock()
	if refused {
		s.log.Info("图片下载期间会话已停用，没有保存", "msg", j.seq, "seg", j.idx)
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

// writeTemp 把下载的内容写到 data/media/ 中的临时文件，返回路径。和正式文件在同一个目录，发布时改名即可。
func (s *Service) writeTemp(b []byte) (string, error) {
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(s.cfg.Dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

func (s *Service) fail(ctx context.Context, j job, reason string) {
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		return j.record(ctx, tx, "failed", reason, "", s.clock.Now())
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
	if idx < 0 || idx >= len(m.Segments) || (m.Segments[idx].Type != "image" && m.Segments[idx].Type != "mface") {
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

// Cleanup 执行三步清理（10 §3.2、IMG-01）：
// 1. 删除超过 1 小时的孤儿临时文件 .tmp-*；
// 2. 删除超过 Keep 未再出现的图片（ttl_expired）及超出 MaxDiskMB 的最旧图片（evicted_disk_limit 至 90% 水位）；
// 3. 持 publishMu 扫描并删除无数据库记录且超过 1 小时的孤儿原图文件。
// 返回淘汰的媒体记录张数。
func (s *Service) Cleanup(ctx context.Context, now time.Time) (int, error) {
	s.cleanupTempFiles(now)
	evicted := 0

	// 1. TTL 过期清理
	cutoff := now.Add(-s.cfg.Keep)
	old, err := store.List[store.Media](ctx, s.db, "last_seen_at", 0, "last_seen_at < ?", store.Ms(cutoff))
	if err != nil {
		return 0, err
	}
	for _, cand := range old {
		if ctx.Err() != nil {
			return evicted, ctx.Err()
		}
		if s.beforeEvict != nil {
			s.beforeEvict(cand.ID)
		}
		ok, err := s.evictOne(ctx, cand.ID, func(cur store.Media) bool {
			return cur.LastSeenAt.Before(cutoff)
		}, "ttl_expired")
		if err != nil {
			return evicted, err
		}
		if ok {
			evicted++
		}
	}

	// 2. 容量 LRU 淘汰（周期性软上限：超过 MaxDiskMB 时压回至 90% 水位线）
	if s.cfg.MaxDiskMB > 0 {
		limit := int64(s.cfg.MaxDiskMB) << 20
		target := limit * 9 / 10
		for {
			if ctx.Err() != nil {
				return evicted, ctx.Err()
			}
			all, err := store.List[store.Media](ctx, s.db, "last_seen_at ASC, created_at ASC", 0, "")
			if err != nil {
				return evicted, err
			}
			var total int64
			for _, m := range all {
				total += m.Size
			}
			if total <= limit {
				break
			}
			progressed := false
			for _, cand := range all {
				if total <= target {
					break
				}
				if ctx.Err() != nil {
					return evicted, ctx.Err()
				}
				if s.beforeEvict != nil {
					s.beforeEvict(cand.ID)
				}
				snapLastSeen := cand.LastSeenAt
				ok, err := s.evictOne(ctx, cand.ID, func(cur store.Media) bool {
					return !cur.LastSeenAt.After(snapLastSeen)
				}, "evicted_disk_limit")
				if err != nil {
					return evicted, err
				}
				if ok {
					total -= cand.Size
					evicted++
					progressed = true
				}
			}
			if !progressed || total <= target {
				break
			}
		}
	}

	// 3. 孤儿原图扫描（IMG-01 复核：目录枚举在锁外，年龄复查 + DB 确认 + 删除在 publishMu 锁内）
	s.cleanupOrphanFiles(ctx, now)
	return evicted, nil
}

// evictOne 在 publishMu 锁内持锁重读候选、先提交 DB 再删文件（IMG-01）。
func (s *Service) evictOne(ctx context.Context, medID string, stillEligible func(store.Media) bool, reason string) (bool, error) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	var path string
	removed := false
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		cur, found, err := store.Get[store.Media](ctx, tx, "med_id = ?", medID)
		if err != nil || !found {
			return err
		}
		if !stillEligible(cur) {
			return nil
		}
		if _, err := store.Update[store.MediaRef](ctx, tx, map[string]any{"state": "expired", "reason": reason}, "med_id = ? AND state = ?", cur.ID, "saved"); err != nil {
			return err
		}
		if _, err := store.Update[store.FileRef](ctx, tx, map[string]any{"state": "expired", "reason": reason}, "med_id = ? AND state = ?", cur.ID, "saved"); err != nil {
			return err
		}
		if _, err := store.Delete[store.Media](ctx, tx, "med_id = ?", cur.ID); err != nil {
			return err
		}
		path = s.Path(cur)
		removed = true
		return nil
	})
	if err != nil || !removed {
		return false, err
	}
	// 事务已提交：再删文件；若删文件失败只记日志，后续由孤儿原图扫描回收，不留悬挂 saved 引用
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		s.log.Error("删除已淘汰图片文件失败", "med", medID, "path", filepath.Base(path), "err", err)
	}
	return true, nil
}

func (s *Service) cleanupTempFiles(now time.Time) {
	ents, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		return
	}
	cut := now.Add(-time.Hour)
	for _, e := range ents {
		if e.IsDir() || !strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
			_ = os.Remove(filepath.Join(s.cfg.Dir, e.Name()))
		}
	}
}

func (s *Service) cleanupOrphanFiles(ctx context.Context, now time.Time) {
	ents, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		return
	}
	cut := now.Add(-time.Hour)
	for _, e := range ents {
		if ctx.Err() != nil {
			return
		}
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		ext := filepath.Ext(name)
		sum := strings.TrimSuffix(name, ext)
		if len(sum) != 64 {
			continue
		}
		if s.beforeOrphanRemove != nil {
			s.beforeOrphanRemove(name)
		}
		s.publishMu.Lock()
		full := filepath.Join(s.cfg.Dir, name)
		info, statErr := os.Stat(full)
		if statErr != nil || !info.ModTime().Before(cut) {
			s.publishMu.Unlock()
			continue
		}
		_, found, dbErr := store.Get[store.Media](ctx, s.db, "sha256 = ?", sum)
		if dbErr != nil || found {
			// 两种引用都通过 media 映射到 SHA。保留所有已登记文件，包括仅有 file_refs 的文件。
			s.publishMu.Unlock()
			continue
		}
		if rmErr := os.Remove(full); rmErr != nil && !os.IsNotExist(rmErr) {
			s.log.Error("删除孤儿图片失败", "file", name, "err", rmErr)
		}
		s.publishMu.Unlock()
	}
}
