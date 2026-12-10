package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// mcpClient 是直连本地回环工具网关（req.MCPServerURL）的轻量 Streamable HTTP MCP 客户端。
// 强制 Proxy=nil，绝不走 API 端点的外部代理（§5.1）。
type mcpClient struct {
	serverURL string
	token     string
	timeout   time.Duration
	http      *http.Client
	seq       atomic.Int64
}

func newMCPClient(serverURL, token string, timeout time.Duration) *mcpClient {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &mcpClient{
		serverURL: serverURL,
		token:     token,
		timeout:   timeout,
		http: &http.Client{
			Transport: &http.Transport{
				Proxy: nil, // 本地回环永远直连
				DialContext: (&net.Dialer{
					Timeout:   5 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     60 * time.Second,
			},
		},
	}
}

func (c *mcpClient) Close() {
	if tr, ok := c.http.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}

type mcpToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ListTools 调用 MCP initialize + tools/list，仅保留名称在 allowed 白名单内的工具。
func (c *mcpClient) ListTools(ctx context.Context, allowed []string) ([]mcpToolDef, error) {
	if len(allowed) == 0 || c.serverURL == "" {
		return nil, nil
	}
	// 无状态 Streamable HTTP 下先做轻量 initialize（gateway 支持无状态 JSONResponse）。
	_, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "qq-bridge-openai", "version": "1"},
	})
	if err != nil {
		return nil, err
	}
	raw, err := c.rpc(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var res struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("解析 tools/list 失败：%w", err)
	}
	out := make([]mcpToolDef, 0, len(res.Tools))
	for _, t := range res.Tools {
		if slices.Contains(allowed, t.Name) {
			out = append(out, t)
		}
	}
	return out, nil
}

var errBadToolArgs = errors.New("tool arguments invalid JSON object")

type mcpImage struct {
	Data string // base64
	MIME string
}

type mcpToolResult struct {
	Text   string
	Images []mcpImage
}

// CallTool 调用本地网关执行指定工具，返回拼接后的文本与图片结果（10 §7.2）。
// 非法 JSON 参数不伪造错误文本续轮，直接返回 errBadToolArgs 由驱动中止，防止绕过网关预算预留（C04）。
func (c *mcpClient) CallTool(ctx context.Context, name string, argsJSON string) (mcpToolResult, error) {
	var args map[string]any = map[string]any{}
	if s := strings.TrimSpace(argsJSON); s != "" {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return mcpToolResult{}, fmt.Errorf("%w: %v", errBadToolArgs, err)
		}
		obj, ok := parsed.(map[string]any)
		if !ok {
			return mcpToolResult{}, fmt.Errorf("%w: expected JSON object", errBadToolArgs)
		}
		args = obj
	}
	raw, err := c.rpc(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return mcpToolResult{}, err
	}
	var res struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MIMEType string `json:"mimeType"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return mcpToolResult{Text: string(raw)}, nil
	}
	var parts []string
	var imgs []mcpImage
	for _, item := range res.Content {
		switch item.Type {
		case "image":
			if item.Data != "" {
				mime := item.MIMEType
				if mime == "" {
					mime = "image/jpeg"
				}
				imgs = append(imgs, mcpImage{Data: item.Data, MIME: mime})
			}
		default:
			if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" && len(imgs) == 0 {
		text = "(空结果)"
	}
	return mcpToolResult{Text: text, Images: imgs}, nil
}

func (c *mcpClient) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	rctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	id := c.seq.Add(1)
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.serverURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("MCP 网关 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	jsonBody := extractMCPJSONBody(resp.Header.Get("Content-Type"), body)
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(jsonBody, &envelope); err != nil {
		return nil, fmt.Errorf("解析 MCP 响应失败：%w", err)
	}
	if envelope.Error != nil {
		return nil, errors.New(envelope.Error.Message)
	}
	return envelope.Result, nil
}

// extractMCPJSONBody 同时兼容 application/json 与 text/event-stream（取首个 data: JSON 行）。
func extractMCPJSONBody(contentType string, body []byte) []byte {
	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return body
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			data = strings.TrimSpace(data)
			if data != "" && data != "[DONE]" {
				return []byte(data)
			}
		}
	}
	return body
}
