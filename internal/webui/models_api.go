package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
)

// ModelOption 表示下拉框中的一个模型选项。
type ModelOption struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

func defaultModelCatalog() map[string][]ModelOption {
	return map[string][]ModelOption{
		"antigravity": {
			{ID: "gemini-4-neon-low", Label: "Gemini 4 Neon (Low)"},
			{ID: "gemini-4-neon-medium", Label: "Gemini 4 Neon (Medium)"},
			{ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"},
			{ID: "gemini-4-neon-xhigh", Label: "Gemini 4 Neon (XHigh)"},
			{ID: "gemini-4-hydrogen-low", Label: "Gemini 4 Hydrogen (Low)"},
			{ID: "gemini-4-hydrogen-medium", Label: "Gemini 4 Hydrogen (Medium)"},
			{ID: "gemini-4-hydrogen-high", Label: "Gemini 4 Hydrogen (High)"},
			{ID: "gemini-4-hydrogen-xhigh", Label: "Gemini 4 Hydrogen (XHigh)"},
			{ID: "gemini-4-carbon-low", Label: "Gemini 4 Carbon (Low)"},
			{ID: "gemini-4-carbon-medium", Label: "Gemini 4 Carbon (Medium)"},
			{ID: "gemini-4-carbon-high", Label: "Gemini 4 Carbon (High)"},
			{ID: "claude-opus-5-5-low", Label: "Claude Opus 5.5 (Low)"},
			{ID: "claude-opus-5-5-medium", Label: "Claude Opus 5.5 (Medium)"},
			{ID: "claude-opus-5-5-high", Label: "Claude Opus 5.5 (High)"},
			{ID: "claude-sonnet-5-5-low", Label: "Claude Sonnet 5.5 (Low)"},
			{ID: "claude-sonnet-5-5-medium", Label: "Claude Sonnet 5.5 (Medium)"},
			{ID: "claude-sonnet-5-5-high", Label: "Claude Sonnet 5.5 (High)"},
			{ID: "gemini-pro-orchestrator-neon", Label: "Orchestrator (Neon)"},
			{ID: "gemini-pro-orchestrator", Label: "Orchestrator (Carbon)"},
			{ID: "gemini-pro-orchestrator-argon", Label: "Orchestrator (Argon)"},
		},
		"claude": {
			{ID: "claude-opus-5-5", Label: "Claude Opus 5.5"},
			{ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5"},
			{ID: "claude-haiku-5-5", Label: "Claude Haiku 5.5"},
			{ID: "claude-opus-4-5", Label: "Claude Opus 4.5"},
			{ID: "claude-sonnet-4-5", Label: "Claude Sonnet 4.5"},
			{ID: "claude-haiku-4-5", Label: "Claude Haiku 4.5"},
		},
		"deepseek": {
			{ID: "deepseek-chat", Label: "DeepSeek Chat (V3)"},
			{ID: "deepseek-reasoner", Label: "DeepSeek Reasoner (R1)"},
		},
		"openai": {
			{ID: "gpt-4.1", Label: "GPT-4.1"},
			{ID: "gpt-4.1-mini", Label: "GPT-4.1 Mini"},
			{ID: "gpt-4.1-nano", Label: "GPT-4.1 Nano"},
			{ID: "gpt-4o", Label: "GPT-4o"},
			{ID: "gpt-4o-mini", Label: "GPT-4o Mini"},
			{ID: "o4-mini", Label: "o4-mini"},
		},
		"gemini-native": {
			{ID: "gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "gemini-2.5-flash-lite", Label: "Gemini 2.5 Flash-Lite"},
		},
		"gemini": {
			{ID: "gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "gemini-2.5-flash-lite", Label: "Gemini 2.5 Flash-Lite"},
		},
		"qwen": {
			{ID: "qwen-max", Label: "Qwen Max"},
			{ID: "qwen-plus", Label: "Qwen Plus"},
			{ID: "qwen-turbo", Label: "Qwen Turbo"},
			{ID: "qwen3-235b-a22b", Label: "Qwen3 235B"},
		},
		"openrouter": {
			{ID: "anthropic/claude-sonnet-4", Label: "Claude Sonnet 4"},
			{ID: "anthropic/claude-opus-4", Label: "Claude Opus 4"},
			{ID: "google/gemini-2.5-pro", Label: "Gemini 2.5 Pro"},
			{ID: "google/gemini-2.5-flash", Label: "Gemini 2.5 Flash"},
			{ID: "deepseek/deepseek-chat-v3-0324", Label: "DeepSeek V3"},
			{ID: "openai/gpt-4.1-mini", Label: "GPT-4.1 Mini"},
		},
		"custom": {
			{ID: "gpt-4o-mini", Label: "GPT-4o Mini"},
			{ID: "deepseek-chat", Label: "DeepSeek Chat"},
		},
	}
}

func (s *Server) handleGetModels(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"catalog": defaultModelCatalog(),
	})
}

func (s *Server) handleFetchModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Provider     string            `json:"provider"` // "antigravity" | "api"
		Dialect      string            `json:"dialect"`  // 可选：gemini-native 等
		Bin          string            `json:"bin"`
		BaseURL      string            `json:"base_url"`
		Proxy        string            `json:"proxy"`
		APIKeyEnv    string            `json:"api_key_env"`
		APIKey       string            `json:"api_key"`
		ExtraHeaders map[string]string `json:"extra_headers"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	switch strings.TrimSpace(req.Provider) {
	case "antigravity":
		bin := strings.TrimSpace(req.Bin)
		if bin == "" {
			if cfg, err := config.Load(s.configPath()); err == nil && cfg.Brain.Antigravity.Bin != "" {
				bin = cfg.Brain.Antigravity.Bin
			} else {
				bin = "agy"
			}
		}
		models, err := s.fetchAntigravityModels(ctx, bin)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"models": models,
		})

	case "api":
		models, err := s.fetchOpenAIModels(ctx, req.Dialect, req.BaseURL, req.Proxy, req.APIKeyEnv, req.APIKey, req.ExtraHeaders)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"models": models,
		})

	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持拉取 %q 的模型列表", req.Provider))
	}
}

func (s *Server) fetchAntigravityModels(ctx context.Context, bin string) ([]ModelOption, error) {
	// 安全检查：仅允许可执行文件名或合法绝对路径，避免奇怪参数注入
	if strings.ContainsAny(bin, " \t\r\n;|&$`") {
		return nil, errors.New("agy 可执行文件路径不合法")
	}
	cmd := exec.CommandContext(ctx, bin, "models")
	authHome := filepath.Join(s.opts.RootDir, "data", "agy", "auth_home")
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "WEBUI_TOKEN=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOME="+authHome)
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("执行 %s models 失败：%s", bin, msg)
	}
	models := parseAgyModelsOutput(stdout.String())
	if len(models) == 0 {
		return nil, errors.New("agy models 未返回任何可用模型（请确认已完成 Antigravity OAuth 登录）")
	}
	return models, nil
}

func parseAgyModelsOutput(raw string) []ModelOption {
	var out []ModelOption
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Fetching ") {
			continue
		}
		var id, label string
		if k, v, ok := strings.Cut(line, "\t"); ok {
			id = strings.TrimSpace(k)
			label = strings.TrimSpace(v)
		} else {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			id = fields[0]
			if len(fields) > 1 {
				label = strings.Join(fields[1:], " ")
			}
		}
		// 过滤明显不是模型 ID 的提示文本
		if id == "" || strings.Contains(id, " ") || strings.HasSuffix(id, ":") || strings.HasSuffix(id, "...") {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, ModelOption{ID: id, Label: label})
	}
	return out
}

func (s *Server) fetchOpenAIModels(ctx context.Context, dialect, baseURL, proxySpec, apiKeyEnv, inlineKey string, extraHeaders map[string]string) ([]ModelOption, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("请先填写 base_url")
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("base_url 必须是合法的 http:// 或 https:// 地址")
	}
	if err := config.ValidateProxyURL(proxySpec); err != nil {
		return nil, fmt.Errorf("proxy 配置无效：%v", err)
	}

	// 解析代理
	tr := http.DefaultTransport.(*http.Transport).Clone()
	switch strings.TrimSpace(proxySpec) {
	case "direct":
		tr.Proxy = nil
	case "", "inherit":
		tr.Proxy = http.ProxyFromEnvironment
	default:
		pu, err := url.Parse(strings.TrimSpace(proxySpec))
		if err != nil {
			return nil, errors.New("proxy URL 解析失败")
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	client := &http.Client{Transport: tr, Timeout: 12 * time.Second}

	// 解析 API Key（优先弹窗临时输入，否则从 .env 读取）
	apiKey := strings.TrimSpace(inlineKey)
	if apiKey == "" && strings.TrimSpace(apiKeyEnv) != "" {
		if sec, err := config.LoadEnv(s.envPath()); err == nil {
			apiKey = sec.APIKey(strings.TrimSpace(apiKeyEnv)).Value()
		}
	}

	isGeminiNative := strings.EqualFold(strings.TrimSpace(dialect), "gemini-native")
	endpoint := baseURL + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, errors.New("构造请求失败")
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		if isGeminiNative {
			req.Header.Set("x-goog-api-key", apiKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}
	for k, v := range extraHeaders {
		if tk := strings.TrimSpace(k); tk != "" {
			req.Header.Set(tk, strings.TrimSpace(v))
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		// 不回显底层 URL/代理凭证
		return nil, errors.New("连接上游 /models 接口失败（请检查 base_url、proxy 与网络连通性）")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, errors.New("读取上游模型列表失败")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("上游 /models 返回 HTTP %d（请检查地址与 API Key）", resp.StatusCode)
	}

	var parsed struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, errors.New("上游返回不是标准的 OpenAI 或 Gemini /models JSON 格式")
	}
	seen := make(map[string]bool)
	out := make([]ModelOption, 0, len(parsed.Data)+len(parsed.Models))
	for _, m := range parsed.Data {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		label := strings.TrimSpace(m.Name)
		if label == id {
			label = ""
		}
		out = append(out, ModelOption{ID: id, Label: label})
	}
	for _, m := range parsed.Models {
		// 仅保留支持 generateContent 的对话模型（若上游未返回方法列表则默认保留）
		if len(m.SupportedGenerationMethods) > 0 {
			okGen := false
			for _, meth := range m.SupportedGenerationMethods {
				if meth == "generateContent" || meth == "streamGenerateContent" {
					okGen = true
					break
				}
			}
			if !okGen {
				continue
			}
		}
		id := strings.TrimPrefix(strings.TrimSpace(m.Name), "models/")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		label := strings.TrimSpace(m.DisplayName)
		if label == id {
			label = ""
		}
		out = append(out, ModelOption{ID: id, Label: label})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) == 0 {
		return nil, errors.New("上游 /models 返回的模型列表为空")
	}
	return out, nil
}
