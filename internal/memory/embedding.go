package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// ErrRemoteEmbeddingBlocked 表示 allow_remote=false 时目标解析或重定向指向了公网地址（P-18 / M-C06）。
var ErrRemoteEmbeddingBlocked = errors.New("embedding 目标地址非本地或内网地址，已拦截")

// EmbedClient 调用本地/内网 OpenAI 兼容 /v1/embeddings 接口（07 §4.2 / T-65）。
// 未启用或后端不可用时，所有检索路径自动退回纯 FTS5，不告警停聊。
type EmbedClient struct {
	enabled     bool
	allowRemote bool
	baseURL     string
	apiKey      string
	model       string
	batch       int
	client      *http.Client
	lookupIP    func(ctx context.Context, host string) ([]net.IP, error)
}

// NewEmbedClient 根据 [embedding] 配置与密钥创建客户端。
func NewEmbedClient(cfg config.EmbeddingConfig, apiKey string) *EmbedClient {
	to := cfg.Timeout.Duration
	if to <= 0 {
		to = 3 * time.Second
	}
	bs := cfg.BatchSize
	if bs <= 0 {
		bs = 32
	}
	c := &EmbedClient{
		enabled:     cfg.Enabled && strings.TrimSpace(cfg.BaseURL) != "" && strings.TrimSpace(cfg.Model) != "",
		allowRemote: cfg.AllowRemote,
		baseURL:     strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		apiKey:      apiKey,
		model:       strings.TrimSpace(cfg.Model),
		batch:       bs,
		lookupIP: func(ctx context.Context, host string) ([]net.IP, error) {
			return net.DefaultResolver.LookupIP(ctx, "ip", host)
		},
	}
	dialer := &net.Dialer{Timeout: to, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if c.allowRemote {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip := net.ParseIP(host); ip != nil {
				if !config.IsLocalOrIntranetIP(ip) {
					return nil, fmt.Errorf("%w: %s", ErrRemoteEmbeddingBlocked, ip.String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			ips, err := c.lookupIP(ctx, host)
			if err != nil {
				return nil, err
			}
			var allowed []net.IP
			for _, ip := range ips {
				if !config.IsLocalOrIntranetIP(ip) {
					return nil, fmt.Errorf("%w: %s -> %s", ErrRemoteEmbeddingBlocked, host, ip.String())
				}
				allowed = append(allowed, ip)
			}
			if len(allowed) == 0 {
				return nil, fmt.Errorf("%w: %s 无可用内网解析结果", ErrRemoteEmbeddingBlocked, host)
			}
			var lastErr error
			for _, ip := range allowed {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	c.client = &http.Client{
		Timeout:   to,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("embedding 重定向次数过多")
			}
			if !c.allowRemote && !config.IsLocalOrIntranetURL(req.URL.String()) {
				return fmt.Errorf("%w: 重定向至 %s", ErrRemoteEmbeddingBlocked, req.URL.Host)
			}
			return nil
		},
	}
	return c
}

// Enabled 返回是否已启用 embedding。
func (c *EmbedClient) Enabled() bool { return c != nil && c.enabled }

// Model 返回当前配置的模型名。
func (c *EmbedClient) Model() string {
	if c == nil || !c.enabled {
		return ""
	}
	return c.model
}

// Embed 实现 visibility.Embedder，对单段文本计算向量。
func (c *EmbedClient) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := c.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, errors.New("embedding 返回为空")
	}
	return vecs[0], nil
}

// EmbedBatch 批量计算向量。
func (c *EmbedClient) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if !c.Enabled() {
		return nil, errors.New("embedding 未启用")
	}
	if len(texts) == 0 {
		return nil, nil
	}
	reqBody, err := json.Marshal(map[string]any{
		"model": c.model,
		"input": texts,
	})
	if err != nil {
		return nil, err
	}
	endpoint := c.baseURL + "/embeddings"
	if !c.allowRemote && !config.IsLocalOrIntranetURL(endpoint) {
		return nil, fmt.Errorf("%w: %s", ErrRemoteEmbeddingBlocked, endpoint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embedding HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, fmt.Errorf("embedding 缺少第 %d 条向量", i)
		}
	}
	return out, nil
}

// SyncVectors 为缺少当前模型向量或版本已更新的记忆补建向量（vector_sync 后台任务，07 §4.2）。
// 换模型时保留旧模型向量直至新模型全部就绪后再清理，绝不混用不同模型向量。
func (s *Service) SyncVectors(ctx context.Context) (int, error) {
	if s.embed == nil || !s.embed.Enabled() {
		return 0, nil
	}
	model := s.embed.Model()
	mems, err := store.List[store.Memory](ctx, s.db, "updated_at DESC", 0, "deleted = 0")
	if err != nil {
		return 0, err
	}
	existing, err := store.List[store.MemoryVector](ctx, s.db, "", 0, "target_type = ? AND model = ?", "memory", model)
	if err != nil {
		return 0, err
	}
	byID := make(map[string]string, len(existing))
	for _, v := range existing {
		byID[v.TargetID] = v.VerID
	}
	var todo []store.Memory
	for _, m := range mems {
		if byID[m.MemID] != m.VerID {
			todo = append(todo, m)
		}
	}
	if len(todo) == 0 {
		// 新模型已 100% 就绪：清理旧模型向量
		_ = s.db.Write(ctx, func(tx *store.Tx) error {
			_, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND model <> ?", "memory", model)
			return err
		})
		return 0, nil
	}
	bs := s.embed.batch
	if bs <= 0 {
		bs = 32
	}
	synced := 0
	for start := 0; start < len(todo); start += bs {
		end := min(start+bs, len(todo))
		chunk := todo[start:end]
		texts := make([]string, len(chunk))
		for i, m := range chunk {
			texts[i] = memoryDocText(m.Title, m.Content, m.Tags)
		}
		vecs, err := s.embed.EmbedBatch(ctx, texts)
		if err != nil {
			return synced, err
		}
		now := s.clock.Now()
		if err := s.db.Write(ctx, func(tx *store.Tx) error {
			for i, m := range chunk {
				blob := visibility.EncodeVector(vecs[i])
				if _, err := store.Delete[store.MemoryVector](ctx, tx, "target_type = ? AND target_id = ? AND model = ?", "memory", m.MemID, model); err != nil {
					return err
				}
				mv := store.MemoryVector{
					TargetType: "memory",
					TargetID:   m.MemID,
					VerID:      m.VerID,
					Model:      model,
					Dim:        len(vecs[i]),
					VecBlob:    blob,
					CreatedAt:  now,
				}
				if err := store.Insert(ctx, tx, &mv); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return synced, err
		}
		synced += len(chunk)
	}
	return synced, nil
}
