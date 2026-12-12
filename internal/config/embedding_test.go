package config

import (
	"strings"
	"testing"
)

func TestEmbeddingConfigValidationP18(t *testing.T) {
	base := func() Config {
		c := Defaults()
		c.Identity.SelfQQ = 10001
		c.Identity.MaintainerQQ = 10002
		return c
	}

	// 默认关闭应通过
	if err := base().Validate(); err != nil {
		t.Fatalf("默认配置应通过校验，got: %v", err)
	}

	// 公网地址 + allow_remote=false 必须被 P-18 拒绝
	c := base()
	c.Embedding.Enabled = true
	c.Embedding.BaseURL = "https://api.openai.com/v1"
	c.Embedding.AllowRemote = false
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "P-18") {
		t.Fatalf("公网地址且 allow_remote=false 应报 P-18 错误，got: %v", err)
	}

	// 显式 allow_remote=true 允许通过
	c.Embedding.AllowRemote = true
	if err := c.Validate(); err != nil {
		t.Fatalf("allow_remote=true 应通过校验，got: %v", err)
	}

	// 回环与 Docker 内网地址允许通过
	for _, u := range []string{
		"http://127.0.0.1:11434/v1",
		"http://localhost:8000/v1",
		"http://192.168.1.10:8000/v1",
		"http://embedding:8000/v1",
	} {
		c := base()
		c.Embedding.Enabled = true
		c.Embedding.AllowRemote = false
		c.Embedding.BaseURL = u
		if err := c.Validate(); err != nil {
			t.Fatalf("本地/内网地址 %s 应通过校验，got: %v", u, err)
		}
	}
}
