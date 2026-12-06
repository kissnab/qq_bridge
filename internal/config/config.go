// Package config 读取非敏感配置（config.toml）和凭证（.env），并在启动时校验（00 §10）。
// 凭证的值永远不打印：Secret 的 String 只说明“有没有”。
package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/kissnab/claude_bridge/internal/core"
)

// ClaudeBrainConfig 是 Claude Code 驱动的配置。
type ClaudeBrainConfig struct {
	Bin          string `toml:"bin"`
	AllowProd    *bool  `toml:"allow_prod"`
	ModelChat    string `toml:"model_chat"`
	ModelChatLow string `toml:"model_chat_low"`
	ModelDigest  string `toml:"model_digest"`
	ModelCheck   string `toml:"model_check"`
}

// AntigravityBrainConfig 是 Antigravity 驱动的配置。
type AntigravityBrainConfig struct {
	Bin          string `toml:"bin"`
	AllowProd    *bool  `toml:"allow_prod"`
	AuthMode     string `toml:"auth_mode"`
	ModelChat    string `toml:"model_chat"`
	ModelChatLow string `toml:"model_chat_low"`
	ModelDigest  string `toml:"model_digest"`
	ModelCheck   string `toml:"model_check"`
	ProbeURL     string `toml:"probe_url"`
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

// Config 是 config.toml 的全部内容。字段的初始值见各模块文件的“配置”一节。
type Config struct {
	Identity struct {
		SelfQQ       int64    `toml:"self_qq"`
		MaintainerQQ int64    `toml:"maintainer_qq"`
		Names        []string `toml:"names"` // 点名识别（01 §5.5）
		Timezone     string   `toml:"timezone"`
	} `toml:"identity"`

	Paths struct {
		Data      string `toml:"data"`
		Identity  string `toml:"identity"`  // 基础身份正文（04 §3）；文件不存在时不运行需要模型的唤醒
		Relations string `toml:"relations"` // 关系网目录（04 §4.5、12 §7.1）
	} `toml:"paths"`

	Brain struct {
		Provider     string `toml:"provider"` // "claude" | "antigravity"
		ClaudeBin    string `toml:"claude_bin"`
		ModelChat    string `toml:"model_chat"`     // P-25
		ModelChatLow string `toml:"model_chat_low"` // Pro 使用率 0.6 起
		Slots        int    `toml:"slots"`

		Claude      ClaudeBrainConfig      `toml:"claude"`
		Antigravity AntigravityBrainConfig `toml:"antigravity"`
	} `toml:"brain"`

	Router struct {
		IgnoredSenders []int64 `toml:"ignored_senders"` // 不触发唤醒的发送者，例如其他机器人（02 §3.3）
	} `toml:"router"`

	OneBot struct {
		URL                 string   `toml:"url"`
		ActionTimeout       Duration `toml:"action_timeout"`
		HeartbeatMisses     int      `toml:"heartbeat_misses"`
		ReconnectMin        Duration `toml:"reconnect_min"`
		ReconnectMax        Duration `toml:"reconnect_max"`
		ReconnectMaxOffline Duration `toml:"reconnect_max_offline"`
		FrameLimitMB        int      `toml:"frame_limit_mb"`
		PreauthBuffer       int      `toml:"preauth_buffer"`
		DownAlertAfter      Duration `toml:"down_alert_after"`
	} `toml:"onebot"`

	Ingest struct {
		TextMax         int `toml:"text_max"`
		TextKeepHead    int `toml:"text_keep_head"`
		TextKeepTail    int `toml:"text_keep_tail"`
		SegmentsMax     int `toml:"segments_max"`
		ImagesMax       int `toml:"images_max"`
		ForwardNodesMax int `toml:"forward_nodes_max"`
	} `toml:"ingest"`

	Backfill struct {
		Page        int      `toml:"page"`
		Overlap     int      `toml:"overlap"`
		MaxMessages int      `toml:"max_messages"`
		MaxAge      Duration `toml:"max_age"`
		ResyncDelay Duration `toml:"resync_delay"`
	} `toml:"backfill"`

	Send struct {
		MinGap           Duration `toml:"min_gap"`
		PerMinuteChat    int      `toml:"per_minute_chat"`
		PerMinuteGlobal  int      `toml:"per_minute_global"`
		ExpireSystem     Duration `toml:"expire_system"`
		LateResponseWait Duration `toml:"late_response_wait"`
		SuspectLead      Duration `toml:"suspect_lead"`
		FontRegular      string   `toml:"font_regular"` // 文转图的字体（06 §4.2）；缺失时长内容用合并转发
		FontBold         string   `toml:"font_bold"`
	} `toml:"send"`

	Search struct {
		URL        string   `toml:"url"`         // open-webSearch 的地址；为空时不提供 web_search（05 §7.5）
		Engines    []string `toml:"engines"`     // 按顺序选第一个可用的
		DailyLimit int      `toml:"daily_limit"` // 全天合计访问后台的次数
	} `toml:"search"`

	Ops struct {
		StatusInterval Duration `toml:"status_interval"`
		ReplyMax       int      `toml:"reply_max"`
		ConfirmTTL     Duration `toml:"confirm_ttl"`
	} `toml:"ops"`
}

// Defaults 返回所有初始值。config.toml 中没写的项保持这些值。
func Defaults() Config {
	var c Config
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
	c.Brain.Antigravity.ModelChat = "gemini-2.5-pro"
	c.Brain.Antigravity.ModelChatLow = "gemini-2.5-flash"
	c.Brain.Antigravity.ModelDigest = "gemini-2.5-flash"
	c.Brain.Antigravity.ModelCheck = "gemini-2.5-flash"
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
	return c
}

// Load 读取 config.toml，并在初始值之上覆盖。
func Load(path string) (Config, error) {
	c := Defaults()
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return c, fmt.Errorf("读取配置 %s：%w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return c, fmt.Errorf("配置中有不认识的项：%v", und)
	}
	return c, c.Validate()
}

// Validate 检查数值是否在合理范围（00 §10）。
func (c Config) Validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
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
	switch c.Brain.Provider {
	case "", "claude", "antigravity", "agy":
	default:
		bad("brain.provider 不支持 %q", c.Brain.Provider)
	}
	return errors.Join(errs...)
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
	ClaudeIssuedAt string // 订阅令牌的填入日期（12 §6.1），不是凭证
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
		switch strings.TrimSpace(k) {
		case "ONEBOT_TOKEN":
			s.OneBotToken = Secret{v}
		case "CLAUDE_CODE_OAUTH_TOKEN":
			s.ClaudeToken = Secret{v}
		case "CLAUDE_TOKEN_ISSUED_AT":
			s.ClaudeIssuedAt = v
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
