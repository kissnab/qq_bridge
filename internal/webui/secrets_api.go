package webui

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/kissnab/claude_bridge/internal/config"
)

var envKeyRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

type secretItem struct {
	Key          string   `json:"key"`
	Label        string   `json:"label"`
	Description  string   `json:"description"`
	Kind         string   `json:"kind"` // "secret" | "date"
	Present      bool     `json:"present"`
	Value        string   `json:"value,omitempty"` // 仅非敏感字段（如 CLAUDE_TOKEN_ISSUED_AT）返回明文
	ReferencedBy []string `json:"referenced_by,omitempty"`
	BuiltIn      bool     `json:"built_in"`
}

type envLine struct {
	raw   string
	key   string
	value string
	isKV  bool
}

func readEnvLines(path string) ([]envLine, os.FileMode, bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fi.Mode().Perm(), true, err
	}
	var lines []envLine
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			lines = append(lines, envLine{raw: raw})
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			lines = append(lines, envLine{raw: raw})
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		lines = append(lines, envLine{raw: raw, key: key, value: val, isKV: true})
	}
	return lines, fi.Mode().Perm(), true, sc.Err()
}

func (s *Server) handleGetSecrets(w http.ResponseWriter, r *http.Request) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	lines, perm, exists, err := readEnvLines(s.envPath())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取 .env 失败："+err.Error())
		return
	}

	presentMap := make(map[string]string)
	for _, l := range lines {
		if l.isKV && l.key != "" && l.value != "" {
			presentMap[l.key] = l.value
		}
	}

	// 读取 config.toml 中各 API 端点引用的 api_key_env
	refs := make(map[string][]string)
	if cfg, err := config.Load(s.configPath()); err == nil {
		for _, name := range cfg.APINames() {
			envName := strings.TrimSpace(cfg.Brain.API[name].APIKeyEnv)
			if envName != "" {
				refs[envName] = append(refs[envName], "api:"+name)
			}
		}
		if cfg.Brain.Antigravity.AuthMode == "api_key" {
			refs["GEMINI_API_KEY"] = append(refs["GEMINI_API_KEY"], "antigravity")
		}
	}

	builtIns := []secretItem{
		{Key: "ONEBOT_TOKEN", Label: "OneBot 认证令牌", Description: "bridge 连接 LLBot / NapCat 的鉴权令牌（必填）", Kind: "secret", BuiltIn: true},
		{Key: "CLAUDE_CODE_OAUTH_TOKEN", Label: "Claude 订阅令牌", Description: "Claude Code CLI 订阅 OAuth 令牌（使用 claude 驱动时填写）", Kind: "secret", BuiltIn: true},
		{Key: "CLAUDE_TOKEN_ISSUED_AT", Label: "Claude 令牌填入日期", Description: "格式 YYYY-MM-DD，用于提醒令牌有效期（非敏感日期）", Kind: "date", BuiltIn: true},
		{Key: "GEMINI_API_KEY", Label: "Gemini API Key", Description: "Antigravity api_key 模式或 Gemini 兼容端点使用的密钥", Kind: "secret", BuiltIn: true},
	}

	seen := make(map[string]bool)
	items := make([]secretItem, 0, len(builtIns)+len(refs)+len(presentMap))
	for _, b := range builtIns {
		seen[b.Key] = true
		v, ok := presentMap[b.Key]
		b.Present = ok
		if b.Kind == "date" && ok {
			b.Value = v
		}
		b.ReferencedBy = refs[b.Key]
		items = append(items, b)
	}

	// 汇总所有引用的 API Key 和 .env 中已有的自定义键
	extraKeys := make([]string, 0)
	for k := range refs {
		if !seen[k] {
			seen[k] = true
			extraKeys = append(extraKeys, k)
		}
	}
	for k := range presentMap {
		if !seen[k] {
			seen[k] = true
			extraKeys = append(extraKeys, k)
		}
	}
	sort.Strings(extraKeys)

	for _, k := range extraKeys {
		_, ok := presentMap[k]
		items = append(items, secretItem{
			Key:          k,
			Label:        k,
			Description:  "API 端点或自定义环境变量密钥（只写不回显明文）",
			Kind:         "secret",
			Present:      ok,
			ReferencedBy: refs[k],
			BuiltIn:      false,
		})
	}

	permWarn := ""
	if exists && perm&0o077 != 0 {
		permWarn = fmt.Sprintf(".env 当前权限为 %04o，建议保存一次自动修复为 0600", perm)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"exists":         exists,
		"perm_warning":   permWarn,
		"items":          items,
		"restart_needed": s.isRestartNeeded(),
	})
}

type secretUpdate struct {
	Key    string `json:"key"`
	Action string `json:"action"` // "set" | "delete"
	Value  string `json:"value"`
}

func (s *Server) handleSaveSecrets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Updates []secretUpdate `json:"updates"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(req.Updates) == 0 {
		writeError(w, http.StatusBadRequest, "没有待更新的凭证项")
		return
	}

	// 严格校验所有更新项
	opsMap := make(map[string]secretUpdate, len(req.Updates))
	order := make([]string, 0, len(req.Updates))
	for _, u := range req.Updates {
		key := strings.TrimSpace(u.Key)
		if !envKeyRe.MatchString(key) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("键名 %q 非法：只允许大写字母、数字和下划线，且以字母开头", u.Key))
			return
		}
		if key == "ANTHROPIC_API_KEY" {
			writeError(w, http.StatusBadRequest, "禁止在 .env 中设置 ANTHROPIC_API_KEY（会干扰 Claude CLI 订阅计费并导致 bridge 拒绝启动）")
			return
		}
		act := strings.TrimSpace(u.Action)
		if act == "" {
			act = "set"
		}
		switch act {
		case "set":
			val := strings.TrimSpace(u.Value)
			if val == "" {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("设置 %s 时值不能为空（如需删除请选删除）", key))
				return
			}
			if strings.ContainsAny(val, "\r\n") {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("%s 的值不允许包含换行符", key))
				return
			}
			u.Key, u.Action, u.Value = key, act, val
		case "delete":
			u.Key, u.Action, u.Value = key, act, ""
		default:
			writeError(w, http.StatusBadRequest, fmt.Sprintf("不支持的操作 %q", act))
			return
		}
		if _, exists := opsMap[key]; !exists {
			order = append(order, key)
		}
		opsMap[key] = u
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	envPath := s.envPath()
	lines, _, _, err := readEnvLines(envPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取 .env 失败："+err.Error())
		return
	}

	handled := make(map[string]bool)
	outLines := make([]string, 0, len(lines)+len(order))
	for _, l := range lines {
		if !l.isKV {
			outLines = append(outLines, l.raw)
			continue
		}
		if u, ok := opsMap[l.key]; ok {
			if handled[l.key] {
				// 折叠重复键
				continue
			}
			handled[l.key] = true
			if u.Action == "delete" {
				continue
			}
			outLines = append(outLines, formatEnvKV(u.Key, u.Value))
			continue
		}
		outLines = append(outLines, l.raw)
	}
	for _, k := range order {
		if handled[k] {
			continue
		}
		u := opsMap[k]
		if u.Action == "set" {
			outLines = append(outLines, formatEnvKV(u.Key, u.Value))
		}
	}

	content := strings.Join(outLines, "\n")
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if err := writePreservingInode(envPath, []byte(content), 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, "写入 .env 失败："+err.Error())
		return
	}
	// 用真实 config.LoadEnv 验证可读性与 0600 权限
	if _, err := config.LoadEnv(envPath); err != nil {
		writeError(w, http.StatusInternalServerError, "写入后校验 .env 失败："+err.Error())
		return
	}
	s.log.Info("已更新 .env 凭证", "keys", order)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"updated_keys":   order,
		"restart_needed": s.isRestartNeeded(),
	})
}

func formatEnvKV(k, v string) string {
	// 若包含空格或 # 则加双引号；config.LoadEnv 会自动去除外层引号
	if strings.ContainsAny(v, " \t#") {
		escaped := strings.ReplaceAll(v, `"`, `\"`)
		return fmt.Sprintf(`%s="%s"`, k, escaped)
	}
	return k + "=" + v
}
