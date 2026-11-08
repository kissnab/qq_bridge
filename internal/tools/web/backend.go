package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Hit 是后台返回的一条结果。
type Hit struct {
	Title   string
	URL     string
	Snippet string
	Site    string // 后台给出的网站名，可能为空
	Host    string // 整理后填入：网址的域名，作为来源
}

// Backend 是搜索后台（05 §7.5）：给一个搜索词和一个引擎，返回若干条结果。换后台只换这一层。
type Backend interface {
	Search(ctx context.Context, engine, query string, limit int) ([]Hit, error)
}

// OpenWebSearch 调用 open-webSearch 守护进程的 POST /search（docs/http-api.md）。它的网页读取接口不调用。
type OpenWebSearch struct {
	URL    string // 例如 http://websearch:3210
	Client *http.Client
}

type owsResp struct {
	Status string `json:"status"`
	Data   *struct {
		Results []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
			Source      string `json:"source"`
		} `json:"results"`
		PartialFailures []struct {
			Engine string `json:"engine"`
			Code   string `json:"code"`
		} `json:"partialFailures"`
	} `json:"data"`
	Error *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// EngineError 是引擎的失败。Code 来自后台（engine_error、unsupported_engine 等），不含后台的原文，原文可能带网页内容。
type EngineError struct{ Code string }

func (e EngineError) Error() string { return "engine: " + e.Code }

// Search 实现 Backend。每次只请求一个引擎，失败时由调用方切换。
func (o OpenWebSearch) Search(ctx context.Context, engine, query string, limit int) ([]Hit, error) {
	body, _ := json.Marshal(map[string]any{"query": query, "limit": limit, "engines": []string{engine}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.URL, "/")+"/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c := o.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var r owsResp
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("后台返回的不是 JSON（HTTP %d）", resp.StatusCode)
	}
	if r.Status != "ok" || r.Data == nil {
		code := "unknown"
		if r.Error != nil && r.Error.Code != "" {
			code = r.Error.Code
		}
		return nil, EngineError{Code: code}
	}
	hits := make([]Hit, 0, len(r.Data.Results))
	for _, x := range r.Data.Results {
		hits = append(hits, Hit{Title: x.Title, URL: x.URL, Snippet: x.Description, Site: x.Source})
	}
	// 只请求了一个引擎：它失败时后台仍返回 ok，失败在 partialFailures 中
	if len(hits) == 0 && len(r.Data.PartialFailures) > 0 {
		return nil, EngineError{Code: r.Data.PartialFailures[0].Code}
	}
	return hits, nil
}
