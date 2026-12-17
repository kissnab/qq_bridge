package openai

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// geminiCodec 实现 Google 原生 Gemini REST API（v1beta :streamGenerateContent?alt=sse）。
// 相比 OpenAI 兼容层，原生协议支持 safetySettings、mediaResolution、stopSequences、thinkingConfig 等专属选项。
type geminiCodec struct{}

func (geminiCodec) EndpointURL(baseURL, model string) string {
	b := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if strings.Contains(b, ":streamGenerateContent") {
		if !strings.Contains(b, "alt=") {
			if strings.Contains(b, "?") {
				return b + "&alt=sse"
			}
			return b + "?alt=sse"
		}
		return b
	}
	if strings.Contains(b, ":generateContent") {
		return b
	}
	m := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	return b + "/models/" + url.PathEscape(m) + ":streamGenerateContent?alt=sse"
}

func (geminiCodec) ApplyAuth(req *http.Request, apiKey string) {
	req.Header.Set("x-goog-api-key", apiKey)
}

func (geminiCodec) EncodeRequest(in wireRequest) ([]byte, error) {
	body := make(map[string]any, 6+len(in.Dialect.ExtraBody))

	// 写入已校验的 extra_body，禁止覆盖原生协议的核心受保护字段（API-04 / R3）。
	for k, v := range in.Dialect.ExtraBody {
		if isProtectedExtraKey(k) {
			return nil, fmt.Errorf("compat.extra_body 不允许覆盖受保护字段 %q", k)
		}
		body[k] = v
	}

	var sysParts []map[string]any
	var contents []map[string]any

	for i := 0; i < len(in.Messages); i++ {
		m := in.Messages[i]
		switch m.Role {
		case "system", "developer":
			if m.Content != "" {
				sysParts = append(sysParts, map[string]any{"text": m.Content})
			}
		case "user":
			parts := make([]map[string]any, 0, 1+len(m.Images))
			if m.Content != "" || len(m.Images) == 0 {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, im := range m.Images {
				parts = append(parts, map[string]any{
					"inlineData": map[string]any{
						"mimeType": im.MIME,
						"data":     im.Data,
					},
				})
			}
			contents = append(contents, map[string]any{
				"role":  "user",
				"parts": parts,
			})
		case "assistant":
			parts := make([]map[string]any, 0, 1+len(m.ToolCalls))
			if m.Content != "" {
				parts = append(parts, map[string]any{"text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				argsObj := any(map[string]any{})
				if raw := strings.TrimSpace(tc.Function.Arguments); raw != "" {
					var parsed any
					if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
						argsObj = parsed
					}
				}
				part := map[string]any{
					"functionCall": map[string]any{
						"name": tc.Function.Name,
						"args": argsObj,
					},
				}
				if sig := extractThoughtSignature(tc.ExtraContent); sig != "" {
					part["thoughtSignature"] = sig
				}
				parts = append(parts, part)
			}
			if len(parts) > 0 {
				contents = append(contents, map[string]any{
					"role":  "model",
					"parts": parts,
				})
			}
		case "tool":
			// Gemini 要求同轮连续工具响应合并在同一条 role="user" 的 parts 数组中。
			var respParts []map[string]any
			for i < len(in.Messages) && in.Messages[i].Role == "tool" {
				tm := in.Messages[i]
				name := tm.ToolName
				if name == "" {
					name = tm.ToolCallID
				}
				fnResp := map[string]any{
					"name": name,
					"response": map[string]any{
						"result": tm.Content,
					},
				}
				if len(tm.Images) > 0 {
					imgParts := make([]map[string]any, 0, len(tm.Images))
					for _, im := range tm.Images {
						imgParts = append(imgParts, map[string]any{
							"inlineData": map[string]any{
								"mimeType": im.MIME,
								"data":     im.Data,
							},
						})
					}
					fnResp["parts"] = imgParts
				}
				respParts = append(respParts, map[string]any{
					"functionResponse": fnResp,
				})
				i++
			}
			i-- // 外层循环会再 i++
			contents = append(contents, map[string]any{
				"role":  "user",
				"parts": respParts,
			})
		}
	}

	if len(sysParts) > 0 {
		body["systemInstruction"] = map[string]any{"parts": sysParts}
	}
	body["contents"] = contents

	// generationConfig：严格强制单候选与硬输出上限（API-04 / R3）。
	genCfg := map[string]any{
		"candidateCount": 1,
	}
	if in.MaxOutputTokens > 0 {
		genCfg["maxOutputTokens"] = in.MaxOutputTokens
	}
	if mr := strings.TrimSpace(in.Gemini.MediaResolution); mr != "" {
		genCfg["mediaResolution"] = mr
	}
	if len(in.Gemini.StopSequences) > 0 {
		stops := make([]string, 0, len(in.Gemini.StopSequences))
		for _, s := range in.Gemini.StopSequences {
			if s != "" {
				stops = append(stops, s)
			}
		}
		if len(stops) > 0 {
			genCfg["stopSequences"] = stops
		}
	}
	if tc := buildGeminiThinkingConfig(in.Gemini.ThinkingBudget, in.Gemini.IncludeThoughts, in.Dialect.ReasoningEffort); len(tc) > 0 {
		genCfg["thinkingConfig"] = tc
	}
	body["generationConfig"] = genCfg

	// safetySettings：按类别排序输出，保证请求体确定性。
	if len(in.Gemini.SafetySettings) > 0 {
		cats := make([]string, 0, len(in.Gemini.SafetySettings))
		for cat, thr := range in.Gemini.SafetySettings {
			if strings.TrimSpace(thr) != "" {
				cats = append(cats, cat)
			}
		}
		sort.Strings(cats)
		if len(cats) > 0 {
			ss := make([]map[string]string, 0, len(cats))
			for _, cat := range cats {
				ss = append(ss, map[string]string{
					"category":  cat,
					"threshold": strings.TrimSpace(in.Gemini.SafetySettings[cat]),
				})
			}
			body["safetySettings"] = ss
		}
	}

	// MCP 工具声明
	if len(in.Tools) > 0 {
		decls := make([]map[string]any, 0, len(in.Tools))
		for _, t := range in.Tools {
			decl := map[string]any{
				"name": t.Name,
			}
			if t.Description != "" {
				decl["description"] = t.Description
			}
			if len(t.InputSchema) > 0 && json.Valid(t.InputSchema) {
				if sanitized := sanitizeGeminiSchema(t.InputSchema); sanitized != nil {
					decl["parameters"] = sanitized
				}
			}
			decls = append(decls, decl)
		}
		body["tools"] = []map[string]any{
			{"functionDeclarations": decls},
		}
	}

	return json.Marshal(body)
}

func buildGeminiThinkingConfig(budget *int, includeThoughts *bool, effort string) map[string]any {
	tc := make(map[string]any)
	if budget != nil {
		tc["thinkingBudget"] = *budget
	} else {
		switch strings.ToLower(strings.TrimSpace(effort)) {
		case "low":
			tc["thinkingBudget"] = 1024
		case "medium":
			tc["thinkingBudget"] = 4096
		case "high":
			tc["thinkingBudget"] = 16384
		}
	}
	if includeThoughts != nil {
		tc["includeThoughts"] = *includeThoughts
	}
	return tc
}

func extractThoughtSignature(extra json.RawMessage) string {
	if len(extra) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(extra, &m); err != nil {
		return ""
	}
	if s, ok := m["thoughtSignature"].(string); ok && s != "" {
		return s
	}
	if g, ok := m["google"].(map[string]any); ok {
		if s, ok := g["thought_signature"].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// sanitizeGeminiSchema 去除 Gemini 原生 REST API 不接受的 JSON Schema 关键字（如 $schema、additionalProperties）。
func sanitizeGeminiSchema(raw json.RawMessage) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return cleanGeminiSchemaNode(v)
}

func cleanGeminiSchemaNode(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			switch k {
			case "$schema", "additionalProperties", "$defs", "definitions", "default":
				continue
			case "type":
				// JSON Schema 允许 type 为数组（如 ["string", "null"]），Gemini 要求单字符串 + nullable
				if arr, ok := val.([]any); ok {
					var primary string
					nullable := false
					for _, it := range arr {
						if s, ok := it.(string); ok {
							if s == "null" {
								nullable = true
							} else if primary == "" {
								primary = s
							}
						}
					}
					if primary != "" {
						out["type"] = primary
					}
					if nullable {
						out["nullable"] = true
					}
					continue
				}
				out[k] = val
			default:
				out[k] = cleanGeminiSchemaNode(val)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, it := range x {
			out[i] = cleanGeminiSchemaNode(it)
		}
		return out
	default:
		return v
	}
}

type geminiStreamChunk struct {
	ResponseID string `json:"responseId"`
	Candidates []struct {
		Content *struct {
			Role  string `json:"role"`
			Parts []struct {
				Text             string `json:"text"`
				Thought          bool   `json:"thought"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string          `json:"id"`
					Name string          `json:"name"`
					Args json.RawMessage `json:"args"`
				} `json:"functionCall"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *struct {
		PromptTokenCount        *int64 `json:"promptTokenCount"`
		CachedContentTokenCount int64  `json:"cachedContentTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
		TotalTokenCount         *int64 `json:"totalTokenCount"`
	} `json:"usageMetadata"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (geminiCodec) DecodeStream(r io.Reader, contentType string, dialect DialectSpec, callIdx int, onEvent func(raw []byte)) (wireTurnResult, error) {
	var (
		res       wireTurnResult
		textBuf   strings.Builder
		reasonBuf strings.Builder
		toolSeq   int
		blockWhy  string
	)

	processChunk := func(raw []byte) error {
		if onEvent != nil {
			onEvent(raw)
		}
		var ch geminiStreamChunk
		if err := json.Unmarshal(raw, &ch); err != nil {
			return fmt.Errorf("解析 Gemini 响应块失败：%w", err)
		}
		if ch.Error != nil && ch.Error.Message != "" {
			return errors.New(ch.Error.Message)
		}
		if ch.ResponseID != "" {
			res.ResponseID = ch.ResponseID
		}
		if ch.PromptFeedback != nil && ch.PromptFeedback.BlockReason != "" {
			blockWhy = ch.PromptFeedback.BlockReason
		}
		if ch.UsageMetadata != nil && ch.UsageMetadata.PromptTokenCount != nil {
			prompt := *ch.UsageMetadata.PromptTokenCount
			var comp int64
			hasComp := false
			if ch.UsageMetadata.CandidatesTokenCount != nil {
				comp += *ch.UsageMetadata.CandidatesTokenCount
				hasComp = true
			}
			if ch.UsageMetadata.ThoughtsTokenCount > 0 {
				comp += ch.UsageMetadata.ThoughtsTokenCount
				hasComp = true
			}
			if !hasComp && ch.UsageMetadata.TotalTokenCount != nil && *ch.UsageMetadata.TotalTokenCount >= prompt {
				comp = *ch.UsageMetadata.TotalTokenCount - prompt
				hasComp = true
			}
			if hasComp {
				u := &wireUsage{
					PromptTokens:     &prompt,
					CompletionTokens: &comp,
				}
				if ch.UsageMetadata.CachedContentTokenCount > 0 {
					u.PromptTokensDetails = &struct {
						CachedTokens        int64 `json:"cached_tokens"`
						CacheCreationTokens int64 `json:"cache_creation_tokens"`
					}{
						CachedTokens: ch.UsageMetadata.CachedContentTokenCount,
					}
				}
				res.Usage = u
			}
		}
		for _, cand := range ch.Candidates {
			if cand.FinishReason != "" {
				res.FinishReason = cand.FinishReason
				if cand.FinishReason == "MAX_TOKENS" {
					res.HitLengthCap = true
				}
			}
			if cand.Content == nil {
				continue
			}
			for _, p := range cand.Content.Parts {
				if p.Thought {
					if p.Text != "" {
						reasonBuf.WriteString(p.Text)
					}
					continue
				}
				if p.Text != "" {
					textBuf.WriteString(p.Text)
				}
				if p.FunctionCall != nil && p.FunctionCall.Name != "" {
					argsStr := "{}"
					if trimmed := strings.TrimSpace(string(p.FunctionCall.Args)); trimmed != "" {
						argsStr = trimmed
					}
					id := strings.TrimSpace(p.FunctionCall.ID)
					if id == "" {
						id = fmt.Sprintf("call_%d_%d", callIdx, toolSeq)
					}
					toolSeq++
					var extra json.RawMessage
					if p.ThoughtSignature != "" {
						extra, _ = json.Marshal(map[string]string{"thoughtSignature": p.ThoughtSignature})
					}
					res.ToolCalls = append(res.ToolCalls, wireToolCall{
						ID:   id,
						Type: "function",
						Function: wireFunction{
							Name:      p.FunctionCall.Name,
							Arguments: argsStr,
						},
						ExtraContent: extra,
					})
				}
			}
		}
		return nil
	}

	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		all, err := io.ReadAll(io.LimitReader(r, 8<<20))
		if err != nil {
			return res, err
		}
		trimmed := strings.TrimSpace(string(all))
		if strings.HasPrefix(trimmed, "[") {
			var arr []json.RawMessage
			if err := json.Unmarshal([]byte(trimmed), &arr); err != nil {
				return res, err
			}
			for _, item := range arr {
				if err := processChunk(item); err != nil {
					return res, err
				}
			}
		} else if trimmed != "" {
			if err := processChunk([]byte(trimmed)); err != nil {
				return res, err
			}
		}
	} else {
		br := bufio.NewReaderSize(r, 64<<10)
		var dataLines []string
		flush := func() error {
			if len(dataLines) == 0 {
				return nil
			}
			payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
			dataLines = dataLines[:0]
			if payload == "" || payload == "[DONE]" {
				return nil
			}
			return processChunk([]byte(payload))
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return res, err
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if ferr := flush(); ferr != nil {
					return res, ferr
				}
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
			if errors.Is(err, io.EOF) {
				if ferr := flush(); ferr != nil {
					return res, ferr
				}
				break
			}
		}
	}

	res.Text = textBuf.String()
	res.Reasoning = reasonBuf.String()
	if !dialect.StripReasoningContent && res.Text == "" && res.Reasoning != "" {
		res.Text = res.Reasoning
	}
	if blockWhy == "PROHIBITED_CONTENT" {
		res.Blocked = true
		return res, nil
	}
	if blockWhy != "" && res.Text == "" && len(res.ToolCalls) == 0 {
		return res, fmt.Errorf("prompt_blocked: %s", blockWhy)
	}
	return res, nil
}
