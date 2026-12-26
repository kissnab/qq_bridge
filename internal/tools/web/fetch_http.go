package web

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var errBlocked = errors.New("blocked web address")

var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func isPublicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || (a.Is6() && a.As16()[0]&0xe0 != 0x20) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var numericHost = regexp.MustCompile(`^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+))*$`)

func hostKey(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

func validTarget(u *url.URL) bool {
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return false
	}
	if strings.Contains(u.Host, "[") && !strings.Contains(u.Hostname(), ":") {
		return false
	}
	h := hostKey(u)
	if ip := net.ParseIP(h); ip != nil {
		return isPublicIP(ip)
	}
	if !strings.Contains(h, ".") || len(h) > 253 || strings.ContainsAny(u.Host, "[]") || numericHost.MatchString(h) {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix("."+h, suffix) {
			return false
		}
	}
	for _, label := range strings.Split(h, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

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
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return nil, errBlocked
		}
		return []net.IPAddr{{IP: ip}}, nil
	}
	ips, err := f.lookup(ctx, host)
	for _, ip := range ips {
		if !isPublicIP(ip.IP) {
			return nil, errBlocked
		}
	}
	return ips, err
}

// 直连只拨已经检查过的数字地址，HTTP Host 和 TLS SNI 仍使用原域名。
func (f *Fetcher) dialPublic(ctx context.Context, network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Timeout)
	defer cancel()
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (port != "80" && port != "443") {
		return nil, errBlocked
	}
	ips, err := f.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	err = errors.New("no addresses")
	for _, ip := range ips {
		var conn net.Conn
		conn, err = f.dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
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
