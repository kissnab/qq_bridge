package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media/video"
)

// Config 是一个命名 OpenAI 兼容 API 驱动的固定配置。
type Config struct {
	Name                   string // 驱动注册名，如 "api:deepseek"
	Dialect                string // openai | deepseek | gemini | qwen | openrouter | custom
	BaseURL                string
	ProbeURL               string
	APIKey                 string
	Proxy                  string // "" | "direct" | "inherit" | custom URL
	EnvHTTPSProxy          string
	EnvNoProxy             string
	MaxOutputTokens        int // 端点覆盖上限（0 表示用 DefaultMaxOutputTokens）
	DefaultMaxOutputTokens int // 由 app.Build 注入 ledger.OutCap（默认 4000）
	ExtraHeaders           map[string]string
	Compat                 CompatOverrides
	Gemini                 config.APIGeminiConfig
	Clock                  core.Clock
	Log                    *slog.Logger
}

// Driver 实现基于 Go 原生 HTTP/SSE 的 OpenAI 兼容 API 驱动。
type Driver struct {
	cfg          Config
	dialect      DialectSpec
	codec        wireCodec
	transport    *http.Transport
	client       *http.Client
	transportErr error
	probeURL     string
}

var (
	_ brain.Driver = (*Driver)(nil)
	_ io.Closer    = (*Driver)(nil)
)

// New 创建 OpenAI 兼容 API 驱动。
func New(cfg Config) *Driver {
	if cfg.Name == "" {
		cfg.Name = "api:openai"
	}
	if cfg.DefaultMaxOutputTokens <= 0 {
		cfg.DefaultMaxOutputTokens = config.MaxOutputTokensCap
	}
	if cfg.Clock == nil {
		cfg.Clock = core.SystemClock{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	dialect := ResolveDialect(cfg.Dialect, cfg.Compat)
	var codec wireCodec = openaiCodec{}
	if dialect.Name == "gemini-native" {
		codec = geminiCodec{}
	}
	d := &Driver{
		cfg:     cfg,
		dialect: dialect,
		codec:   codec,
	}
	d.probeURL = strings.TrimSpace(cfg.ProbeURL)
	if d.probeURL == "" {
		d.probeURL = strings.TrimSpace(cfg.BaseURL)
	}
	tr, err := buildHTTPTransport(cfg.Proxy, cfg.EnvHTTPSProxy, cfg.EnvNoProxy)
	if err != nil {
		d.transportErr = err
	} else {
		d.transport = tr
		d.client = &http.Client{Transport: tr}
	}
	return d
}

// Close 关闭空闲 HTTP 连接。
func (d *Driver) Close() error {
	if d.transport != nil {
		d.transport.CloseIdleConnections()
	}
	return nil
}

func (d *Driver) Name() string { return d.cfg.Name }

func (d *Driver) Capabilities() brain.Capabilities {
	return brain.Capabilities{
		SupportsResume:          false,
		SupportsSystemFile:      true,
		SupportsPerRequestUsage: d.dialect.StreamIncludeUsage,
		SupportsHardOutCap:      true,
		SupportsRateLimitWindow: false,
	}
}

func (d *Driver) ReadyCheck() error {
	if d.transportErr != nil {
		return fmt.Errorf("%s 代理配置非法：%w", d.cfg.Name, d.transportErr)
	}
	if strings.TrimSpace(d.cfg.BaseURL) == "" {
		return fmt.Errorf("%s 缺少 base_url", d.cfg.Name)
	}
	if strings.TrimSpace(d.cfg.APIKey) == "" {
		return fmt.Errorf("%s 缺少 API Key", d.cfg.Name)
	}
	return nil
}

// CheckHealth 用端点自己的代理配置探测 probeURL（不带 API Key，5s 超时）。
func (d *Driver) CheckHealth(ctx context.Context) error {
	if d.transportErr != nil {
		return d.transportErr
	}
	if d.probeURL == "" {
		return errors.New("未配置 base_url / probe_url")
	}
	return checkProbeURL(ctx, d.transport, d.probeURL)
}

func (d *Driver) effectiveMaxOutputTokens(reqMax int) int {
	if reqMax > 0 {
		return reqMax
	}
	if d.cfg.MaxOutputTokens > 0 {
		return d.cfg.MaxOutputTokens
	}
	return d.cfg.DefaultMaxOutputTokens
}

// retry503Backoffs 定义上游返回 HTTP 503（如 Google AI Studio 瞬时 high demand 拥堵）时的短退避重试间隔。
var retry503Backoffs = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

func (d *Driver) doPostWith503Retry(ctx, runCtx context.Context, callIdx int, endpoint string, payload []byte, logf *os.File) (*http.Response, context.CancelFunc, bool, error) {
	maxAttempts := 1 + len(retry503Backoffs)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		callCtx, cancelCall := context.WithCancel(runCtx)
		// 仅在能够确定未向对端连接写入任何请求字节（如拨号/DNS/TLS/代理握手失败）时
		// 才允许保持 callDelivered=false 并撤销交付登记；一旦进入 HTTP 写入阶段（哪怕中途出错）
		// 都不能证明零交付，必须保留交付登记并按未知用量保守收尾（C10 / §6.2）。
		var writeStarted atomic.Bool
		trace := &httptrace.ClientTrace{
			WroteHeaderField: func(string, []string) { writeStarted.Store(true) },
			WroteHeaders:     func() { writeStarted.Store(true) },
			WroteRequest:     func(httptrace.WroteRequestInfo) { writeStarted.Store(true) },
		}
		httpReq, err := http.NewRequestWithContext(httptrace.WithClientTrace(callCtx, trace), http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			cancelCall()
			return nil, nil, false, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream, application/json")
		d.codec.ApplyAuth(httpReq, d.cfg.APIKey)
		for k, v := range d.cfg.ExtraHeaders {
			if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "x-goog-api-key") {
				continue
			}
			httpReq.Header.Set(k, v)
		}

		resp, doErr := d.client.Do(httpReq)
		if doErr != nil {
			cancelCall()
			return nil, nil, writeStarted.Load(), doErr
		}
		if resp.StatusCode == http.StatusServiceUnavailable && attempt < len(retry503Backoffs) {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			cancelCall()
			wait := retry503Backoffs[attempt]
			writeAuditLog(logf, "http_retry", map[string]any{
				"call":          callIdx,
				"status":        resp.StatusCode,
				"retry_attempt": attempt + 1,
				"backoff_ms":    wait.Milliseconds(),
				"body_bytes":    len(errBody),
			})
			timer := time.NewTimer(wait)
			select {
			case <-runCtx.Done():
				timer.Stop()
				return nil, nil, true, runCtx.Err()
			case <-timer.C:
			}
			continue
		}
		return resp, cancelCall, true, nil
	}
	return nil, nil, true, errors.New("503 retry exhausted")
}

func (d *Driver) Invoke(ctx context.Context, req brain.InvokeRequest, sink brain.InvokeSink) brain.InvokeResult {
	logPath := filepath.Join(req.AttemptDir, fmt.Sprintf("r%d.stream.jsonl", req.RunNo))
	out := brain.InvokeResult{LogPath: logPath}
	fail := func(c brain.ErrorClass, stop string) brain.InvokeResult {
		out.ErrorClass, out.LocalStop = c, stop
		return out
	}

	if err := d.ReadyCheck(); err != nil {
		return fail(brain.ErrConfig, err.Error())
	}

	for _, im := range req.InlineImages {
		if !strings.HasPrefix(im.MIME, "image/") && (d.dialect.Name != "gemini-native" || len(im.Data) > video.MaxTranscodedBytes) {
			return fail(brain.ErrConfig, "unsupported or oversized inline media")
		}
	}
	// 工具发现（走本地直连 MCP 客户端，绝不经过 API 外部代理）。
	var (
		mcp   *mcpClient
		tools []mcpToolDef
	)
	if req.Kind != "format_fix" && len(req.AllowedTools) > 0 && req.MCPServerURL != "" {
		mcp = newMCPClient(req.MCPServerURL, req.MCPBearerToken, req.MCPTimeout)
		defer mcp.Close()
		var err error
		tools, err = mcp.ListTools(ctx, req.AllowedTools)
		if err != nil {
			return fail(brain.ErrMCPUnavailable, "mcp_list: "+err.Error())
		}
	}

	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(brain.ErrConfig, "log_open: "+err.Error())
	}
	defer logf.Close()

	// 构造初始消息列表。
	var msgs []wireMessage
	if len(req.SystemPrompt) > 0 {
		msgs = append(msgs, wireMessage{
			Role:    d.dialect.SystemRole,
			Content: string(req.SystemPrompt),
		})
	}
	userMsg := wireMessage{
		Role:    "user",
		Content: string(req.Prompt),
	}
	for _, im := range req.InlineImages {
		if len(im.Data) == 0 || im.MIME == "" {
			continue
		}
		userMsg.Images = append(userMsg.Images, mcpImage{
			MIME: im.MIME,
			Data: base64.StdEncoding.EncodeToString(im.Data),
		})
	}
	msgs = append(msgs, userMsg)

	maxTurns := req.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 1
	}
	maxOut := d.effectiveMaxOutputTokens(req.MaxOutputTokens)

	// 预先检验请求编码（防止 extra_body 保护拦截发生在 BeforeDeliver 之后）。
	if _, err := d.codec.EncodeRequest(wireRequest{
		Model:           req.Model,
		Messages:        msgs,
		Tools:           tools,
		MaxOutputTokens: maxOut,
		Dialect:         d.dialect,
		Gemini:          d.cfg.Gemini,
	}); err != nil {
		return fail(brain.ErrConfig, "encode: "+err.Error())
	}

	if req.BeforeDeliver != nil {
		if err := req.BeforeDeliver(ctx, req.RunNo); err != nil {
			return fail(brain.ErrDeliveryRecordFailed, "before_deliver: "+err.Error())
		}
	}

	runCtx := ctx
	var cancelDeadline context.CancelFunc
	if !req.Deadline.IsZero() {
		runCtx, cancelDeadline = context.WithDeadline(ctx, req.Deadline)
		defer cancelDeadline()
	}

	endpoint := d.codec.EndpointURL(d.cfg.BaseURL, req.Model)
	var (
		deliveredAny       bool
		deliveredCalls     int
		usageCompleteCalls int
		totalUsage         brain.Tokens
		turnsDone          int
	)
	initOK := true

	for callIdx := 0; callIdx < maxTurns; callIdx++ {
		if err := runCtx.Err(); err != nil {
			if ctx.Err() != nil {
				out.ErrorClass, out.LocalStop = brain.ErrCrash, "cancelled"
			} else {
				out.ErrorClass, out.LocalStop = brain.ErrTimeout, "deadline"
			}
			break
		}

		payload, err := d.codec.EncodeRequest(wireRequest{
			Model:           req.Model,
			Messages:        msgs,
			Tools:           tools,
			MaxOutputTokens: maxOut,
			Dialect:         d.dialect,
			Gemini:          d.cfg.Gemini,
		})
		if err != nil {
			out.ErrorClass, out.LocalStop = brain.ErrConfig, "encode: "+err.Error()
			break
		}

		writeAuditLog(logf, "request", map[string]any{
			"call":       callIdx,
			"model":      req.Model,
			"messages":   len(msgs),
			"tools":      len(tools),
			"max_output": maxOut,
		})

		resp, cancelCall, callDelivered, doErr := d.doPostWith503Retry(ctx, runCtx, callIdx, endpoint, payload, logf)
		if doErr != nil {
			if callDelivered {
				deliveredAny = true
				deliveredCalls++
			}
			switch {
			case ctx.Err() != nil:
				out.ErrorClass, out.LocalStop = brain.ErrCrash, "cancelled"
			case runCtx.Err() != nil:
				out.ErrorClass, out.LocalStop = brain.ErrTimeout, "deadline"
			default:
				out.ErrorClass = classifyTransportError(doErr, callDelivered)
				out.LocalStop = "transport: " + doErr.Error()
			}
			break
		}

		// 收到响应头即确认本轮已交付上游（单调置 true，永不回退）。
		deliveredAny = true
		deliveredCalls++
		turnsDone = callIdx + 1

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			cancelCall()
			// V-C01：上游错误原文仅用于内存中的错误分类，不持久化上游自由文本，
			// 避免任意格式（如 inline_data.data 路径、\/ 转义等）回显图片载荷落盘。
			cls, retryAt, _ := classifyHTTPFailure(resp.StatusCode, resp.Header, errBody, d.cfg.Clock.Now())
			out.ErrorClass = cls
			out.RetryAt = retryAt
			out.LocalStop = fmt.Sprintf("http_%d:%s", resp.StatusCode, cls)
			auditFields := map[string]any{
				"call":       callIdx,
				"status":     resp.StatusCode,
				"class":      string(cls),
				"body_bytes": len(errBody),
			}
			if !retryAt.IsZero() {
				auditFields["retry_at"] = retryAt.UTC().Format(time.RFC3339)
			}
			writeAuditLog(logf, "http_error", auditFields)
			break
		}

		turnRes, decErr := d.codec.DecodeStream(resp.Body, resp.Header.Get("Content-Type"), d.dialect, callIdx, func(raw []byte) {
			fmt.Fprintf(logf, "{\"at\":%d,\"call\":%d,\"ev\":%s}\n", time.Now().UnixMilli(), callIdx, brain.SanitizeStreamEvent(raw))
		})
		resp.Body.Close()
		if decErr != nil {
			cancelCall()
			switch {
			case ctx.Err() != nil:
				out.ErrorClass, out.LocalStop = brain.ErrCrash, "cancelled"
			case runCtx.Err() != nil:
				out.ErrorClass, out.LocalStop = brain.ErrTimeout, "deadline"
			default:
				out.ErrorClass, out.LocalStop = brain.ErrServer, "stream: "+decErr.Error()
			}
			break
		}

		// 逐请求用量落账与错误即停（API-05 / R4）：
		// 必须先调用 OnRequestUsage，返回任何错误都立即取消并退出循环，绝不执行工具或发起下一轮。
		if toks, ok := d.dialect.normalizeUsage(turnRes.Usage); ok {
			if d.dialect.StreamIncludeUsage && sink != nil {
				msgID := fmt.Sprintf("call-%d:%s", callIdx, turnRes.ResponseID)
				if uerr := sink.OnRequestUsage(req.Model, msgID, toks); uerr != nil {
					cancelCall()
					if errors.Is(uerr, brain.ErrOverBudgetSignal) {
						out.ErrorClass, out.LocalStop = brain.ErrOverBudget, "over_budget"
					} else {
						out.ErrorClass, out.LocalStop = brain.ErrCrash, "usage_record_failed: "+uerr.Error()
					}
					break
				}
			}
			usageCompleteCalls++
			totalUsage = totalUsage.Add(toks)
		}
		cancelCall()

		if turnRes.Blocked {
			out.ErrorClass, out.LocalStop = brain.ErrContentBlocked, "prompt_blocked: PROHIBITED_CONTENT"
			break
		}
		if turnRes.HitLengthCap {
			out.ErrorClass, out.LocalStop = brain.ErrOutputCap, "output_cap"
			out.Text = turnRes.Text
			break
		}
		if len(turnRes.ToolCalls) > 0 {
			if req.Kind == "format_fix" {
				out.ErrorClass, out.LocalStop = brain.ErrInvalidOutput, "tool_in_format_fix"
				break
			}
			if callIdx+1 >= maxTurns {
				out.ErrorClass, out.LocalStop = brain.ErrMaxTurns, "max_turns"
				break
			}
			msgs = append(msgs, wireMessage{
				Role:      "assistant",
				Content:   turnRes.Text,
				ToolCalls: turnRes.ToolCalls,
			})
			toolAborted := false
			for _, tc := range turnRes.ToolCalls {
				if sink != nil {
					sink.OnToolUse()
				}
				// 未获准工具、无工具网关或畸形参数不绕过网关直接续轮，防止未追加预算发起下次 HTTP 请求（C04）。
				if !slices.Contains(req.AllowedTools, tc.Function.Name) {
					out.ErrorClass, out.LocalStop = brain.ErrInvalidOutput, "unallowed_tool: "+tc.Function.Name
					toolAborted = true
					break
				}
				if mcp == nil {
					out.ErrorClass, out.LocalStop = brain.ErrInvalidOutput, "mcp_unavailable_for_tool: "+tc.Function.Name
					toolAborted = true
					break
				}
				toolRes, cerr := mcp.CallTool(runCtx, tc.Function.Name, tc.Function.Arguments)
				if cerr != nil {
					switch {
					case errors.Is(cerr, errBadToolArgs):
						out.ErrorClass, out.LocalStop = brain.ErrInvalidOutput, "bad_tool_args: "+cerr.Error()
					case ctx.Err() != nil:
						out.ErrorClass, out.LocalStop = brain.ErrCrash, "cancelled"
					case runCtx.Err() != nil:
						out.ErrorClass, out.LocalStop = brain.ErrTimeout, "deadline"
					default:
						out.ErrorClass, out.LocalStop = brain.ErrMCPUnavailable, "mcp_call: "+cerr.Error()
					}
					toolAborted = true
					break
				}
				msgs = append(msgs, wireMessage{
					Role:       "tool",
					ToolCallID: tc.ID,
					ToolName:   tc.Function.Name,
					Content:    toolRes.Text,
					Images:     toolRes.Images,
				})
			}
			if toolAborted {
				break
			}
			continue
		}

		out.Text = turnRes.Text
		out.HasResult = true
		out.ResultJSON, _ = json.Marshal(map[string]any{
			"finish_reason": turnRes.FinishReason,
			"num_turns":     turnsDone,
			"response_id":   turnRes.ResponseID,
		})
		break
	}

	out.Delivered = deliveredAny
	out.NumTurns = turnsDone
	out.Usage = totalUsage
	if deliveredAny {
		out.InitOK = &initOK
	}
	out.UsageKnown = deliveredCalls > 0 &&
		usageCompleteCalls == deliveredCalls &&
		(out.HasResult || out.ErrorClass == brain.ErrOutputCap || out.ErrorClass == brain.ErrContentBlocked)
	if out.ErrorClass == brain.ErrNone {
		out.Exit = "0"
	} else {
		out.Exit = string(out.ErrorClass)
	}
	return out
}

func writeAuditLog(f *os.File, kind string, fields map[string]any) {
	rec := map[string]any{"at": time.Now().UnixMilli(), "kind": kind}
	for k, v := range fields {
		rec[k] = v
	}
	b, _ := json.Marshal(rec)
	_, _ = f.Write(append(b, '\n'))
}

func jsonOrString(b []byte) string {
	if json.Valid(b) {
		return string(b)
	}
	q, _ := json.Marshal(string(b))
	return string(q)
}
