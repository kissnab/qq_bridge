package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/netutil"
)

var errBlocked = netutil.ErrBlocked

func hostKey(u *url.URL) string { return netutil.HostKey(u) }

// web 按原始输入计数，避免 URL 转义改变 1024 字符边界。
func validTarget(u *url.URL) bool { return netutil.ValidPublicURL(u, 0) }

// 在 DNS 和缓存之前检查原文及解码后的数字，包含片段和跟踪参数。
func (f *Fetcher) check(ctx context.Context, u *url.URL, raw string) error {
	decoded, err := url.PathUnescape(raw)
	if err != nil || !validTarget(u) || utf8.RuneCountInString(raw) > 1024 || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
		return errBlocked
	}
	if f.deps.KnownQQ != nil {
		if decoded != raw {
			raw += " " + decoded
		}
		var nums []int64
		for _, m := range digits.FindAllString(raw, -1) {
			n, _ := strconv.ParseInt(m, 10, 64)
			nums = append(nums, n)
		}
		if len(nums) > 0 {
			known, err := f.deps.KnownQQ(ctx, nums)
			if known || err != nil {
				return errBlocked
			}
		}
	}
	return nil
}

func (f *Fetcher) resolve(ctx context.Context, host string) ([]net.IPAddr, error) {
	return netutil.ResolvePublic(ctx, f.lookup, host)
}

func (f *Fetcher) dialPublic(ctx context.Context, network, addr string) (net.Conn, error) {
	return netutil.DialPublic(ctx, f.lookup, f.dial, f.cfg.Timeout, network, addr)
}

func bypassProxy(host, list string) bool {
	for _, part := range strings.Split(strings.ToLower(list), ",") {
		name := strings.TrimPrefix(strings.TrimSpace(part), ".")
		if name == "*" || host == name || strings.HasSuffix(host, "."+name) {
			return true
		}
		if _, block, err := net.ParseCIDR(name); err == nil && block.Contains(net.ParseIP(host)) {
			return true
		}
	}
	return false
}

// 每次 RoundTrip 独立选择路径，避免代理的拨号权限流入 NO_PROXY 直连。
type fetchTransport struct{ f *Fetcher }

func (t fetchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f := t.f
	tr := &http.Transport{
		DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 64 << 10, DialContext: f.dialPublic,
	}
	host := hostKey(req.URL)
	mode := strings.TrimSpace(f.cfg.Proxy)
	if mode == "" || mode == "inherit" {
		mode = strings.TrimSpace(f.cfg.EnvHTTPSProxy)
		if bypassProxy(host, f.cfg.EnvNoProxy) {
			mode = "direct"
		}
	}
	if mode != "" && mode != "direct" {
		proxy, err := url.Parse(mode)
		if err != nil || proxy.Hostname() == "" {
			return nil, errors.New("invalid proxy")
		}
		switch proxy.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return nil, errors.New("invalid proxy scheme")
		}
		// 代理可能提供远程 DNS，本地解析失败时仍交给受信代理。
		if _, err := f.resolve(req.Context(), req.URL.Hostname()); errors.Is(err, errBlocked) {
			return nil, errBlocked
		}
		tr.Proxy = http.ProxyURL(proxy)
		tr.DialContext = (&net.Dialer{Timeout: f.cfg.Timeout}).DialContext
	}
	return tr.RoundTrip(req)
}

func setFetchHeaders(h http.Header) {
	h.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	h.Set("Accept", "text/html,application/xhtml+xml,text/plain;q=0.9,application/json;q=0.8,*/*;q=0.1")
	h.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	h.Set("Accept-Encoding", "gzip")
}

func (f *Fetcher) redirect(req *http.Request, via []*http.Request) error {
	if link, _ := normURL(req.URL.String()); link == "" {
		return errBlocked
	}
	if len(via) > 5 || f.check(req.Context(), req.URL, req.URL.String()) != nil {
		return errBlocked
	}
	req.Header = http.Header{}
	setFetchHeaders(req.Header)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.takeHost(hostKey(req.URL), f.deps.Clock.Now()) {
		return errRate
	}
	return nil
}
