// Package config 读取非敏感配置（config.toml）和凭证（.env），并在启动时校验（00 §10）。
// 凭证的值永远不打印：Secret 的 String 只说明“有没有”。
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/kissnab/claude_bridge/internal/core"
)

// ClaudeBrainConfig 是 Claude Code 驱动的配置。
type ClaudeBrainConfig struct {
	Models       []string `toml:"models" json:"models"`
	Bin          string `toml:"bin" json:"bin"`
	AllowProd    *bool  `toml:"allow_prod" json:"allow_prod,omitempty"`
	ModelChat    string `toml:"model_chat" json:"model_chat"`
	ModelChatLow string `toml:"model_chat_low" json:"model_chat_low"`
	ModelDigest  string `toml:"model_digest" json:"model_digest"`
	ModelCheck   string `toml:"model_check" json:"model_check"`
}

// AntigravityBrainConfig 是 Antigravity 驱动的配置。
type AntigravityBrainConfig struct {
	Models         []string `toml:"models" json:"models"`
	Bin            string `toml:"bin" json:"bin"`
	AllowProd      *bool  `toml:"allow_prod" json:"allow_prod,omitempty"`
	AuthMode       string `toml:"auth_mode" json:"auth_mode"`
	ModelChat      string `toml:"model_chat" json:"model_chat"`
	ModelChatLow   string `toml:"model_chat_low" json:"model_chat_low"`
	ModelDigest    string `toml:"model_digest" json:"model_digest"`
	ModelCheck     string `toml:"model_check" json:"model_check"`
	ProbeURL       string `toml:"probe_url" json:"probe_url"`
	SupportsVision *bool  `toml:"supports_vision" json:"supports_vision,omitempty"`
}

// MaxOutputTokensCap 与 usage.DefaultConfig().OutCap（4000）对齐，防止单次请求上限突破账本预留。
const MaxOutputTokensCap = 4000

// APICompatConfig 是 OpenAI 兼容 API 端点的细粒度兼容覆盖项。
type APICompatConfig struct {
	MaxTokensField        string         `toml:"max_tokens_field" json:"max_tokens_field"`               // "" | "max_tokens" | "max_completion_tokens"
	SystemRole            string         `toml:"system_role" json:"system_role"`                         // "" | "system" | "developer"
	StreamIncludeUsage    *bool          `toml:"stream_include_usage" json:"stream_include_usage,omitempty"` // nil 表示按方言默认（true）
	ReasoningEffort       string         `toml:"reasoning_effort" json:"reasoning_effort"`               // 空值省略，none 显式关闭推理
	StripReasoningContent *bool          `toml:"strip_reasoning_content" json:"strip_reasoning_content,omitempty"` // nil 表示按默认（true）
	SupportsVision        *bool          `toml:"supports_vision" json:"supports_vision,omitempty"`                 // nil 表示按实际模型默认判定（10 §7.1）
	ExtraBody             map[string]any `toml:"extra_body" json:"extra_body,omitempty"`                           // 禁止包含受保护顶层字段
}

// APIGeminiConfig 是 dialect="gemini-native" 时的原生 Gemini REST API 专属配置。
type APIGeminiConfig struct {
	SafetySettings  map[string]string `toml:"safety_settings" json:"safety_settings,omitempty"`   // HARM_CATEGORY_* -> OFF | BLOCK_NONE | BLOCK_ONLY_HIGH | BLOCK_MEDIUM_AND_ABOVE | BLOCK_LOW_AND_ABOVE
	MediaResolution string            `toml:"media_resolution" json:"media_resolution,omitempty"` // "" | MEDIA_RESOLUTION_LOW | MEDIA_RESOLUTION_MEDIUM | MEDIA_RESOLUTION_HIGH
	StopSequences   []string          `toml:"stop_sequences" json:"stop_sequences,omitempty"`     // 最多 5 条停止词
	ThinkingBudget  *int              `toml:"thinking_budget" json:"thinking_budget,omitempty"`   // nil=按默认; -1=动态; 0=关闭; >0=token 预算
	IncludeThoughts *bool             `toml:"include_thoughts" json:"include_thoughts,omitempty"` // 是否返回思考摘要（仍剥离不发 QQ）
}

// APIBrainConfig 是一个命名 HTTP/SSE API 端点的配置（[brain.api.<name>]）。
type APIBrainConfig struct {
	Models          []string `toml:"models" json:"models"`
	Dialect         string            `toml:"dialect" json:"dialect"`                     // openai | deepseek | gemini | gemini-native | qwen | openrouter | custom
	BaseURL         string            `toml:"base_url" json:"base_url"`                   // 如 https://api.deepseek.com/v1
	ProbeURL        string            `toml:"probe_url" json:"probe_url"`                 // 可选：CheckHealth 探测地址，为空时用 base_url
	APIKeyEnv       string            `toml:"api_key_env" json:"api_key_env"`             // 从 .env 读取的环境变量名
	AllowProd       *bool             `toml:"allow_prod" json:"allow_prod,omitempty"`     // 是否允许用于正式聊天/概要
	Proxy           string            `toml:"proxy" json:"proxy"`                         // "" | "direct" | "inherit" | "http://..." | "https://..." | "socks5://..." | "socks5h://..."
	MaxOutputTokens int               `toml:"max_output_tokens" json:"max_output_tokens"` // 0 表示采用账本上限 4000；非零须 <= 4000
	ModelChat       string            `toml:"model_chat" json:"model_chat"`
	ModelChatLow    string            `toml:"model_chat_low" json:"model_chat_low"`
	ModelDigest     string            `toml:"model_digest" json:"model_digest"`
	ModelCheck      string            `toml:"model_check" json:"model_check"`
	ExtraHeaders    map[string]string `toml:"extra_headers" json:"extra_headers,omitempty"`
	Compat          APICompatConfig   `toml:"compat" json:"compat"`
	Gemini          APIGeminiConfig   `toml:"gemini" json:"gemini"`
}

// ProtectedExtraBodyKeys 是 compat.extra_body 严禁覆盖的顶层请求字段（API-04 / R3）。
var ProtectedExtraBodyKeys = map[string]bool{
	"model":                 true,
	"messages":              true,
	"tools":                 true,
	"stream":                true,
	"stream_options":        true,
	"max_tokens":            true,
	"max_completion_tokens": true,
	"n":                     true,
	"contents":              true,
	"systeminstruction":     true,
	"system_instruction":    true,
	"generationconfig":      true,
	"generation_config":     true,
	"candidatecount":        true,
	"candidate_count":       true,
	"maxoutputtokens":       true,
	"max_output_tokens":     true,
}

// AllowedGeminiSafetyCategories 是原生 Gemini REST API 支持的安全过滤类别。
var AllowedGeminiSafetyCategories = map[string]bool{
	"HARM_CATEGORY_HARASSMENT":        true,
	"HARM_CATEGORY_HATE_SPEECH":       true,
	"HARM_CATEGORY_SEXUALLY_EXPLICIT": true,
	"HARM_CATEGORY_DANGEROUS_CONTENT": true,
	"HARM_CATEGORY_CIVIC_INTEGRITY":   true,
}

// AllowedGeminiSafetyThresholds 是原生 Gemini REST API 支持的安全过滤阈值。
var AllowedGeminiSafetyThresholds = map[string]bool{
	"OFF":                              true,
	"BLOCK_NONE":                       true,
	"BLOCK_ONLY_HIGH":                  true,
	"BLOCK_MEDIUM_AND_ABOVE":           true,
	"BLOCK_LOW_AND_ABOVE":              true,
	"HARM_BLOCK_THRESHOLD_UNSPECIFIED": true,
}

var apiNameRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// APINames 返回已配置的所有 API 端点名称（排序后稳定输出）。
func (c Config) APINames() []string {
	if len(c.Brain.API) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Brain.API))
	for k := range c.Brain.API {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// BrainProfile 是一个驱动解析后的默认模型与启用配置。
type BrainProfile struct {
	Provider     string
	Bin          string
	AllowProd    bool
	ModelChat    string
	ModelChatLow string
	ModelDigest  string
	ModelCheck   string
}

// BrainProfileFor 返回某个驱动解析后的生效配置（兼容顶层旧字段）。
func (c Config) BrainProfileFor(provider string) (BrainProfile, bool) {
	switch provider {
	case "", "claude":
		p := BrainProfile{
			Provider:     "claude",
			Bin:          c.Brain.Claude.Bin,
			AllowProd:    true,
			ModelChat:    c.Brain.Claude.ModelChat,
			ModelChatLow: c.Brain.Claude.ModelChatLow,
			ModelDigest:  c.Brain.Claude.ModelDigest,
			ModelCheck:   c.Brain.Claude.ModelCheck,
		}
		if c.Brain.Claude.AllowProd != nil {
			p.AllowProd = *c.Brain.Claude.AllowProd
		}
		if p.Bin == "" {
			p.Bin = c.Brain.ClaudeBin
		}
		if p.ModelChat == "" {
			p.ModelChat = c.Brain.ModelChat
		}
		if p.ModelChatLow == "" {
			p.ModelChatLow = c.Brain.ModelChatLow
		}
		if p.ModelDigest == "" {
			p.ModelDigest = "claude-haiku-5-5"
		}
		if p.ModelCheck == "" {
			p.ModelCheck = "claude-haiku-5-5"
		}
		return p, true
	case "antigravity", "agy":
		p := BrainProfile{
			Provider:     "antigravity",
			Bin:          c.Brain.Antigravity.Bin,
			AllowProd:    false,
			ModelChat:    c.Brain.Antigravity.ModelChat,
			ModelChatLow: c.Brain.Antigravity.ModelChatLow,
			ModelDigest:  c.Brain.Antigravity.ModelDigest,
			ModelCheck:   c.Brain.Antigravity.ModelCheck,
		}
		if c.Brain.Antigravity.AllowProd != nil {
			p.AllowProd = *c.Brain.Antigravity.AllowProd
		}
		return p, true
	default:
		if name, ok := strings.CutPrefix(provider, "api:"); ok && name != "" {
			ac, exists := c.Brain.API[name]
			if !exists {
				return BrainProfile{}, false
			}
			p := BrainProfile{
				Provider:     "api:" + name,
				AllowProd:    false,
				ModelChat:    ac.ModelChat,
				ModelChatLow: ac.ModelChatLow,
				ModelDigest:  ac.ModelDigest,
				ModelCheck:   ac.ModelCheck,
			}
			if ac.AllowProd != nil {
				p.AllowProd = *ac.AllowProd
			}
			if p.ModelChatLow == "" {
				p.ModelChatLow = p.ModelChat
			}
			if p.ModelDigest == "" {
				p.ModelDigest = p.ModelChat
			}
			if p.ModelCheck == "" {
				p.ModelCheck = p.ModelChat
			}
			return p, true
		}
		return BrainProfile{}, false
	}
}

// Duration 让 TOML 中可以写 "10s"、"5m"。
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.Duration.String()), nil }

func dur(d time.Duration) Duration { return Duration{d} }

// ReflectConfig 控制阶段摘要、每日复盘与阅读版导出。
type ReflectConfig struct {
	SummaryExtractMemories bool   `toml:"summary_extract_memories" json:"summary_extract_memories"`
	DailyBriefToMaintainer bool   `toml:"daily_brief_to_maintainer" json:"daily_brief_to_maintainer"`
	DailyBriefTime         string `toml:"daily_brief_time" json:"daily_brief_time"`
	Enabled                bool   `toml:"enabled" json:"enabled"`
	CutoffTime             string `toml:"cutoff_time" json:"cutoff_time"`
	MinEpisodeMsgs         int    `toml:"min_episode_msgs" json:"min_episode_msgs"`
	MaxEpisodesInCtx       int    `toml:"max_episodes_in_ctx" json:"max_episodes_in_ctx"`
	MaxSelfChars           int    `toml:"max_self_chars" json:"max_self_chars"`
	ExportDir              string `toml:"export_dir" json:"export_dir"`
}

type AutonomyConfig struct {
	Enabled                bool     `toml:"enabled" json:"enabled"`
	AttentionEnabled       bool     `toml:"attention_enabled" json:"attention_enabled"`
	PlansEnabled           bool     `toml:"plans_enabled" json:"plans_enabled"`
	FreeTimeEnabled        bool     `toml:"free_time_enabled" json:"free_time_enabled"`
	ActiveSendEnabled      bool     `toml:"active_send_enabled" json:"active_send_enabled"`
	ApprovalEnabled        bool     `toml:"approval_enabled" json:"approval_enabled"`
	AttentionAllowChats    []string `toml:"attention_allow_chats" json:"attention_allow_chats"`
	PlanAllowChats         []string `toml:"plan_allow_chats" json:"plan_allow_chats"`
	ActiveSendAllowChats   []string `toml:"active_send_allow_chats" json:"active_send_allow_chats"`
	CheckMinInterval       Duration `toml:"check_min_interval" json:"check_min_interval"`
	CheckMaxInterval       Duration `toml:"check_max_interval" json:"check_max_interval"`
	CheckDefaultInterval   Duration `toml:"check_default_interval" json:"check_default_interval"`
	CheckPerChatDaily      int      `toml:"check_per_chat_daily" json:"check_per_chat_daily"`
	CheckGlobalDaily       int      `toml:"check_global_daily" json:"check_global_daily"`
	CheckSpeakCooldown     Duration `toml:"check_speak_cooldown" json:"check_speak_cooldown"`
	ActiveSendGlobalDaily  int      `toml:"active_send_global_daily" json:"active_send_global_daily"`
	ActiveSendPerChatDaily int      `toml:"active_send_per_chat_daily" json:"active_send_per_chat_daily"`
	PlanMaxActive          int      `toml:"plan_max_active" json:"plan_max_active"`
	PlanMaxPerChat         int      `toml:"plan_max_per_chat" json:"plan_max_per_chat"`
	PlanDailyGlobal        int      `toml:"plan_daily_global" json:"plan_daily_global"`
	PlanDailyPerChat       int      `toml:"plan_daily_per_chat" json:"plan_daily_per_chat"`
	PlanNoReplyLimit       int      `toml:"plan_no_reply_limit" json:"plan_no_reply_limit"`
	ApprovalExpireDays     int      `toml:"approval_expire_days" json:"approval_expire_days"`
}

type MemoryDisclosureConfig struct {
	FamiliarityHintsEnabled bool              `toml:"familiarity_hints_enabled" json:"familiarity_hints_enabled"`
	CrossChatSharedEnabled  bool              `toml:"cross_chat_shared_enabled" json:"cross_chat_shared_enabled"`
	AutoEvolveEnabled       bool              `toml:"auto_evolve_enabled" json:"auto_evolve_enabled"`
	EvolveMinDaysL2         int               `toml:"evolve_min_days_l2" json:"evolve_min_days_l2"`
	EvolveMinDaysL3         int               `toml:"evolve_min_days_l3" json:"evolve_min_days_l3"`
	LockedPeople            []string          `toml:"locked_people" json:"locked_people"`
	PersonFamiliarity       map[string]string `toml:"person_familiarity" json:"person_familiarity"`
	ChatMaxLevel            map[string]string `toml:"chat_max_level" json:"chat_max_level"`
}

type ScheduleConfig struct {
	Enabled            bool     `toml:"enabled" json:"enabled"`
	QuietHours         string   `toml:"quiet_hours" json:"quiet_hours"`
	QuietAllowMentions bool     `toml:"quiet_allow_mentions" json:"quiet_allow_mentions"`
	FreeTimeSlots      []string `toml:"free_time_slots" json:"free_time_slots"`
}

// StickersConfig 控制表情包收藏与发送，整段支持热更新。
type StickersConfig struct {
	Enabled     bool  `toml:"enabled" json:"enabled"`
	MaxCount    int   `toml:"max_count" json:"max_count"`
	MaxBytes    int64 `toml:"max_bytes" json:"max_bytes"`
	MaxPerReply int   `toml:"max_per_reply" json:"max_per_reply"`
}

// Config 是 config.toml 的全部内容。
type Config struct {
	Stickers StickersConfig `toml:"stickers" json:"stickers"`
	MemoryDisclosure MemoryDisclosureConfig `toml:"memory_disclosure" json:"memory_disclosure"`
	Autonomy AutonomyConfig `toml:"autonomy" json:"autonomy"`
	Schedule ScheduleConfig `toml:"schedule" json:"schedule"`
	Usage struct {
		Limits map[string]int64 `toml:"limits" json:"limits"`
	} `toml:"usage" json:"usage"`
	Reflect ReflectConfig `toml:"reflect" json:"reflect"`
	Identity struct {
		SelfQQ       int64    `toml:"self_qq" json:"self_qq"`
		MaintainerQQ int64    `toml:"maintainer_qq" json:"maintainer_qq"`
		Names        []string `toml:"names" json:"names"` // 点名识别（01 §5.5）
		Timezone     string   `toml:"timezone" json:"timezone"`
	} `toml:"identity" json:"identity"`

	Paths struct {
		Data      string `toml:"data" json:"data"`
		Identity  string `toml:"identity" json:"identity"`   // 基础身份正文（04 §3）；文件不存在时不运行需要模型的唤醒
		Relations string `toml:"relations" json:"relations"` // 关系网目录（04 §4.5、12 §7.1）
	} `toml:"paths" json:"paths"`

	Brain struct {
		ChatCheckIsolatedChats []string `toml:"chat_check_isolated_chats" json:"chat_check_isolated_chats"`
		Roles       BrainRolesConfig `toml:"roles" json:"roles"`
		Provider       string `toml:"provider" json:"provider"`               // "claude" | "antigravity" | "api:<name>"
		DigestProvider string `toml:"digest_provider" json:"digest_provider"` // 可选：跨驱动独立指定积压概要执行方
		DigestModel    string `toml:"digest_model" json:"digest_model"`       // 可选：跨驱动独立指定积压概要模型
		ClaudeBin      string `toml:"claude_bin" json:"claude_bin"`
		ModelChat      string `toml:"model_chat" json:"model_chat"`         // P-25
		ModelChatLow   string `toml:"model_chat_low" json:"model_chat_low"` // Pro 使用率 0.6 起
		Slots          int    `toml:"slots" json:"slots"`

		Claude      ClaudeBrainConfig         `toml:"claude" json:"claude"`
		Antigravity AntigravityBrainConfig    `toml:"antigravity" json:"antigravity"`
		API         map[string]APIBrainConfig `toml:"api" json:"api"`
	} `toml:"brain" json:"brain"`

	Router struct {
		IgnoredSenders        []int64 `toml:"ignored_senders" json:"ignored_senders"` // 不触发唤醒的发送者，例如其他机器人（02 §3.3）
		GroupLimit10m         int     `toml:"group_limit_10m" json:"group_limit_10m"`
		GroupLimit1h          int     `toml:"group_limit_1h" json:"group_limit_1h"`
		PrivateLimit10m       int     `toml:"private_limit_10m" json:"private_limit_10m"`
		PrivateLimit1h        int     `toml:"private_limit_1h" json:"private_limit_1h"`
		FollowupDailyPerGroup int     `toml:"followup_daily_per_group" json:"followup_daily_per_group"`
		FollowupDailyTotal    int     `toml:"followup_daily_total" json:"followup_daily_total"`
		FollowupChainMax      int     `toml:"followup_chain_max" json:"followup_chain_max"`
		FollowupSilentClose   int     `toml:"followup_silent_close" json:"followup_silent_close"`
	} `toml:"router" json:"router"`

	OneBot struct {
		URL                 string   `toml:"url" json:"url"`
		ActionTimeout       Duration `toml:"action_timeout" json:"action_timeout"`
		HeartbeatMisses     int      `toml:"heartbeat_misses" json:"heartbeat_misses"`
		ReconnectMin        Duration `toml:"reconnect_min" json:"reconnect_min"`
		ReconnectMax        Duration `toml:"reconnect_max" json:"reconnect_max"`
		ReconnectMaxOffline Duration `toml:"reconnect_max_offline" json:"reconnect_max_offline"`
		FrameLimitMB        int      `toml:"frame_limit_mb" json:"frame_limit_mb"`
		PreauthBuffer       int      `toml:"preauth_buffer" json:"preauth_buffer"`
		DownAlertAfter      Duration `toml:"down_alert_after" json:"down_alert_after"`
	} `toml:"onebot" json:"onebot"`

	Ingest struct {
		TextMax         int `toml:"text_max" json:"text_max"`
		TextKeepHead    int `toml:"text_keep_head" json:"text_keep_head"`
		TextKeepTail    int `toml:"text_keep_tail" json:"text_keep_tail"`
		SegmentsMax     int `toml:"segments_max" json:"segments_max"`
		ImagesMax       int `toml:"images_max" json:"images_max"`
		ForwardNodesMax int `toml:"forward_nodes_max" json:"forward_nodes_max"`
	} `toml:"ingest" json:"ingest"`

	Backfill struct {
		Page        int      `toml:"page" json:"page"`
		Overlap     int      `toml:"overlap" json:"overlap"`
		MaxMessages int      `toml:"max_messages" json:"max_messages"`
		MaxAge      Duration `toml:"max_age" json:"max_age"`
		ResyncDelay Duration `toml:"resync_delay" json:"resync_delay"`
	} `toml:"backfill" json:"backfill"`

	Send struct {
		MinGap           Duration `toml:"min_gap" json:"min_gap"`
		PerMinuteChat    int      `toml:"per_minute_chat" json:"per_minute_chat"`
		PerMinuteGlobal  int      `toml:"per_minute_global" json:"per_minute_global"`
		ExpireSystem     Duration `toml:"expire_system" json:"expire_system"`
		LateResponseWait Duration `toml:"late_response_wait" json:"late_response_wait"`
		SuspectLead      Duration `toml:"suspect_lead" json:"suspect_lead"`
		FontRegular      string   `toml:"font_regular" json:"font_regular"` // 文转图的字体（06 §4.2）；缺失时长内容用合并转发
		FontBold         string   `toml:"font_bold" json:"font_bold"`
	} `toml:"send" json:"send"`

	Search struct {
		FetchEnabled    bool     `toml:"fetch_enabled" json:"fetch_enabled"`
		FetchDailyLimit int      `toml:"fetch_daily_limit" json:"fetch_daily_limit"`
		FetchTimeout    Duration `toml:"fetch_timeout" json:"fetch_timeout"`
		FetchProxy      string   `toml:"fetch_proxy" json:"fetch_proxy"`

		URL        string   `toml:"url" json:"url"`                 // open-webSearch 的地址；为空时不提供 web_search（05 §7.5）
		Engines    []string `toml:"engines" json:"engines"`         // 按顺序选第一个可用的
		DailyLimit int      `toml:"daily_limit" json:"daily_limit"` // 全天合计访问后台的次数
	} `toml:"search" json:"search"`

	Ops struct {
		StatusInterval Duration `toml:"status_interval" json:"status_interval"`
		ReplyMax       int      `toml:"reply_max" json:"reply_max"`
		ConfirmTTL     Duration `toml:"confirm_ttl" json:"confirm_ttl"`
	} `toml:"ops" json:"ops"`

	Media struct {
		Keep        Duration `toml:"keep" json:"keep"`
		MaxDiskMB   int      `toml:"max_disk_mb" json:"max_disk_mb"`
		MaxEdge     int      `toml:"max_edge" json:"max_edge"`
		JPEGQuality int      `toml:"jpeg_quality" json:"jpeg_quality"`
	} `toml:"media" json:"media"`

	Embedding EmbeddingConfig `toml:"embedding" json:"embedding"`
}

// EmbeddingConfig 是本地/内网 OpenAI 兼容 embedding 服务配置（07 §4.2 / P-18 / T-65）。
type EmbeddingConfig struct {
	Enabled                  bool     `toml:"enabled" json:"enabled"`
	BaseURL                  string   `toml:"base_url" json:"base_url"`
	AllowRemote              bool     `toml:"allow_remote" json:"allow_remote"`
	APIKeyEnv                string   `toml:"api_key_env" json:"api_key_env"`
	Model                    string   `toml:"model" json:"model"`
	Timeout                  Duration `toml:"timeout" json:"timeout"`
	FTSThreshold             float64  `toml:"fts_threshold" json:"fts_threshold"`
	VecThreshold             float64  `toml:"vec_threshold" json:"vec_threshold"`
	SpeakerTopicFTSThreshold float64  `toml:"speaker_topic_fts_threshold" json:"speaker_topic_fts_threshold"`
	SpeakerTopicVecThreshold float64  `toml:"speaker_topic_vec_threshold" json:"speaker_topic_vec_threshold"`
	BatchSize                int      `toml:"batch_size" json:"batch_size"`
}

// Defaults 返回所有初始值。config.toml 中没写的项保持这些值。
func Defaults() Config {
	var c Config
	c.Brain.ChatCheckIsolatedChats = []string{}
	c.MemoryDisclosure = c.MemoryDisclosure.WithEvolutionDefaults()
	c.MemoryDisclosure.PersonFamiliarity = map[string]string{}
	c.MemoryDisclosure.ChatMaxLevel = map[string]string{}
	c.Autonomy.AttentionAllowChats = []string{}
	c.Autonomy.PlanAllowChats = []string{}
	c.Autonomy.ActiveSendAllowChats = []string{}
	c.Autonomy.CheckMinInterval = dur(15 * time.Minute)
	c.Autonomy.CheckMaxInterval = dur(6 * time.Hour)
	c.Autonomy.CheckDefaultInterval = dur(60 * time.Minute)
	c.Autonomy.CheckPerChatDaily = 12
	c.Autonomy.CheckGlobalDaily = 40
	c.Autonomy.CheckSpeakCooldown = dur(30 * time.Minute)
	c.Autonomy.ActiveSendGlobalDaily = 8
	c.Autonomy.ActiveSendPerChatDaily = 3
	c.Autonomy.PlanMaxActive = 30
	c.Autonomy.PlanMaxPerChat = 5
	c.Autonomy.PlanDailyGlobal = 6
	c.Autonomy.PlanDailyPerChat = 2
	c.Autonomy.PlanNoReplyLimit = 2
	c.Autonomy.ApprovalExpireDays = 7
	c.Schedule.QuietHours = "23:30-07:30"
	c.Schedule.FreeTimeSlots = []string{"10:30", "16:30", "21:30"}
	c.Usage.Limits = map[string]int64{"plan": 250_000, "check": 1_000_000, "check_floor": 150_000, "free_time": 200_000}
	c.Identity.Names = []string{"c小姐", "c 小姐", "C小姐", "C 小姐"}
	c.Identity.Timezone = "Asia/Shanghai"
	c.Paths.Data = "data"
	c.Paths.Identity = "identity/base.md"
	c.Paths.Relations = "relations"
	c.Brain.Provider = "claude"
	c.Brain.ClaudeBin = "claude"
	c.Brain.ModelChat = "claude-opus-5-5"
	c.Brain.ModelChatLow = "claude-sonnet-5-5"
	c.Brain.Slots = 2
	c.Brain.Claude.ModelDigest = "claude-haiku-5-5"
	c.Brain.Claude.ModelCheck = "claude-haiku-5-5"
	c.Brain.Antigravity.Bin = "agy"
	c.Brain.Antigravity.AuthMode = "oauth"
	c.Brain.Antigravity.ModelChat = "gemini-4-neon-low"
	c.Brain.Antigravity.ModelChatLow = "gemini-4-hydrogen-low"
	c.Brain.Antigravity.ModelDigest = "gemini-4-hydrogen-low"
	c.Brain.Antigravity.ModelCheck = "gemini-4-hydrogen-low"
	c.Router.GroupLimit10m = 15
	c.Router.GroupLimit1h = 40
	c.Router.PrivateLimit10m = 20
	c.Router.PrivateLimit1h = 60
	c.Router.FollowupDailyPerGroup = 150
	c.Router.FollowupDailyTotal = 500
	c.Router.FollowupChainMax = 20
	c.Router.FollowupSilentClose = 3
	c.OneBot.URL = "ws://napcat:3001"
	c.OneBot.ActionTimeout = dur(10 * time.Second)
	c.OneBot.HeartbeatMisses = 3
	c.OneBot.ReconnectMin = dur(time.Second)
	c.OneBot.ReconnectMax = dur(60 * time.Second)
	c.OneBot.ReconnectMaxOffline = dur(10 * time.Minute)
	c.OneBot.FrameLimitMB = 4
	c.OneBot.PreauthBuffer = 1000
	c.OneBot.DownAlertAfter = dur(5 * time.Minute)
	c.Ingest.TextMax = 5000
	c.Ingest.TextKeepHead = 4000
	c.Ingest.TextKeepTail = 500
	c.Ingest.SegmentsMax = 100
	c.Ingest.ImagesMax = 4
	c.Ingest.ForwardNodesMax = 100
	c.Backfill.Page = 50
	c.Backfill.Overlap = 20
	c.Backfill.MaxMessages = 300
	c.Backfill.MaxAge = dur(24 * time.Hour)
	c.Backfill.ResyncDelay = dur(time.Minute)
	c.Search.Engines = []string{"baidu", "sogou", "bing", "duckduckgo"}
	c.Search.DailyLimit = 100
	c.Search.FetchEnabled = true
	c.Search.FetchDailyLimit = 60
	c.Search.FetchTimeout = dur(15 * time.Second)
	c.Search.FetchProxy = "inherit"
	c.Send.MinGap = dur(time.Second)
	c.Send.FontRegular = "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"
	c.Send.FontBold = "/usr/share/fonts/opentype/noto/NotoSansCJK-Bold.ttc"
	c.Send.PerMinuteChat = 20
	c.Send.PerMinuteGlobal = 40
	c.Send.ExpireSystem = dur(5 * time.Minute)
	c.Send.LateResponseWait = dur(15 * time.Second)
	c.Send.SuspectLead = dur(2 * time.Second)
	c.Ops.StatusInterval = dur(30 * time.Second)
	c.Ops.ReplyMax = 500
	c.Ops.ConfirmTTL = dur(2 * time.Minute)
	c.Stickers = StickersConfig{MaxCount: 300, MaxBytes: 2 << 20, MaxPerReply: 1}
	c.Media.Keep = dur(720 * time.Hour)
	c.Media.MaxDiskMB = 1024
	c.Media.MaxEdge = 1024
	c.Media.JPEGQuality = 82
	c.Reflect = ReflectConfig{Enabled: true, CutoffTime: "04:00", MinEpisodeMsgs: 4, MaxEpisodesInCtx: 3, MaxSelfChars: 2000, ExportDir: "mind"}
	c.Embedding.Enabled = false
	c.Embedding.AllowRemote = false
	c.Embedding.Model = "bge-m3"
	c.Embedding.Timeout = dur(3 * time.Second)
	c.Embedding.FTSThreshold = 0.15
	c.Embedding.VecThreshold = 0.58
	c.Embedding.SpeakerTopicFTSThreshold = 0.22
	c.Embedding.SpeakerTopicVecThreshold = 0.62
	c.Embedding.BatchSize = 32
	return c
}

// Load 读取 config.toml，并在初始值之上覆盖。
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Defaults(), fmt.Errorf("读取配置 %s：%w", path, err)
	}
	// 单文件读取保留旧的有效开关语义。热发布的 Pair 需要磁盘原值，
	// 避免切换自主总开关时误报审批或简报配置发生了变化。
	c, err := decodeConfig(path, raw)
	if !c.Autonomy.Enabled {
		c.Autonomy.ApprovalEnabled, c.Reflect.DailyBriefToMaintainer = false, false
	}
	return c, err
}

func decodeConfig(path string, raw []byte) (Config, error) {
	c := Defaults()
	md, err := toml.Decode(string(raw), &c)
	if err != nil {
		return c, fmt.Errorf("读取配置 %s：%w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return c, fmt.Errorf("配置中有不认识的项：%v", und)
	}
	if !c.Autonomy.Enabled {
		a := &c.Autonomy
		a.AttentionEnabled, a.PlansEnabled, a.FreeTimeEnabled = false, false, false
		a.ActiveSendEnabled = false
	}
	c.MemoryDisclosure = c.MemoryDisclosure.WithEvolutionDefaults()
	c.Brain.ChatCheckIsolatedChats = c.IsolatedChats()
	return c, c.Validate()
}

// IsolatedChats 返回规范化副本，不修改已发布的配置。
func (c Config) IsolatedChats() []string {
	list := make([]string, 0, len(c.Brain.ChatCheckIsolatedChats))
	seen := make(map[string]bool)
	for _, key := range c.Brain.ChatCheckIsolatedChats {
		key = strings.TrimSpace(key)
		if strings.EqualFold(key, "none") {
			key = "none"
		}
		if key != "" && !seen[key] {
			list = append(list, key)
			seen[key] = true
		}
	}
	return list
}

func (d MemoryDisclosureConfig) WithEvolutionDefaults() MemoryDisclosureConfig {
	if d.EvolveMinDaysL2 == 0 {
		d.EvolveMinDaysL2 = 3
	}
	if d.EvolveMinDaysL3 == 0 {
		d.EvolveMinDaysL3 = 7
	}
	return d
}

// Validate 检查数值是否在合理范围（00 §10）。
func (c Config) Validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	d := c.MemoryDisclosure.WithEvolutionDefaults()
	if d.EvolveMinDaysL2 < 1 || d.EvolveMinDaysL2 > 90 {
		bad("memory_disclosure.evolve_min_days_l2 必须在 1 到 90 之间")
	}
	if d.EvolveMinDaysL3 < 2 || d.EvolveMinDaysL3 > 180 || d.EvolveMinDaysL3 < d.EvolveMinDaysL2 {
		bad("memory_disclosure.evolve_min_days_l3 必须在 2 到 180 之间且不小于 evolve_min_days_l2")
	}
	for _, key := range d.LockedPeople {
		if id, err := core.ParsePerson(core.PersonKey(key)); err != nil || string(core.QQPerson(id)) != key {
			bad("memory_disclosure.locked_people 人员键无效：%q", key)
		}
	}
	validLevel := func(l string) bool { return l == "L1" || l == "L2" || l == "L3" }
	for key, level := range c.MemoryDisclosure.PersonFamiliarity {
		if id, err := core.ParsePerson(core.PersonKey(key)); err != nil || string(core.QQPerson(id)) != key {
			bad("memory_disclosure.person_familiarity 人员键无效：%q", key)
		}
		if !validLevel(level) {
			bad("memory_disclosure.person_familiarity[%q] 必须为 L1、L2 或 L3", key)
		}
	}
	for key, level := range c.MemoryDisclosure.ChatMaxLevel {
		if typ, id, err := core.ParseChat(core.ChatKey(key)); err != nil || typ != core.ChatGroup || string(core.GroupChat(id)) != key {
			bad("memory_disclosure.chat_max_level 群聊键无效：%q", key)
		}
		if !validLevel(level) {
			bad("memory_disclosure.chat_max_level[%q] 必须为 L1、L2 或 L3", key)
		}
	}
	if n := c.Search.FetchDailyLimit; n < 1 || n > 500 {
		bad("search.fetch_daily_limit 必须在 1 到 500 之间")
	}
	if d := c.Search.FetchTimeout.Duration; d < 2*time.Second || d > time.Minute {
		bad("search.fetch_timeout 必须在 2s 到 60s 之间")
	}
	if err := ValidateProxyURL(c.Search.FetchProxy); err != nil {
		bad("search.fetch_proxy 非法：%v", err)
	}
	list := c.IsolatedChats()
	for _, key := range list {
		if key == "none" {
			if len(list) != 1 {
				bad("brain.chat_check_isolated_chats 中 none 不能与群聊键混用")
			}
		} else if typ, _, err := core.ParseChat(core.ChatKey(key)); err != nil || typ != core.ChatGroup {
			bad("brain.chat_check_isolated_chats 仅接受群聊键 qq:g:群号，收到 %q", key)
		}
	}
	a := c.Autonomy
	for _, d := range []time.Duration{a.CheckMinInterval.Duration, a.CheckDefaultInterval.Duration, a.CheckMaxInterval.Duration} {
		if d < time.Minute || d%time.Minute != 0 {
			bad("autonomy 查看间隔必须为至少一分钟的整分钟数")
			break
		}
	}
	if a.PlanMaxActive < 0 || a.PlanMaxPerChat < 0 || a.PlanDailyGlobal < 0 || a.PlanDailyPerChat < 0 || a.PlanNoReplyLimit < 0 {
		bad("autonomy 计划数量、每日额度和无人回复上限不能为负")
	}
	if a.CheckGlobalDaily < 0 || a.CheckPerChatDaily < 0 || a.ActiveSendGlobalDaily < 0 || a.ActiveSendPerChatDaily < 0 || a.CheckSpeakCooldown.Duration < 0 {
		bad("autonomy 查看和主动发送次数上限、冷却时间不能为负")
	}
	if a.CheckMinInterval.Duration > a.CheckDefaultInterval.Duration || a.CheckDefaultInterval.Duration > a.CheckMaxInterval.Duration {
		bad("autonomy 要求 0 < check_min_interval <= check_default_interval <= check_max_interval")
	}
	for _, chats := range [][]string{a.AttentionAllowChats, a.PlanAllowChats, a.ActiveSendAllowChats} {
		for _, chat := range chats {
			if _, _, err := core.ParseChat(core.ChatKey(chat)); err != nil {
				bad("autonomy 白名单无效：%v", err)
			}
		}
	}
	validTime := func(s string) bool {
		_, err := time.Parse("15:04", s)
		return len(s) == 5 && err == nil
	}
	start, end, ok := strings.Cut(c.Schedule.QuietHours, "-")
	if !ok || !validTime(start) || !validTime(end) || start == end {
		bad("schedule.quiet_hours 需要不同的起止时间 HH:MM-HH:MM")
	}
	for _, slot := range c.Schedule.FreeTimeSlots {
		if !validTime(slot) {
			bad("schedule.free_time_slots 无效：%q", slot)
		}
	}
	if t := strings.TrimSpace(c.Reflect.DailyBriefTime); t != "" && !validTime(t) {
		bad("reflect.daily_brief_time 无效：%q（需要 HH:MM 或留空）", c.Reflect.DailyBriefTime)
	}
	for scope, limit := range c.Usage.Limits {
		switch scope {
		case "plan", "check", "check_floor", "free_time", "private", "mention", "follow_up", "reflection", "maintenance", "digest", "replay", "total", "media_analysis":
			if limit < 0 {
				bad("usage.limits.%s 不能为负数", scope)
			}
		default:
			bad("usage.limits 未知范围 %q", scope)
		}
	}
	// 按默认权重，新会话零输入最低预留 2×20000 + 4000 + 7500。
	if total, ok := c.Usage.Limits["total"]; ok && a.Enabled && total-total/5 < 55_500 {
		bad("usage.limits.total 扣除直接聊天保护额后不足以启动新会话")
	}
	if c.Identity.SelfQQ <= 0 {
		bad("identity.self_qq 未填写")
	}
	if c.Identity.MaintainerQQ <= 0 {
		bad("identity.maintainer_qq 未填写")
	}
	if c.Identity.SelfQQ == c.Identity.MaintainerQQ && c.Identity.SelfQQ > 0 {
		bad("identity.self_qq 和 maintainer_qq 不能相同")
	}
	if c.Identity.Timezone != "Asia/Shanghai" {
		bad("identity.timezone 必须是 Asia/Shanghai（00 §3.4）")
	}
	if !strings.HasPrefix(c.OneBot.URL, "ws://") && !strings.HasPrefix(c.OneBot.URL, "wss://") {
		bad("onebot.url 必须是 ws:// 或 wss://")
	}
	pos := map[string]int{
		"onebot.heartbeat_misses": c.OneBot.HeartbeatMisses, "onebot.frame_limit_mb": c.OneBot.FrameLimitMB,
		"onebot.preauth_buffer": c.OneBot.PreauthBuffer, "ingest.text_max": c.Ingest.TextMax,
		"ingest.segments_max": c.Ingest.SegmentsMax, "ingest.images_max": c.Ingest.ImagesMax,
		"ingest.forward_nodes_max": c.Ingest.ForwardNodesMax, "backfill.page": c.Backfill.Page,
		"backfill.max_messages": c.Backfill.MaxMessages, "send.per_minute_chat": c.Send.PerMinuteChat,
		"send.per_minute_global": c.Send.PerMinuteGlobal, "ops.reply_max": c.Ops.ReplyMax,
	}
	for k, v := range pos {
		if v <= 0 {
			bad("%s 必须大于 0", k)
		}
	}
	if c.Ingest.TextKeepHead+c.Ingest.TextKeepTail >= c.Ingest.TextMax {
		bad("ingest.text_keep_head + text_keep_tail 必须小于 text_max")
	}
	if c.Backfill.Overlap < 0 || c.Backfill.Overlap > c.Backfill.MaxMessages {
		bad("backfill.overlap 超出范围")
	}
	if c.OneBot.ReconnectMin.Duration <= 0 || c.OneBot.ReconnectMax.Duration < c.OneBot.ReconnectMin.Duration {
		bad("onebot.reconnect_min / reconnect_max 不合理")
	}
	if c.OneBot.ActionTimeout.Duration <= 0 {
		bad("onebot.action_timeout 必须大于 0")
	}
	if c.Stickers.MaxCount < 1 || c.Stickers.MaxCount > 2000 {
		bad("stickers.max_count 必须在 1..2000 之间")
	}
	if c.Stickers.MaxBytes < 64<<10 || c.Stickers.MaxBytes > 4<<20 {
		bad("stickers.max_bytes 必须在 65536..4194304 之间")
	}
	if c.Stickers.MaxPerReply < 1 || c.Stickers.MaxPerReply > 3 {
		bad("stickers.max_per_reply 必须在 1..3 之间")
	}
	if c.Media.Keep.Duration <= 0 {
		bad("media.keep 必须大于 0")
	}
	if c.Media.MaxDiskMB < 0 {
		bad("media.max_disk_mb 不能为负")
	}
	if c.Media.MaxEdge <= 0 || c.Media.MaxEdge > 4096 {
		bad("media.max_edge 必须在 1..4096 之间")
	}
	if c.Media.JPEGQuality < 1 || c.Media.JPEGQuality > 100 {
		bad("media.jpeg_quality 必须在 1..100 之间")
	}
	checkModels := func(prefix string, models []string) {
		for i, id := range models {
			if !validModelID(id) {
				bad("%s.models[%d] 模型 ID 为空或含非法空白", prefix, i)
			}
		}
	}
	checkModels("brain.claude", c.Brain.Claude.Models)
	checkModels("brain.antigravity", c.Brain.Antigravity.Models)
	for _, name := range c.APINames() {
		ac := c.Brain.API[name]
		checkModels("brain.api."+name, ac.Models)
		prefix := "brain.api." + name
		if !apiNameRe.MatchString(name) {
			bad("%s 名称只允许小写字母、数字、下划线和连字符", prefix)
		}
		switch ac.Dialect {
		case "", "openai", "deepseek", "gemini", "gemini-native", "qwen", "openrouter", "custom":
		default:
			bad("%s.dialect 不支持 %q", prefix, ac.Dialect)
		}
		if err := validateHTTPURL(ac.BaseURL); err != nil && (ac.BaseURL != "" || len(c.CheckProviderReferences("api:"+name)) > 0) {
			bad("%s.base_url 非法：%v", prefix, err)
		}
		if ac.ProbeURL != "" {
			if err := validateHTTPURL(ac.ProbeURL); err != nil {
				bad("%s.probe_url 非法：%v", prefix, err)
			}
		}
		if err := ValidateProxyURL(ac.Proxy); err != nil {
			bad("%s.proxy 非法：%v", prefix, err)
		}
		if ac.MaxOutputTokens < 0 || ac.MaxOutputTokens > MaxOutputTokensCap {
			bad("%s.max_output_tokens 必须在 0..%d 之间", prefix, MaxOutputTokensCap)
		}
		switch ac.Compat.MaxTokensField {
		case "", "max_tokens", "max_completion_tokens":
		default:
			bad("%s.compat.max_tokens_field 不支持 %q", prefix, ac.Compat.MaxTokensField)
		}
		switch ac.Compat.SystemRole {
		case "", "system", "developer":
		default:
			bad("%s.compat.system_role 不支持 %q", prefix, ac.Compat.SystemRole)
		}
		switch ac.Compat.ReasoningEffort {
		case "", "none", "minimal", "low", "medium", "high", "xhigh":
		default:
			bad("%s.compat.reasoning_effort 不支持 %q", prefix, ac.Compat.ReasoningEffort)
		}
		for k := range ac.Compat.ExtraBody {
			if ProtectedExtraBodyKeys[strings.ToLower(strings.TrimSpace(k))] {
				bad("%s.compat.extra_body 不允许包含受保护字段 %q", prefix, k)
			}
		}
		switch ac.Gemini.MediaResolution {
		case "", "MEDIA_RESOLUTION_LOW", "MEDIA_RESOLUTION_MEDIUM", "MEDIA_RESOLUTION_HIGH":
		default:
			bad("%s.gemini.media_resolution 不支持 %q", prefix, ac.Gemini.MediaResolution)
		}
		for cat, thr := range ac.Gemini.SafetySettings {
			if !AllowedGeminiSafetyCategories[cat] {
				bad("%s.gemini.safety_settings 不支持类别 %q", prefix, cat)
			}
			if thr != "" && !AllowedGeminiSafetyThresholds[thr] {
				bad("%s.gemini.safety_settings[%s] 不支持阈值 %q", prefix, cat, thr)
			}
		}
		if len(ac.Gemini.StopSequences) > 5 {
			bad("%s.gemini.stop_sequences 最多支持 5 条", prefix)
		}
		if ac.Gemini.ThinkingBudget != nil && *ac.Gemini.ThinkingBudget < -1 {
			bad("%s.gemini.thinking_budget 必须 >= -1", prefix)
		}
	}
	if c.Brain.Roles.IsExplicit() {
		if _, err := c.ResolveRoles(nil); err != nil {
			bad("%v", err)
		}
	} else if _, ok := c.BrainProfileFor(c.Brain.Provider); !ok {
		bad("brain.provider 不支持 %q", c.Brain.Provider)
	}
	if !c.Brain.Roles.IsExplicit() && c.Brain.DigestProvider != "" {
		if _, ok := c.BrainProfileFor(c.Brain.DigestProvider); !ok {
			bad("brain.digest_provider 不支持 %q", c.Brain.DigestProvider)
		}
	}
	r := c.Reflect
	if _, err := time.Parse("15:04", r.CutoffTime); err != nil || len(r.CutoffTime) != 5 {
		bad("reflect.cutoff_time 必须为 HH:MM")
	}
	if r.MinEpisodeMsgs < 1 || r.MaxEpisodesInCtx < 0 || r.MaxSelfChars < 1 || r.MaxSelfChars > 2000 {
		bad("reflect 摘要门槛须为正，注入数量不能为负，自我认知长度限 1..2000")
	}
	if !filepath.IsLocal(r.ExportDir) || filepath.Clean(r.ExportDir) != r.ExportDir || strings.TrimSpace(r.ExportDir) == "" || r.ExportDir == "." {
		bad("reflect.export_dir 必须是 data 下的相对目录")
	}
	switch strings.Split(r.ExportDir, string(filepath.Separator))[0] {
	case "run", "agent.db", "wakes", "ws", "claude", "agy", "media", "stickers", "replay", "status.json":
		bad("reflect.export_dir 与程序数据目录冲突")
	}
	if c.Embedding.Timeout.Duration <= 0 {
		bad("embedding.timeout 必须大于 0")
	}
	if c.Embedding.FTSThreshold < 0 || c.Embedding.FTSThreshold > 1 {
		bad("embedding.fts_threshold 必须在 0..1 之间")
	}
	if c.Embedding.VecThreshold < 0 || c.Embedding.VecThreshold > 1 {
		bad("embedding.vec_threshold 必须在 0..1 之间")
	}
	if c.Embedding.SpeakerTopicFTSThreshold < 0 || c.Embedding.SpeakerTopicFTSThreshold > 1 {
		bad("embedding.speaker_topic_fts_threshold 必须在 0..1 之间")
	}
	if c.Embedding.SpeakerTopicVecThreshold < 0 || c.Embedding.SpeakerTopicVecThreshold > 1 {
		bad("embedding.speaker_topic_vec_threshold 必须在 0..1 之间")
	}
	if c.Embedding.BatchSize <= 0 || c.Embedding.BatchSize > 256 {
		bad("embedding.batch_size 必须在 1..256 之间")
	}
	if c.Embedding.Enabled {
		if err := validateHTTPURL(c.Embedding.BaseURL); err != nil {
			bad("embedding.base_url 非法：%v", err)
		} else if !c.Embedding.AllowRemote && !IsLocalOrIntranetURL(c.Embedding.BaseURL) {
			bad("embedding.base_url 必须是本地回环或内网地址（P-18）；如确需访问公网请显式设置 embedding.allow_remote = true")
		}
		if strings.TrimSpace(c.Embedding.Model) == "" {
			bad("embedding.model 不能为空")
		}
	}
	return errors.Join(errs...)
}

// IsLocalOrIntranetIP 判断 IP 是否属于本地回环、RFC1918/ULA 私网或链路本地单播地址（P-18）。
func IsLocalOrIntranetIP(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// IsLocalOrIntranetURL 判断 URL 主机名是否属于本地/内网地址或 Docker 同网服务名（P-18）。
func IsLocalOrIntranetURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return IsLocalOrIntranetIP(ip)
	}
	// Docker Compose 同网络服务名（不含点号的单标签主机名，如 embedding、ollama）
	return !strings.Contains(h, ".")
}

func validateHTTPURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("URL 格式无效")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("必须是带主机名的 http:// 或 https:// 地址")
	}
	return nil
}

// ValidateProxyURL 校验 API 端点的 proxy 配置（"" | "direct" | "inherit" | http/https/socks5/socks5h URL）。
// 解析失败时不回显原始 URL，避免带未转义字符的代理密码泄露到校验错误或诊断输出（C08）。
func ValidateProxyURL(raw string) error {
	switch strings.TrimSpace(raw) {
	case "", "direct", "inherit":
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("URL 格式无效（若用户名或密码含特殊字符请先做百分号编码）")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return fmt.Errorf("不支持的协议 %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("缺少代理主机和端口")
	}
	return nil
}

// Identity 返回身份判断用的号码。
func (c Config) IdentityInfo() core.Identity {
	return core.Identity{SelfQQ: c.Identity.SelfQQ, MaintainerQQ: c.Identity.MaintainerQQ}
}

// Secret 是一个凭证。String 只说明有没有，永远不输出值。
type Secret struct{ v string }

func (s Secret) Value() string { return s.v }
func (s Secret) Present() bool { return s.v != "" }
func (s Secret) String() string {
	return map[bool]string{true: "<已设置>", false: "<未设置>"}[s.v != ""]
}
func (s Secret) GoString() string { return s.String() }

// NewSecret 只用于测试。
func NewSecret(v string) Secret { return Secret{v} }

// Secrets 是 .env 中的凭证。
type Secrets struct {
	OneBotToken    Secret
	ClaudeToken    Secret
	ClaudeIssuedAt string            // 订阅令牌的填入日期（12 §6.1），不是凭证
	GeminiAPIKey   Secret            // Antigravity auth_mode=api_key 时使用
	APIKeys        map[string]Secret // [brain.api.<name>].api_key_env 对应的凭证（仅从 .env 读取，不读宿主 os.Environ）
}

// APIKey 返回 .env 中指定名称的 API Key 凭证。
func (s Secrets) APIKey(envName string) Secret {
	if envName == "" || s.APIKeys == nil {
		return Secret{}
	}
	return s.APIKeys[envName]
}

// LoadEnv 读取 .env（KEY=VALUE，每行一个）。文件权限必须不对组和其他人开放。
func LoadEnv(path string) (Secrets, error) {
	var s Secrets
	fi, err := os.Stat(path)
	if err != nil {
		return s, fmt.Errorf("读取凭证：%w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return s, fmt.Errorf("%s 的权限必须是 600，当前为 %o", path, fi.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	return parseEnv(f)
}

func parseEnv(f io.Reader) (Secrets, error) {
	var s Secrets
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		key := strings.TrimSpace(k)
		switch key {
		case "ONEBOT_TOKEN":
			s.OneBotToken = Secret{v}
		case "CLAUDE_CODE_OAUTH_TOKEN":
			s.ClaudeToken = Secret{v}
		case "CLAUDE_TOKEN_ISSUED_AT":
			s.ClaudeIssuedAt = v
		case "GEMINI_API_KEY":
			s.GeminiAPIKey = Secret{v}
			if s.APIKeys == nil {
				s.APIKeys = map[string]Secret{}
			}
			s.APIKeys[key] = Secret{v}
		default:
			if key != "" && v != "" {
				if s.APIKeys == nil {
					s.APIKeys = map[string]Secret{}
				}
				s.APIKeys[key] = Secret{v}
			}
		}
	}
	return s, sc.Err()
}

// CheckEnvironment 检查 bridge 自己的环境（00 §10）：不能有 ANTHROPIC_API_KEY。只说有没有，不打印值。
func CheckEnvironment() error {
	if _, ok := os.LookupEnv("ANTHROPIC_API_KEY"); ok {
		return errors.New("环境中有 ANTHROPIC_API_KEY：CLI 读到它会改用 API 计费，拒绝启动")
	}
	return nil
}
