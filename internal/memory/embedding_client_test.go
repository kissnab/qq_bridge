package memory

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
)

// M-C06：allow_remote=false 时在拨号 DNS 解析和 HTTP 重定向处强制拦截公网地址，同时保留本地回环/内网正常访问
func TestMC06_EmbedClientBlocksPublicDNSAndRedirect(t *testing.T) {
	ctx := context.Background()

	// 1. 本地回环服务正常返回向量
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float32{0.6, 0.8}}},
		})
	}))
	defer okSrv.Close()

	cfgOK := config.EmbeddingConfig{
		Enabled:     true,
		BaseURL:     okSrv.URL,
		Model:       "bge-m3",
		AllowRemote: false,
		Timeout:     config.Duration{Duration: 2 * time.Second},
	}
	cOK := NewEmbedClient(cfgOK, "")
	vec, err := cOK.Embed(ctx, "测试本地向量")
	if err != nil || len(vec) != 2 {
		t.Fatalf("本地回环 embedding 应成功，got vec=%v err=%v", vec, err)
	}

	// 2. HTTP 重定向至公网地址时必须被拦截
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://api.openai.com/v1/embeddings", http.StatusFound)
	}))
	defer redirSrv.Close()

	cfgRedir := cfgOK
	cfgRedir.BaseURL = redirSrv.URL
	cRedir := NewEmbedClient(cfgRedir, "")
	if _, err := cRedir.Embed(ctx, "测试重定向拦截"); !errors.Is(err, ErrRemoteEmbeddingBlocked) {
		t.Fatalf("重定向至公网应报 ErrRemoteEmbeddingBlocked，got %v", err)
	}

	// 3. 单标签服务名（字面合法）但 DNS 解析指向公网 IP 时，拨号层必须拦截
	cfgDNS := cfgOK
	cfgDNS.BaseURL = "http://embedding:8080/v1"
	cDNS := NewEmbedClient(cfgDNS, "")
	cDNS.lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}
	if _, err := cDNS.Embed(ctx, "测试 DNS 漂移至公网拦截"); !errors.Is(err, ErrRemoteEmbeddingBlocked) {
		t.Fatalf("DNS 解析到公网 IP 应报 ErrRemoteEmbeddingBlocked，got %v", err)
	}
}
