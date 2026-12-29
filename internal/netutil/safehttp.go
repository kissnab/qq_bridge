package netutil

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var ErrBlocked = errors.New("blocked web address")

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

func IsPublicIP(ip net.IP) bool {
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

func HostKey(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}

func ValidPublicURL(u *url.URL, maxLen int) bool {
	if u == nil {
		return false
	}
	raw := u.String()
	decoded, err := url.PathUnescape(raw)
	if err != nil || strings.IndexFunc(decoded, unicode.IsControl) >= 0 || maxLen > 0 && utf8.RuneCountInString(raw) > maxLen {
		return false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Opaque != "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		return false
	}
	if strings.Contains(u.Host, "[") && !strings.Contains(u.Hostname(), ":") {
		return false
	}
	h := HostKey(u)
	if ip := net.ParseIP(h); ip != nil {
		return IsPublicIP(ip)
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

func ResolvePublic(ctx context.Context, lookup func(context.Context, string) ([]net.IPAddr, error), host string) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		if !IsPublicIP(ip) {
			return nil, ErrBlocked
		}
		return []net.IPAddr{{IP: ip}}, nil
	}
	if !ValidPublicURL(&url.URL{Scheme: "https", Host: host}, 0) {
		return nil, ErrBlocked
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	for _, ip := range ips {
		if !IsPublicIP(ip.IP) {
			return nil, ErrBlocked
		}
	}
	return ips, err
}

// 直连只拨已经检查过的数字地址，HTTP Host 和 TLS SNI 仍使用原域名。
func DialPublic(ctx context.Context, lookup func(context.Context, string) ([]net.IPAddr, error),
	dial func(context.Context, string, string) (net.Conn, error), timeout time.Duration, network, addr string) (net.Conn, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (port != "80" && port != "443") {
		return nil, ErrBlocked
	}
	ips, err := ResolvePublic(ctx, lookup, host)
	if err != nil {
		return nil, err
	}
	err = errors.New("no addresses")
	for _, ip := range ips {
		var conn net.Conn
		conn, err = dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

type SafeClientOptions struct {
	Timeout      time.Duration
	MaxRedirects int
	MaxURLLen    int
	Lookup       func(context.Context, string) ([]net.IPAddr, error)
	Dial         func(context.Context, string, string) (net.Conn, error)
}

type safeTransport struct {
	transport *http.Transport
	maxLen    int
}

// CheckRedirect 不检查首跳，故每次发出请求前也校验一次。
func (t safeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !ValidPublicURL(r.URL, t.maxLen) {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, ErrBlocked
	}
	return t.transport.RoundTrip(r)
}

func NewSafeClient(opt SafeClientOptions) *http.Client {
	if opt.MaxRedirects <= 0 {
		opt.MaxRedirects = 5
	}
	if opt.MaxURLLen <= 0 {
		opt.MaxURLLen = 4096
	}
	tr := &http.Transport{
		Proxy:                  nil,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return DialPublic(ctx, opt.Lookup, opt.Dial, opt.Timeout, network, addr)
		},
	}
	return &http.Client{
		Timeout:   opt.Timeout,
		Transport: safeTransport{tr, opt.MaxURLLen},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > opt.MaxRedirects || !ValidPublicURL(req.URL, opt.MaxURLLen) {
				return ErrBlocked
			}
			req.Header = make(http.Header)
			return nil
		},
	}
}
