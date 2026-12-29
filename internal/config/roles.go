package config

import (
	"fmt"
	"regexp"
	"strings"
)

type RoleTarget struct {
	Provider string `toml:"provider" json:"provider"`
	Model    string `toml:"model" json:"model"`
}

type BrainRolesConfig struct {
	Chat              RoleTarget `toml:"chat" json:"chat"`
	ChatLow           RoleTarget `toml:"chat_low" json:"chat_low"`
	ChatCheck         RoleTarget `toml:"chat_check" json:"chat_check"`
	Healthcheck       RoleTarget `toml:"healthcheck" json:"healthcheck"`
	Digest            RoleTarget `toml:"digest" json:"digest"`
	Summary           RoleTarget `toml:"summary" json:"summary"`
	Reflection        RoleTarget `toml:"reflection" json:"reflection"`
	ReflectionCompact RoleTarget `toml:"reflection_compact" json:"reflection_compact"`
	FreeTime          RoleTarget `toml:"free_time" json:"free_time"`
	MediaAnalysis     RoleTarget `toml:"media_analysis" json:"media_analysis"`
}

func (r BrainRolesConfig) IsExplicit() bool { return r != (BrainRolesConfig{}) }

type LegacyRuntimeOverride struct {
	Provider     string `json:"provider"`
	ModelChat    string `json:"model_chat"`
	ModelChatLow string `json:"model_chat_low"`
	ModelDigest  string `json:"model_digest"`
	ModelCheck   string `json:"model_check"`
}

type ResolvedRole struct {
	ProviderRev   int64    `json:"provider_rev,omitempty"`
	Role          string   `json:"role"`
	Provider      string   `json:"provider"`
	Model         string   `json:"model"`
	Source        string   `json:"source"`
	InheritedFrom string   `json:"inherited_from"`
	Warnings      []string `json:"warnings"`
}

type ResolvedRoles map[string]ResolvedRole

func RoleNames() []string {
	return []string{"chat", "chat_low", "chat_check", "healthcheck", "digest", "summary", "reflection", "reflection_compact", "free_time", "media_analysis"}
}

func (c Config) legacyRoles(runtime *LegacyRuntimeOverride) (BrainRolesConfig, error) {
	p, ok := c.BrainProfileFor(c.Brain.Provider)
	if runtime != nil {
		p.Provider, p.ModelChat, p.ModelChatLow = runtime.Provider, runtime.ModelChat, runtime.ModelChatLow
		p.ModelCheck, p.ModelDigest = runtime.ModelCheck, runtime.ModelDigest
		if prof, found := c.BrainProfileFor(p.Provider); found {
			p.Provider = prof.Provider
		}
	} else if !ok {
		return BrainRolesConfig{}, fmt.Errorf("brain.provider 不支持 %q", c.Brain.Provider)
	}
	chat := RoleTarget{p.Provider, p.ModelChat}
	low := RoleTarget{p.Provider, p.ModelChatLow}
	check := RoleTarget{p.Provider, p.ModelCheck}
	if check.Model == "" {
		check = chat
	}
	digest := RoleTarget{p.Provider, p.ModelDigest}
	if name := c.Brain.DigestProvider; name != "" {
		d, found := c.BrainProfileFor(name)
		if !found {
			return BrainRolesConfig{}, fmt.Errorf("brain.digest_provider 不支持 %q", name)
		}
		if d.Provider != p.Provider {
			digest = RoleTarget{d.Provider, d.ModelDigest}
			if digest.Model == "" {
				digest.Model = d.ModelChat
			}
		}
	}
	if c.Brain.DigestModel != "" {
		digest.Model = c.Brain.DigestModel
	}
	// 旧巡群和聊天共用动态选模，静态视图展示常规档。压缩复盘沿用低档。
	return BrainRolesConfig{Chat: chat, ChatLow: low, ChatCheck: chat, Healthcheck: check, Digest: digest}, nil
}

func validModelID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id && !strings.ContainsAny(id, "\r\n\x00")
}

var roleKeyEnv = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

// ResolveRoles 只在配置解析时继承。即使连接已被删除，也返回完整投影供编辑器定位引用。
func (c Config) ResolveRoles(legacy *LegacyRuntimeOverride) (ResolvedRoles, error) {
	r := c.Brain.Roles
	explicit := r.IsExplicit()
	source := "explicit"
	if !explicit {
		var err error
		r, err = c.legacyRoles(legacy)
		if err != nil {
			return nil, err
		}
		source = "legacy"
		if legacy != nil {
			source = "brain_runtime"
		}
	}
	compact := "chat_low"
	if r.Reflection != (RoleTarget{}) {
		compact = "reflection"
	}
	out := make(ResolvedRoles)
	var problems []string
	for _, entry := range []struct {
		name, parent string
		target       RoleTarget
	}{
		{"chat", "", r.Chat}, {"chat_low", "chat", r.ChatLow},
		{"chat_check", "chat_low", r.ChatCheck}, {"healthcheck", "chat", r.Healthcheck},
		{"digest", "chat", r.Digest}, {"summary", "digest", r.Summary},
		{"reflection", "chat", r.Reflection}, {"reflection_compact", compact, r.ReflectionCompact},
		{"free_time", "chat", r.FreeTime}, {"media_analysis", "", r.MediaAnalysis},
	} {
		t := entry.target
		v := ResolvedRole{Role: entry.name, Source: source, Warnings: []string{}}
		if entry.name == "media_analysis" && t == (RoleTarget{}) {
			v.Source = "disabled"
			out[entry.name] = v
			continue
		}
		if t == (RoleTarget{}) && entry.parent != "" {
			parent := out[entry.parent]
			t = RoleTarget{parent.Provider, parent.Model}
			v.InheritedFrom, v.Source = entry.parent, "inherited"
		} else if explicit {
			key := "brain.roles." + entry.name
			prof, ok := c.BrainProfileFor(t.Provider)
			switch {
			case strings.TrimSpace(t.Provider) == "" || !validModelID(t.Model):
				problems = append(problems, key+" 必须完整填写 provider 和 model")
			case !ok:
				problems = append(problems, key+" 引用不存在的连接 "+t.Provider)
			case !prof.AllowProd:
				problems = append(problems, key+" 的连接 "+t.Provider+" 未开启 allow_prod")
			case strings.HasPrefix(t.Provider, "api:"):
				ac := c.Brain.API[strings.TrimPrefix(t.Provider, "api:")]
				if !roleKeyEnv.MatchString(ac.APIKeyEnv) {
					problems = append(problems, key+" 需要有效的 api_key_env")
				}
			}
			if ok && t.Provider != "" {
				t.Provider = prof.Provider
			}
		}
		if !explicit && entry.name == "chat_check" {
			v.Source, v.InheritedFrom = "legacy_chat", "chat"
		}
		if !explicit && entry.name == "digest" && (c.Brain.DigestModel != "" || t.Provider != r.Chat.Provider) {
			v.Source = "legacy"
		}
		v.Provider, v.Model = t.Provider, t.Model
		if entry.name == "media_analysis" && !SupportsVideoAnalysis(c, t.Provider) {
			v.Warnings = append(v.Warnings, "该驱动暂不支持原生视频解析，建议改绑 Gemini 原生 API 或 Antigravity")
		}
		if entry.name == "digest" && t.Provider == "antigravity" {
			v.Warnings = append(v.Warnings, "该驱动不支持硬输出上限，不能运行同步概要，同步积压概要将被跳过，建议改绑 API 驱动")
		}
		out[entry.name] = v
	}
	if len(problems) > 0 {
		return out, fmt.Errorf("%s", strings.Join(problems, "；"))
	}
	return out, nil
}

func SupportsVideoAnalysis(c Config, provider string) bool {
	name, api := strings.CutPrefix(provider, "api:")
	return provider == "antigravity" || api && name != "" && c.Brain.API[name].Dialect == "gemini-native"
}

func (r ResolvedRole) Disabled() bool { return r.Provider == "" || r.Source == "disabled" }

func (c Config) CheckProviderReferences(provider string) []string {
	if provider == "agy" {
		provider = "antigravity"
	}
	roles, _ := c.ResolveRoles(nil)
	var refs []string
	for _, name := range RoleNames() {
		if !roles[name].Disabled() && roles[name].Provider == provider {
			refs = append(refs, name)
		}
	}
	return refs
}

type RolesMigrationPreview struct {
	Runtime   ResolvedRoles          `json:"runtime"`
	Disk      ResolvedRoles          `json:"disk"`
	Suggested BrainRolesConfig       `json:"suggested"`
	Resolved  ResolvedRoles          `json:"resolved_roles"`
	Notes     []string               `json:"notes"`
	Override  *LegacyRuntimeOverride `json:"override,omitempty"`
}

func (c Config) BuildRolesMigrationPreview(legacy *LegacyRuntimeOverride) RolesMigrationPreview {
	c.Brain.Roles = BrainRolesConfig{}
	p := RolesMigrationPreview{Override: legacy, Notes: []string{
		"旧 model_check 用于 healthcheck（/check）。旧巡群 chat_check 随聊天选模，建议显式绑定常规聊天档，避免默认继承低档。",
	}}
	p.Disk, _ = c.ResolveRoles(nil)
	p.Runtime, _ = c.ResolveRoles(legacy)
	if legacy == nil {
		p.Notes = append(p.Notes, "未取得运行行，按磁盘值预览。")
	}
	for _, key := range RoleNames() {
		a, b := p.Disk[key], p.Runtime[key]
		if a.Disabled() && b.Disabled() {
			continue
		}
		if a.Provider != b.Provider || a.Model != b.Model {
			p.Notes = append(p.Notes, fmt.Sprintf("%s 磁盘 %s/%s → 运行 %s/%s", key, a.Provider, a.Model, b.Provider, b.Model))
		}
	}
	p.Suggested, _ = c.legacyRoles(legacy)
	if p.Suggested.ChatLow.Model == "" {
		p.Suggested.ChatLow = RoleTarget{}
	}
	if p.Suggested.Digest.Model == "" {
		p.Suggested.Digest = RoleTarget{}
	}
	c.Brain.Roles = p.Suggested
	var err error
	p.Resolved, err = c.ResolveRoles(nil)
	for _, key := range RoleNames() {
		a, b := p.Runtime[key], p.Resolved[key]
		if a.Disabled() && b.Disabled() {
			continue
		}
		if a.Provider != b.Provider || a.Model != b.Model {
			p.Notes = append(p.Notes, fmt.Sprintf("%s 迁移后将使用 %s/%s", key, b.Provider, b.Model))
		}
	}
	if err != nil {
		p.Notes = append(p.Notes, err.Error())
	}
	return p
}
