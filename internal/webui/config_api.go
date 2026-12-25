package webui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/ops"
)

// DialectPreset 为前端提供开箱即用的方言模板，不改变后端校验逻辑。
type DialectPreset struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	BaseURL     string `json:"base_url"`
	APIKeyEnv   string `json:"api_key_env"`
	DefaultChat string `json:"default_chat"`
	DefaultLow  string `json:"default_low"`
	DefaultProx string `json:"default_proxy"`
	Notes       string `json:"notes"`
}

func dialectPresets() []DialectPreset {
	return []DialectPreset{
		{
			ID:          "deepseek",
			Label:       "DeepSeek",
			BaseURL:     "https://api.deepseek.com/v1",
			APIKeyEnv:   "DEEPSEEK_API_KEY",
			DefaultChat: "deepseek-chat",
			DefaultLow:  "deepseek-chat",
			DefaultProx: "direct",
			Notes:       "国内直连可用，适合做低成本主模型或独立积压概要",
		},
		{
			ID:          "openai",
			Label:       "OpenAI",
			BaseURL:     "https://api.openai.com/v1",
			APIKeyEnv:   "OPENAI_API_KEY",
			DefaultChat: "gpt-4.1",
			DefaultLow:  "gpt-4.1-mini",
			DefaultProx: "inherit",
			Notes:       "默认使用 max_completion_tokens 与 developer/system 角色",
		},
		{
			ID:          "gemini-native",
			Label:       "Gemini 原生 REST（支持安全阈值 / 媒体分辨率）",
			BaseURL:     "https://generativelanguage.googleapis.com/v1beta",
			APIKeyEnv:   "GEMINI_API_KEY",
			DefaultChat: "gemini-2.5-pro",
			DefaultLow:  "gemini-2.5-flash",
			DefaultProx: "inherit",
			Notes:       "直连原生 Gemini REST API，支持 safetySettings、mediaResolution、stopSequences、thinkingConfig",
		},
		{
			ID:          "gemini",
			Label:       "Gemini (OpenAI 兼容)",
			BaseURL:     "https://generativelanguage.googleapis.com/v1beta/openai",
			APIKeyEnv:   "GEMINI_API_KEY",
			DefaultChat: "gemini-2.5-pro",
			DefaultLow:  "gemini-2.5-flash",
			DefaultProx: "inherit",
			Notes:       "自动补齐空 tool_call_id 并保留 thought_signature",
		},
		{
			ID:          "qwen",
			Label:       "通义千问 (DashScope)",
			BaseURL:     "https://dashscope.aliyuncs.com/compatible-mode/v1",
			APIKeyEnv:   "DASHSCOPE_API_KEY",
			DefaultChat: "qwen-plus",
			DefaultLow:  "qwen-turbo",
			DefaultProx: "direct",
			Notes:       "支持通过 compat.extra_body 设置 enable_thinking",
		},
		{
			ID:          "openrouter",
			Label:       "OpenRouter",
			BaseURL:     "https://openrouter.ai/api/v1",
			APIKeyEnv:   "OPENROUTER_API_KEY",
			DefaultChat: "anthropic/claude-sonnet-4",
			DefaultLow:  "google/gemini-2.5-flash",
			DefaultProx: "inherit",
			Notes:       "可按需填写 HTTP-Referer / X-Title 等 extra_headers",
		},
		{
			ID:          "custom",
			Label:       "自定义兼容中转 / 本地服务",
			BaseURL:     "https://example.com/v1",
			APIKeyEnv:   "CUSTOM_API_KEY",
			DefaultChat: "gpt-4o-mini",
			DefaultLow:  "gpt-4o-mini",
			DefaultProx: "direct",
			Notes:       "兼容任意 OpenAI Chat Completions 接口，可按需覆盖 compat",
		},
	}
}

func (s *Server) legacyRuntime() (*config.LegacyRuntimeOverride, bool) {
	if resp, err := ops.CallCtl(s.sockPath(), []string{"__status"}, time.Second); err == nil && resp.Status != nil {
		return resp.Status.Brain.Runtime, true
	}
	if st, err := ops.ReadStatusFile(s.statusPath()); err == nil {
		return st.Brain.Runtime, false
	}
	return nil, false
}

func modelLibrary(cfg config.Config) map[string][]string {
	m := map[string][]string{
		"claude": cleanUniqueStrings(cfg.Brain.Claude.Models),
		"antigravity": cleanUniqueStrings(cfg.Brain.Antigravity.Models),
	}
	for name, ac := range cfg.Brain.API {
		m["api:"+name] = cleanUniqueStrings(ac.Models)
	}
	return m
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	cfgPath := s.configPath()
	rawBytes, readErr := os.ReadFile(cfgPath)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, "读取 config.toml 失败："+readErr.Error())
		return
	}

	var (
		cfg      = config.Defaults()
		valid    = true
		valError string
	)
	if exists {
		loaded, err := validateRawTOML(rawBytes)
		cfg = loaded
		if err != nil {
			valid = false
			valError = err.Error()
		}
	} else {
		valid = false
		valError = "config.toml 尚未创建"
	}

	ensureNonNilConfigFields(&cfg)

	var mtime string
	if fi, err := os.Stat(cfgPath); err == nil {
		mtime = fi.ModTime().Format(time.RFC3339)
	}

	var legacy *config.LegacyRuntimeOverride
	var preview *config.RolesMigrationPreview
	if !cfg.Brain.Roles.IsExplicit() {
		var live bool
		legacy, live = s.legacyRuntime()
		p := cfg.BuildRolesMigrationPreview(legacy)
		if !live && legacy != nil {
			p.Notes = append(p.Notes, "bridge 离线，运行值来自上次状态文件，可能已过期。")
		}
		preview = &p
	}
	roles, _ := cfg.ResolveRoles(legacy)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"model_library":           modelLibrary(cfg),
		"resolved_roles":          roles,
		"roles_migration_preview": preview,
		"exists":           exists,
		"valid":            valid,
		"validation_error": valError,
		"config":           cfg,
		"defaults":         config.Defaults(),
		"raw":              string(rawBytes),
		"dialects":         dialectPresets(),
		"mtime":            mtime,
		"restart_needed":   s.isRestartNeeded(),
		"max_output_cap":   config.MaxOutputTokensCap,
	})
}

type configMutationReq struct {
	Mode   string          `json:"mode"`   // "structured" | "raw"
	Config json.RawMessage `json:"config"` // mode=="structured" 时使用
	Raw    string          `json:"raw"`    // mode=="raw" 时使用
}

func parseAndValidateConfigReq(req configMutationReq) (config.Config, []byte, error) {
	switch strings.TrimSpace(req.Mode) {
	case "", "structured":
		if len(req.Config) == 0 {
			return config.Config{}, nil, errors.New("缺少 config 字段")
		}
		cfg := config.Defaults()
		// API map 置空，避免默认值之外的残留并允许删除端点
		cfg.Brain.API = nil
		dec := json.NewDecoder(bytes.NewReader(req.Config))
		dec.UseNumber()
		if err := dec.Decode(&cfg); err != nil {
			return config.Config{}, nil, fmt.Errorf("配置结构解析失败：%w", err)
		}
		normalizeConfig(&cfg)
		if err := cfg.Validate(); err != nil {
			return cfg, nil, err
		}
		tomlBytes, err := encodeConfigTOML(cfg)
		if err != nil {
			return cfg, nil, err
		}
		// 二次用真实 TOML 解析链路验证往返一致且无未识别键
		validated, err := validateRawTOML(tomlBytes)
		if err != nil {
			return cfg, tomlBytes, fmt.Errorf("TOML 往返校验失败：%w", err)
		}
		return validated, tomlBytes, nil

	case "raw":
		rawBytes := []byte(req.Raw)
		if len(bytes.TrimSpace(rawBytes)) == 0 {
			return config.Config{}, nil, errors.New("config.toml 内容不能为空")
		}
		if !bytes.HasSuffix(rawBytes, []byte("\n")) {
			rawBytes = append(rawBytes, '\n')
		}
		validated, err := validateRawTOML(rawBytes)
		if err != nil {
			return validated, rawBytes, err
		}
		return validated, rawBytes, nil

	default:
		return config.Config{}, nil, fmt.Errorf("不支持的模式 %q", req.Mode)
	}
}

func (s *Server) handleValidateConfig(w http.ResponseWriter, r *http.Request) {
	var req configMutationReq
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, tomlBytes, err := parseAndValidateConfigReq(req)
	roles, _ := cfg.ResolveRoles(nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"valid": false,
			"resolved_roles": roles,
			"error": err.Error(),
			"toml":  string(tomlBytes),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"valid":  true,
		"resolved_roles": roles,
		"config": cfg,
		"toml":   string(tomlBytes),
	})
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var req configMutationReq
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, tomlBytes, err := parseAndValidateConfigReq(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.fileMu.Lock()
	cfgPath := s.configPath()
	// Validate 已检查候选配置的最终绑定。兼容模式还须保护启动时会覆盖磁盘的运行行。
	if old, rerr := os.ReadFile(cfgPath); rerr == nil && len(old) > 0 {
		if !cfg.Brain.Roles.IsExplicit() {
			prev, _ := validateRawTOML(old)
			var row *config.LegacyRuntimeOverride
			for _, name := range prev.APINames() {
				if _, kept := cfg.Brain.API[name]; kept {
					continue
				}
				if row == nil {
					row, _ = s.legacyRuntime()
					if row == nil {
						break
					}
				}
				if row.Provider == "api:"+name {
					s.fileMu.Unlock()
					writeError(w, http.StatusBadRequest, "brain_runtime 仍引用 "+row.Provider+"，请先切换主聊或同次迁移角色")
					return
				}
			}
		}
		_ = atomicWriteFile(cfgPath+".bak", old, 0o644)
	}
	if err := writePreservingInode(cfgPath, tomlBytes, 0o644); err != nil {
		s.fileMu.Unlock()
		writeError(w, http.StatusInternalServerError, "写入 config.toml 失败："+err.Error())
		return
	}
	s.fileMu.Unlock()
	s.log.Info("已保存 config.toml", "mode", req.Mode, "provider", cfg.Brain.Provider, "api_count", len(cfg.Brain.API))

	// 若 bridge 正在运行，顺手触发一次 /brain reload 同步数据库 brain_runtime 中的驱动与模型；
	// 失败不阻断保存（例如 bridge 未启动，或新增了需重启才注册的新 API 端点）。
	brainReloaded := false
	brainReloadMsg := ""
	if cfg.Brain.Roles.IsExplicit() {
		brainReloadMsg = "角色配置将在重启 bridge 后生效"
	} else if resp, rerr := ops.CallCtl(s.sockPath(), []string{"brain", "reload"}, 3*time.Second); rerr == nil {
		brainReloadMsg = strings.TrimSpace(resp.Text)
		if strings.HasPrefix(brainReloadMsg, "已按 config.toml 重载大脑") {
			brainReloaded = true
		}
	}

	ensureNonNilConfigFields(&cfg)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"config":           cfg,
		"raw":              string(tomlBytes),
		"restart_needed":   cfg.Brain.Roles.IsExplicit() || s.isRestartNeeded(),
		"brain_reloaded":   brainReloaded,
		"brain_reload_msg": brainReloadMsg,
	})
}

func validateRawTOML(raw []byte) (config.Config, error) {
	c := config.Defaults()
	md, err := toml.Decode(string(raw), &c)
	if err != nil {
		return c, fmt.Errorf("TOML 语法错误：%w", err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return c, fmt.Errorf("配置中有不认识的项：%v", und)
	}
	return c, c.Validate()
}

func encodeConfigTOML(cfg config.Config) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# bridge 的非敏感配置（由 WebUI 校验后生成；修改后重启 bridge 生效）。\n")
	buf.WriteString("# 凭证密钥统一存放在 .env（权限 600）中。\n\n")
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("序列化 TOML 失败：%w", err)
	}
	out := buf.Bytes()
	if !bytes.HasSuffix(out, []byte("\n")) {
		out = append(out, '\n')
	}
	return out, nil
}

// normalizeConfig 清理前端提交的空白字符串、空 map 以及将 json.Number 规整为 int64/float64。
func normalizeConfig(cfg *config.Config) {
	cfg.Identity.Timezone = strings.TrimSpace(cfg.Identity.Timezone)
	cfg.Paths.Data = strings.TrimSpace(cfg.Paths.Data)
	cfg.Paths.Identity = strings.TrimSpace(cfg.Paths.Identity)
	cfg.Paths.Relations = strings.TrimSpace(cfg.Paths.Relations)
	cfg.Brain.Claude.Models = cleanUniqueStrings(cfg.Brain.Claude.Models)
	cfg.Brain.Antigravity.Models = cleanUniqueStrings(cfg.Brain.Antigravity.Models)
	cfg.Brain.Provider = strings.TrimSpace(cfg.Brain.Provider)
	cfg.Brain.DigestProvider = strings.TrimSpace(cfg.Brain.DigestProvider)
	cfg.Brain.DigestModel = strings.TrimSpace(cfg.Brain.DigestModel)
	cfg.OneBot.URL = strings.TrimSpace(cfg.OneBot.URL)
	cfg.Search.URL = strings.TrimSpace(cfg.Search.URL)

	cleanNames := make([]string, 0, len(cfg.Identity.Names))
	for _, n := range cfg.Identity.Names {
		if t := strings.TrimSpace(n); t != "" {
			cleanNames = append(cleanNames, t)
		}
	}
	cfg.Identity.Names = cleanNames

	cleanEngines := make([]string, 0, len(cfg.Search.Engines))
	for _, e := range cfg.Search.Engines {
		if t := strings.TrimSpace(e); t != "" {
			cleanEngines = append(cleanEngines, t)
		}
	}
	cfg.Search.Engines = cleanEngines

	cfg.Autonomy.AttentionAllowChats = cleanUniqueStrings(cfg.Autonomy.AttentionAllowChats)
	cfg.Autonomy.PlanAllowChats = cleanUniqueStrings(cfg.Autonomy.PlanAllowChats)
	cfg.Autonomy.ActiveSendAllowChats = cleanUniqueStrings(cfg.Autonomy.ActiveSendAllowChats)
	cfg.Schedule.QuietHours = strings.TrimSpace(cfg.Schedule.QuietHours)
	cfg.Schedule.FreeTimeSlots = cleanUniqueStrings(cfg.Schedule.FreeTimeSlots)
	cfg.Reflect.DailyBriefTime = strings.TrimSpace(cfg.Reflect.DailyBriefTime)
	if cfg.Usage.Limits != nil {
		cleanedLimits := make(map[string]int64, len(cfg.Usage.Limits))
		for k, v := range cfg.Usage.Limits {
			if tk := strings.TrimSpace(k); tk != "" {
				cleanedLimits[tk] = v
			}
		}
		cfg.Usage.Limits = cleanedLimits
	}

	if len(cfg.Brain.API) == 0 {
		cfg.Brain.API = nil
		return
	}
	cleanedAPI := make(map[string]config.APIBrainConfig, len(cfg.Brain.API))
	for k, v := range cfg.Brain.API {
		name := strings.TrimSpace(k)
		v.Models = cleanUniqueStrings(v.Models)
		v.Dialect = strings.TrimSpace(v.Dialect)
		v.BaseURL = strings.TrimSpace(v.BaseURL)
		v.ProbeURL = strings.TrimSpace(v.ProbeURL)
		v.APIKeyEnv = strings.TrimSpace(v.APIKeyEnv)
		v.Proxy = strings.TrimSpace(v.Proxy)
		v.ModelChat = strings.TrimSpace(v.ModelChat)
		v.ModelChatLow = strings.TrimSpace(v.ModelChatLow)
		v.ModelDigest = strings.TrimSpace(v.ModelDigest)
		v.ModelCheck = strings.TrimSpace(v.ModelCheck)
		v.Compat.MaxTokensField = strings.TrimSpace(v.Compat.MaxTokensField)
		v.Compat.SystemRole = strings.TrimSpace(v.Compat.SystemRole)
		v.Compat.ReasoningEffort = strings.TrimSpace(v.Compat.ReasoningEffort)

		if len(v.ExtraHeaders) > 0 {
			h := make(map[string]string, len(v.ExtraHeaders))
			for hk, hv := range v.ExtraHeaders {
				if tk := strings.TrimSpace(hk); tk != "" {
					h[tk] = strings.TrimSpace(hv)
				}
			}
			if len(h) > 0 {
				v.ExtraHeaders = h
			} else {
				v.ExtraHeaders = nil
			}
		} else {
			v.ExtraHeaders = nil
		}

		if len(v.Compat.ExtraBody) > 0 {
			v.Compat.ExtraBody = normalizeAnyMap(v.Compat.ExtraBody)
		} else {
			v.Compat.ExtraBody = nil
		}

		v.Gemini.MediaResolution = strings.TrimSpace(v.Gemini.MediaResolution)
		if len(v.Gemini.SafetySettings) > 0 {
			ss := make(map[string]string, len(v.Gemini.SafetySettings))
			for cat, thr := range v.Gemini.SafetySettings {
				tc, tt := strings.TrimSpace(cat), strings.TrimSpace(thr)
				if tc != "" && tt != "" {
					ss[tc] = tt
				}
			}
			if len(ss) > 0 {
				v.Gemini.SafetySettings = ss
			} else {
				v.Gemini.SafetySettings = nil
			}
		} else {
			v.Gemini.SafetySettings = nil
		}
		if len(v.Gemini.StopSequences) > 0 {
			stops := make([]string, 0, len(v.Gemini.StopSequences))
			for _, st := range v.Gemini.StopSequences {
				if st != "" {
					stops = append(stops, st)
				}
			}
			if len(stops) > 0 {
				v.Gemini.StopSequences = stops
			} else {
				v.Gemini.StopSequences = nil
			}
		} else {
			v.Gemini.StopSequences = nil
		}

		cleanedAPI[name] = v
	}
	cfg.Brain.API = cleanedAPI
}

func ensureNonNilConfigFields(cfg *config.Config) {
	if cfg.Brain.API == nil {
		cfg.Brain.API = map[string]config.APIBrainConfig{}
	}
	if cfg.Identity.Names == nil {
		cfg.Identity.Names = []string{}
	}
	if cfg.Router.IgnoredSenders == nil {
		cfg.Router.IgnoredSenders = []int64{}
	}
	if cfg.Search.Engines == nil {
		cfg.Search.Engines = []string{}
	}
	if cfg.Autonomy.AttentionAllowChats == nil {
		cfg.Autonomy.AttentionAllowChats = []string{}
	}
	if cfg.Autonomy.PlanAllowChats == nil {
		cfg.Autonomy.PlanAllowChats = []string{}
	}
	if cfg.Autonomy.ActiveSendAllowChats == nil {
		cfg.Autonomy.ActiveSendAllowChats = []string{}
	}
	if cfg.Schedule.FreeTimeSlots == nil {
		cfg.Schedule.FreeTimeSlots = []string{}
	}
	if cfg.Usage.Limits == nil {
		cfg.Usage.Limits = map[string]int64{}
	}
}

func cleanUniqueStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

func normalizeAnyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeAny(v)
	}
	return out
}

func normalizeAny(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		return normalizeAnyMap(x)
	case []any:
		arr := make([]any, len(x))
		for i, it := range x {
			arr[i] = normalizeAny(it)
		}
		return arr
	default:
		return v
	}
}
