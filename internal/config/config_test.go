package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
