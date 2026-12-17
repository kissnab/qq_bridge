package openai

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/kissnab/claude_bridge/internal/config"
)

// wireCodec 抽象底层 HTTP/SSE 协议编解码，首版实现 OpenAI Chat Completions；
// Phase B 已按同一接口扩展原生 Google Gemini REST（wire_gemini.go）。
type wireCodec interface {
	EndpointURL(baseURL, model string) string
	ApplyAuth(req *http.Request, apiKey string)
	EncodeRequest(in wireRequest) ([]byte, error)
	DecodeStream(r io.Reader, contentType string, dialect DialectSpec, callIdx int, onEvent func(raw []byte)) (wireTurnResult, error)
}

type wireRequest struct {
	Model           string
	Messages        []wireMessage
	Tools           []mcpToolDef
	MaxOutputTokens int
	Dialect         DialectSpec
	Gemini          config.APIGeminiConfig
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolName   string         `json:"-"` // 供原生 Gemini functionResponse.name 使用
	Images     []mcpImage     `json:"-"` // 工具返回的图片（OpenAI 延后附在整轮 tool 之后，Gemini 挂在 functionResponse.parts）
}

type wireFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// wireToolCall 保留 Gemini 等方言在多轮工具续接中必需的扩展字段（API-06）。
type wireToolCall struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Function     wireFunction    `json:"function"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

type wireTurnResult struct {
	ResponseID   string
	Text         string
	Reasoning    string
	ToolCalls    []wireToolCall
	FinishReason string
	HitLengthCap bool
	Blocked      bool
	Usage        *wireUsage
}

type openaiCodec struct{}

func (openaiCodec) EndpointURL(baseURL, _ string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	return b + "/chat/completions"
}

func (openaiCodec) ApplyAuth(req *http.Request, apiKey string) {
	req.Header.Set("Authorization", "Bearer "+apiKey)
}

func (openaiCodec) EncodeRequest(in wireRequest) ([]byte, error) {
	body := make(map[string]any, 8+len(in.Dialect.ExtraBody))

	// 先写入已校验的 extra_body，并做二次受保护字段防御（API-04 / R3）。
	for k, v := range in.Dialect.ExtraBody {
		if isProtectedExtraKey(k) {
			return nil, fmt.Errorf("compat.extra_body 不允许覆盖受保护字段 %q", k)
		}
		body[k] = v
	}

	body["model"] = in.Model
	body["messages"] = encodeMessages(in.Messages)
	body["stream"] = true
	if in.Dialect.StreamIncludeUsage {
		body["stream_options"] = map[string]any{"include_usage": true}
	}

	capField := in.Dialect.MaxTokensField
	if capField != "max_completion_tokens" {
		capField = "max_tokens"
	}
	if in.MaxOutputTokens > 0 {
		body[capField] = in.MaxOutputTokens
	}
	if in.Dialect.ReasoningEffort != "" {
		body["reasoning_effort"] = in.Dialect.ReasoningEffort
	}
	if len(in.Tools) > 0 {
		tools := make([]map[string]any, 0, len(in.Tools))
		for _, t := range in.Tools {
			params := any(map[string]any{"type": "object", "properties": map[string]any{}})
			if len(t.InputSchema) > 0 && json.Valid(t.InputSchema) {
				params = json.RawMessage(t.InputSchema)
			}
			fn := map[string]any{
				"name":       t.Name,
				"parameters": params,
			}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			tools = append(tools, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
		body["tools"] = tools
	}
	return json.Marshal(body)
}

// encodeMessages 确保 role="tool" 始终携带 content（哪怕为空串），而 assistant 仅发 tool_calls 时省略空 content。
// IMG-03：同轮多个 tool 响应连续发齐后再统一追加 1 条 role="user" 多模态消息携带工具返回的图片。
func encodeMessages(msgs []wireMessage) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch m.Role {
		case "tool":
			var imgParts []map[string]any
			for i < len(msgs) && msgs[i].Role == "tool" {
				tm := msgs[i]
				out = append(out, map[string]any{
					"role":         "tool",
					"content":      tm.Content,
					"tool_call_id": tm.ToolCallID,
				})
				if len(tm.Images) > 0 {
					label := tm.Content
					if label == "" {
						label = tm.ToolCallID
					}
					imgParts = append(imgParts, map[string]any{
						"type": "text",
						"text": fmt.Sprintf("工具调用 %s（%s）返回的图片：", tm.ToolCallID, label),
					})
					for _, im := range tm.Images {
						imgParts = append(imgParts, map[string]any{
							"type": "image_url",
							"image_url": map[string]any{
								"url": fmt.Sprintf("data:%s;base64,%s", im.MIME, im.Data),
							},
						})
					}
				}
				i++
			}
			i-- // 外层循环会再 i++
			if len(imgParts) > 0 {
				out = append(out, map[string]any{
					"role":    "user",
					"content": imgParts,
				})
			}
		case "assistant":
			obj := map[string]any{"role": m.Role}
			if m.Content != "" || len(m.ToolCalls) == 0 {
				obj["content"] = m.Content
			}
			if len(m.ToolCalls) > 0 {
				obj["tool_calls"] = m.ToolCalls
			}
			out = append(out, obj)
		case "user":
			if len(m.Images) > 0 {
				parts := make([]map[string]any, 0, 1+len(m.Images))
				if m.Content != "" {
					parts = append(parts, map[string]any{"type": "text", "text": m.Content})
				}
				for _, im := range m.Images {
					parts = append(parts, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": fmt.Sprintf("data:%s;base64,%s", im.MIME, im.Data),
						},
					})
				}
				out = append(out, map[string]any{
					"role":    "user",
					"content": parts,
				})
			} else {
				out = append(out, map[string]any{
					"role":    "user",
					"content": m.Content,
				})
			}
		default:
			out = append(out, map[string]any{"role": m.Role, "content": m.Content})
		}
	}
	return out
}

type sseChunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Index        int     `json:"index"`
		FinishReason *string `json:"finish_reason"`
		Delta        *struct {
			Content          string              `json:"content"`
			ReasoningContent string              `json:"reasoning_content"`
			Reasoning        string              `json:"reasoning"`
			ToolCalls        []sseToolCallDelta  `json:"tool_calls"`
		} `json:"delta"`
		Message *struct {
			Content          string         `json:"content"`
			ReasoningContent string         `json:"reasoning_content"`
			Reasoning        string         `json:"reasoning"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type sseToolCallDelta struct {
	Index        int             `json:"index"`
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
	Function     *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolCallBuilder struct {
	id           string
	typ          string
	name         strings.Builder
	args         strings.Builder
	extraContent json.RawMessage
}

var thinkTagRe = regexp.MustCompile(`(?s)<think>.*?</think>\s*`)

func (openaiCodec) DecodeStream(r io.Reader, contentType string, dialect DialectSpec, callIdx int, onEvent func(raw []byte)) (wireTurnResult, error) {
	// 少数中转站在请求 stream=true 时仍可能返回普通 JSON 响应体，顺手兼容。
	if strings.Contains(strings.ToLower(contentType), "application/json") {
		raw, err := io.ReadAll(io.LimitReader(r, 16<<20))
		if err != nil {
			return wireTurnResult{}, err
		}
		if onEvent != nil && len(raw) > 0 {
			onEvent(raw)
		}
		return decodeSingleJSON(raw, dialect, callIdx)
	}

	br := bufio.NewReaderSize(r, 64<<10)
	var (
		res       wireTurnResult
		textBuf   strings.Builder
		reasonBuf strings.Builder
		tcMap     = map[int]*toolCallBuilder{}
		sawDone   bool
		sawFinish bool
		sawAny    bool
	)

	const maxLine = 16 << 20
	for {
		line, err := readSSELine(br, maxLine)
		if len(line) > 0 {
			s := strings.TrimSpace(string(line))
			if strings.HasPrefix(s, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(s, "data:"))
				if data == "" {
					goto next
				}
				if data == "[DONE]" {
					sawDone = true
					break
				}
				if onEvent != nil {
					onEvent([]byte(data))
				}
				var ch sseChunk
				if uerr := json.Unmarshal([]byte(data), &ch); uerr != nil {
					goto next
				}
				if ch.Error != nil && ch.Error.Message != "" {
					return res, errors.New(ch.Error.Message)
				}
				sawAny = true
				if ch.ID != "" && res.ResponseID == "" {
					res.ResponseID = ch.ID
				}
				if ch.Usage != nil {
					res.Usage = ch.Usage
				}
				if len(ch.Choices) > 0 {
					c0 := ch.Choices[0]
					if c0.FinishReason != nil && *c0.FinishReason != "" {
						res.FinishReason = *c0.FinishReason
						sawFinish = true
						if res.FinishReason == "length" {
							res.HitLengthCap = true
						}
					}
					if c0.Delta != nil {
						if c0.Delta.Content != "" {
							textBuf.WriteString(c0.Delta.Content)
						}
						if c0.Delta.ReasoningContent != "" {
							reasonBuf.WriteString(c0.Delta.ReasoningContent)
						}
						if c0.Delta.Reasoning != "" {
							reasonBuf.WriteString(c0.Delta.Reasoning)
						}
						for _, dtc := range c0.Delta.ToolCalls {
							b := tcMap[dtc.Index]
							if b == nil {
								b = &toolCallBuilder{}
								tcMap[dtc.Index] = b
							}
							if dtc.ID != "" {
								b.id = dtc.ID
							}
							if dtc.Type != "" {
								b.typ = dtc.Type
							}
							if dtc.Function != nil {
								if dtc.Function.Name != "" {
									b.name.WriteString(dtc.Function.Name)
								}
								if dtc.Function.Arguments != "" {
									b.args.WriteString(dtc.Function.Arguments)
								}
							}
							if len(dtc.ExtraContent) > 0 && string(dtc.ExtraContent) != "null" {
								cp := make([]byte, len(dtc.ExtraContent))
								copy(cp, dtc.ExtraContent)
								b.extraContent = cp
							}
						}
					}
				}
			}
		}
	next:
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return res, err
		}
	}

	if !sawDone && !sawFinish {
		if !sawAny {
			return res, io.ErrUnexpectedEOF
		}
		return res, io.ErrUnexpectedEOF
	}

	res.Reasoning = reasonBuf.String()
	res.Text = cleanModelText(textBuf.String(), dialect.StripReasoningContent)
	res.ToolCalls = finalizeToolCalls(tcMap, callIdx)
	return res, nil
}

func decodeSingleJSON(raw []byte, dialect DialectSpec, callIdx int) (wireTurnResult, error) {
	var ch sseChunk
	if err := json.Unmarshal(raw, &ch); err != nil {
		return wireTurnResult{}, err
	}
	if ch.Error != nil && ch.Error.Message != "" {
		return wireTurnResult{}, errors.New(ch.Error.Message)
	}
	res := wireTurnResult{ResponseID: ch.ID, Usage: ch.Usage}
	if len(ch.Choices) > 0 {
		c0 := ch.Choices[0]
		if c0.FinishReason != nil {
			res.FinishReason = *c0.FinishReason
			res.HitLengthCap = res.FinishReason == "length"
		}
		if c0.Message != nil {
			res.Reasoning = c0.Message.ReasoningContent + c0.Message.Reasoning
			res.Text = cleanModelText(c0.Message.Content, dialect.StripReasoningContent)
			for i, tc := range c0.Message.ToolCalls {
				if tc.ID == "" {
					tc.ID = fmt.Sprintf("call_%d_%d", callIdx, i)
				}
				if tc.Type == "" {
					tc.Type = "function"
				}
				res.ToolCalls = append(res.ToolCalls, tc)
			}
		}
	}
	return res, nil
}

func finalizeToolCalls(tcMap map[int]*toolCallBuilder, callIdx int) []wireToolCall {
	if len(tcMap) == 0 {
		return nil
	}
	idxs := make([]int, 0, len(tcMap))
	for idx := range tcMap {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	out := make([]wireToolCall, 0, len(idxs))
	for _, idx := range idxs {
		b := tcMap[idx]
		id := b.id
		if id == "" {
			id = fmt.Sprintf("call_%d_%d", callIdx, idx)
		}
		typ := b.typ
		if typ == "" {
			typ = "function"
		}
		out = append(out, wireToolCall{
			ID:   id,
			Type: typ,
			Function: wireFunction{
				Name:      b.name.String(),
				Arguments: b.args.String(),
			},
			ExtraContent: b.extraContent,
		})
	}
	return out
}

func cleanModelText(s string, stripReasoning bool) string {
	if !stripReasoning {
		return s
	}
	if strings.Contains(s, "<think>") {
		s = thinkTagRe.ReplaceAllString(s, "")
	}
	return s
}

func readSSELine(br *bufio.Reader, maxLen int) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := br.ReadLine()
		buf = append(buf, chunk...)
		if len(buf) > maxLen {
			return nil, errors.New("SSE 行超过上限")
		}
		if err != nil || !isPrefix {
			return buf, err
		}
	}
}
