package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func baseValidConfig() Config {
	c := Defaults()
	c.Identity.SelfQQ = 10001
	c.Identity.MaintainerQQ = 10002
	return c
}

func TestConfigAPIEndpointValidation(t *testing.T) {
	t.Run("valid_api_and_digest_provider", func(t *testing.T) {
		c := baseValidConfig()
		tr := true
		c.Brain.Provider = "api:deepseek"
		c.Brain.DigestProvider = "api:deepseek"
		c.Brain.DigestModel = "deepseek-chat"
		c.Brain.API = map[string]APIBrainConfig{
			"deepseek": {
				Dialect:         "deepseek",
				BaseURL:         "https://api.deepseek.com/v1",
				APIKeyEnv:       "DEEPSEEK_API_KEY",
				AllowProd:       &tr,
				Proxy:           "direct",
				MaxOutputTokens: 4000,
				ModelChat:       "deepseek-chat",
				Compat: APICompatConfig{
					MaxTokensField: "max_tokens",
					ExtraBody:      map[string]any{"enable_thinking": false},
				},
			},
		}
		if err := c.Validate(); err != nil {
			t.Fatalf("expected valid config, got %v", err)
		}
		p, ok := c.BrainProfileFor("api:deepseek")
		if !ok || !p.AllowProd || p.ModelChat != "deepseek-chat" || p.ModelDigest != "deepseek-chat" {
			t.Fatalf("unexpected profile: ok=%v %+v", ok, p)
		}
	})

	t.Run("rejects_protected_extra_body_keys", func(t *testing.T) {
		for _, badKey := range []string{"model", "messages", "tools", "stream", "stream_options", "max_tokens", "max_completion_tokens", "n"} {
			c := baseValidConfig()
			c.Brain.API = map[string]APIBrainConfig{
				"test": {
					Dialect: "openai",
					BaseURL: "https://api.example.com/v1",
					Compat: APICompatConfig{
						ExtraBody: map[string]any{badKey: 2},
					},
				},
			}
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), badKey) {
				t.Fatalf("key %q: expected validation error mentioning key, got %v", badKey, err)
			}
		}
	})

	t.Run("rejects_invalid_caps_proxy_and_fields", func(t *testing.T) {
		cases := []struct {
			name string
			mod  func(*Config)
		}{
			{
				name: "max_output_tokens_over_cap",
				mod: func(c *Config) {
					c.Brain.API["a"] = APIBrainConfig{BaseURL: "https://a.example/v1", MaxOutputTokens: MaxOutputTokensCap + 1}
				},
			},
			{
				name: "invalid_max_tokens_field",
				mod: func(c *Config) {
					c.Brain.API["a"] = APIBrainConfig{BaseURL: "https://a.example/v1", Compat: APICompatConfig{MaxTokensField: "max_out"}}
				},
			},
			{
				name: "invalid_proxy_scheme",
				mod: func(c *Config) {
					c.Brain.API["a"] = APIBrainConfig{BaseURL: "https://a.example/v1", Proxy: "ftp://127.0.0.1:21"}
				},
			},
			{
				name: "unknown_digest_provider",
				mod: func(c *Config) {
					c.Brain.DigestProvider = "api:missing"
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c := baseValidConfig()
				c.Brain.API = map[string]APIBrainConfig{}
				tc.mod(&c)
				if err := c.Validate(); err == nil {
					t.Fatalf("%s: expected validation error, got nil", tc.name)
				}
			})
		}
	})
}

func TestLoadEnvAPIKeysAndRedaction(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	content := "ONEBOT_TOKEN=ob-secret\nDEEPSEEK_API_KEY=sk-ds-123\nOPENROUTER_API_KEY=\"sk-or-456\"\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sec, err := LoadEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	if sec.APIKey("DEEPSEEK_API_KEY").Value() != "sk-ds-123" {
		t.Fatalf("unexpected DEEPSEEK_API_KEY")
	}
	if sec.APIKey("OPENROUTER_API_KEY").Value() != "sk-or-456" {
		t.Fatalf("unexpected OPENROUTER_API_KEY")
	}
	if sec.APIKey("ONEBOT_TOKEN").Present() {
		t.Fatalf("ONEBOT_TOKEN must not leak into APIKeys map")
	}
	if sec.APIKey("DEEPSEEK_API_KEY").String() != "<已设置>" {
		t.Fatalf("secret string must be redacted, got %q", sec.APIKey("DEEPSEEK_API_KEY").String())
	}
}

// TestInvalidProxyURLDoesNotLeakCredentials 回归 C08 复核关闭条件：
// 经实际配置加载失败路径传入含未转义 % 的代理密码，断言诊断信息包含字段名且不含虚拟用户名或密码。
func TestInvalidProxyURLDoesNotLeakCredentials(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	raw := `
[identity]
self_qq = 10001
maintainer_qq = 10002

[brain.api.x]
dialect = "openai"
base_url = "https://api.example.com/v1"
proxy = "http://fakeuser:s3cr%zz_pass@proxy.example.com:8080"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(cfgPath)
	if err == nil {
		t.Fatal("expected config.Load to fail for malformed proxy URL")
	}
	msg := err.Error()
	if !strings.Contains(msg, "brain.api.x.proxy") {
		t.Fatalf("expected field name brain.api.x.proxy in error, got %q", msg)
	}
	for _, secret := range []string{"fakeuser", "s3cr%zz_pass", "s3cr", "proxy.example.com"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("config validation error leaked %q: %q", secret, msg)
		}
	}
}

func TestGeminiNativeConfigValidation(t *testing.T) {
	base := func() Config {
		c := Defaults()
		c.Identity.SelfQQ = 10001
		c.Identity.MaintainerQQ = 10002
		return c
	}

	// 合法 gemini-native 配置
	tb := 1024
	c := base()
	c.Brain.API = map[string]APIBrainConfig{
		"gem": {
			Dialect: "gemini-native",
			BaseURL: "https://generativelanguage.googleapis.com/v1beta",
			Proxy:   "inherit",
			Gemini: APIGeminiConfig{
				MediaResolution: "MEDIA_RESOLUTION_HIGH",
				StopSequences:   []string{"END"},
				ThinkingBudget:  &tb,
				SafetySettings: map[string]string{
					"HARM_CATEGORY_HARASSMENT":        "BLOCK_NONE",
					"HARM_CATEGORY_DANGEROUS_CONTENT": "OFF",
				},
			},
		},
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("expected valid gemini-native config, got %v", err)
	}

	// 拒绝非法 safety category / threshold / media_resolution / >5 stops / thinking_budget < -1 / protected generationConfig
	badTB := -2
	badCases := []struct {
		name string
		cfg  APIBrainConfig
	}{
		{
			name: "invalid_media_resolution",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Gemini: APIGeminiConfig{MediaResolution: "ULTRA"}},
		},
		{
			name: "invalid_safety_category",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Gemini: APIGeminiConfig{SafetySettings: map[string]string{"HARM_CATEGORY_FAKE": "BLOCK_NONE"}}},
		},
		{
			name: "invalid_safety_threshold",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Gemini: APIGeminiConfig{SafetySettings: map[string]string{"HARM_CATEGORY_HARASSMENT": "ALLOW_ALL"}}},
		},
		{
			name: "too_many_stop_sequences",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Gemini: APIGeminiConfig{StopSequences: []string{"1", "2", "3", "4", "5", "6"}}},
		},
		{
			name: "invalid_thinking_budget",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Gemini: APIGeminiConfig{ThinkingBudget: &badTB}},
		},
		{
			name: "protected_generationConfig_in_extra_body",
			cfg:  APIBrainConfig{Dialect: "gemini-native", BaseURL: "https://example.com/v1beta", Compat: APICompatConfig{ExtraBody: map[string]any{"generationConfig": map[string]any{"maxOutputTokens": 99999}}}},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			cc := base()
			cc.Brain.API = map[string]APIBrainConfig{"gem": tc.cfg}
			if err := cc.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestReflectConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[identity]\nself_qq=10001\nmaintainer_qq=10002\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	want := ReflectConfig{Enabled: true, CutoffTime: "04:00", MinEpisodeMsgs: 4, MaxEpisodesInCtx: 3, MaxSelfChars: 2000, ExportDir: "mind"}
	if err != nil || cfg.Reflect != want {
		t.Fatal(cfg.Reflect, err)
	}
	for _, change := range []func(*ReflectConfig){
		func(r *ReflectConfig) { r.CutoffTime = "24:00" },
		func(r *ReflectConfig) { r.ExportDir = "../mind" },
		func(r *ReflectConfig) { r.ExportDir = "." },
		func(r *ReflectConfig) { r.MaxSelfChars = 2001 },
		func(r *ReflectConfig) { r.MinEpisodeMsgs = 0 },
		func(r *ReflectConfig) { r.MaxEpisodesInCtx = -1 },
	} {
		cfg.Reflect = want
		change(&cfg.Reflect)
		if cfg.Validate() == nil {
			t.Fatal(cfg.Reflect)
		}
	}
}

func TestAutonomyConfig(t *testing.T) {
	c := baseValidConfig()
	if c.Autonomy.Enabled || c.Schedule.Enabled || c.Reflect.DailyBriefToMaintainer || c.Schedule.QuietHours != "23:30-07:30" || c.Autonomy.CheckGlobalDaily != 40 {
		t.Fatal("unexpected autonomy defaults")
	}
	for _, change := range []func(*Config){
		func(c *Config) { c.Schedule.QuietHours = "1:00-07:30" },
		func(c *Config) { c.Schedule.FreeTimeSlots = []string{"24:00"} },
		func(c *Config) { c.Autonomy.CheckMinInterval = c.Autonomy.CheckMaxInterval },
		func(c *Config) { c.Autonomy.CheckMaxInterval = c.Autonomy.CheckMinInterval },
		func(c *Config) { c.Autonomy.CheckMinInterval.Duration = time.Second },
		func(c *Config) { c.Autonomy.CheckMinInterval.Duration += time.Second },
		func(c *Config) { c.Autonomy.CheckDefaultInterval.Duration += time.Second },
		func(c *Config) { c.Autonomy.CheckMaxInterval.Duration += time.Second },
		func(c *Config) { c.Autonomy.CheckGlobalDaily = -1 },
		func(c *Config) { c.Autonomy.CheckPerChatDaily = -1 },
		func(c *Config) { c.Autonomy.ActiveSendGlobalDaily = -1 },
		func(c *Config) { c.Autonomy.ActiveSendPerChatDaily = -1 },
		func(c *Config) { c.Autonomy.CheckSpeakCooldown.Duration = -time.Second },
		func(c *Config) { c.Autonomy.PlanAllowChats = []string{"qq:g:0"} },
	} {
		bad := c
		change(&bad)
		if bad.Validate() == nil {
			t.Error("invalid autonomy setting accepted")
		}
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[identity]\nself_qq=10001\nmaintainer_qq=10002\n[autonomy]\nplans_enabled=true\n[reflect]\ndaily_brief_to_maintainer=true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got.Autonomy.PlansEnabled || got.Reflect.DailyBriefToMaintainer {
		t.Fatalf("disabled autonomy: %+v %v", got.Autonomy, err)
	}
}

func TestCheckIsolationHotConfig(t *testing.T) {
	boot := baseValidConfig()
	c := boot
	for _, list := range [][]string{{"qq:g:123456", "NONE"}, {"qq:p:123456"}, {"bad"}} {
		c.Brain.ChatCheckIsolatedChats = list
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "chat_check_isolated_chats") {
			t.Fatal(list, err)
		}
	}
	for _, key := range []string{"qq:g:123456", "none"} {
		c.Brain.ChatCheckIsolatedChats = []string{" " + key, "", key + " "}
		if key == "none" {
			c.Brain.ChatCheckIsolatedChats[0] = "NONE"
		}
		if got := c.IsolatedChats(); len(got) != 1 || got[0] != key {
			t.Fatal(got)
		}
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		if cold := ColdFields(boot, c, Secrets{}, Secrets{}); len(cold) != 0 {
			t.Fatal(cold)
		}
	}
}

func TestFetchConfig(t *testing.T) {
	c := baseValidConfig()
	if !c.Search.FetchEnabled || c.Search.FetchDailyLimit != 60 || c.Search.FetchTimeout.Duration != 15*time.Second || c.Search.FetchProxy != "inherit" {
		t.Fatalf("defaults: %+v", c.Search)
	}
	for _, tc := range []struct {
		limit int
		secs  int
		proxy string
		field string
	}{
		{1, 2, "direct", ""}, {500, 60, "socks5://proxy:1080", ""},
		{0, 15, "inherit", "fetch_daily_limit"}, {501, 15, "inherit", "fetch_daily_limit"},
		{60, 1, "direct", "fetch_timeout"}, {60, 61, "direct", "fetch_timeout"},
		{60, 15, "ftp://example.com", "fetch_proxy"},
	} {
		c.Search.FetchDailyLimit, c.Search.FetchTimeout, c.Search.FetchProxy = tc.limit, dur(time.Duration(tc.secs)*time.Second), tc.proxy
		err := c.Validate()
		if tc.field == "" && err != nil || tc.field != "" && (err == nil || !strings.Contains(err.Error(), "search."+tc.field)) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestStickersConfig(t *testing.T) {
	cfg := baseValidConfig()
	if cfg.Stickers != (StickersConfig{MaxCount: 300, MaxBytes: 2<<20, MaxPerReply: 1}) {
		t.Fatal(cfg.Stickers)
	}
	for _, c := range []StickersConfig{
		{true, 0, 65536, 1}, {true, 2001, 65536, 1}, {true, 1, 65535, 1},
		{true, 1, (4<<20)+1, 1}, {true, 1, 65536, 0}, {true, 1, 65536, 4},
	} {
		cfg.Stickers = c
		if cfg.Validate() == nil {
			t.Fatal(c)
		}
	}
	cfg.Stickers = StickersConfig{true, 2000, 4<<20, 3}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
}
