package openai

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
)

// buildHTTPTransport 按端点独立的 proxy 配置构造隔离的 http.Transport：
//   - "direct"：Proxy=nil，显式忽略环境变量 HTTP_PROXY/HTTPS_PROXY；
//   - "" / "inherit"：沿用传入的 envHTTPSProxy/envNoProxy（若均空则回退 http.ProxyFromEnvironment）；
//   - "http://..." / "https://..." / "socks5://..." / "socks5h://..."：走该指定代理。
func buildHTTPTransport(proxyMode, envHTTPSProxy, envNoProxy string) (*http.Transport, error) {
	if err := config.ValidateProxyURL(proxyMode); err != nil {
		return nil, err
	}
	tr := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 0, // 由外层 req.Deadline / ctx 控制，避免慢思考首字被提前切断
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
	}

	mode := strings.TrimSpace(proxyMode)
	switch mode {
	case "direct":
		tr.Proxy = nil
	case "", "inherit":
		if envHTTPSProxy != "" {
			u, err := url.Parse(envHTTPSProxy)
			if err != nil {
				return nil, fmt.Errorf("inherit proxy %q 非法：%w", envHTTPSProxy, err)
			}
			noList := parseNoProxy(envNoProxy)
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if matchNoProxy(req.URL.Hostname(), noList) {
					return nil, nil
				}
				return u, nil
			}
		} else {
			tr.Proxy = http.ProxyFromEnvironment
		}
	default:
		u, err := url.Parse(mode)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return tr, nil
}

func parseNoProxy(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.ToLower(strings.TrimSpace(p)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func matchNoProxy(host string, list []string) bool {
	if host == "" || len(list) == 0 {
		return false
	}
	h := strings.ToLower(host)
	for _, item := range list {
		if item == "*" || h == item {
			return true
		}
		if strings.HasPrefix(item, ".") && strings.HasSuffix(h, item) {
			return true
		}
		if !strings.HasPrefix(item, ".") && strings.HasSuffix(h, "."+item) {
			return true
		}
	}
	return false
}

// checkProbeURL 使用该端点自己的 Transport 对 probeURL 发轻探测（不带 API Key，5s 超时）。
func checkProbeURL(ctx context.Context, tr *http.Transport, probeURL string) error {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c := &http.Client{Transport: tr}
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
