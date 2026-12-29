package netutil

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestPublicTargets(t *testing.T) {
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !IsPublicIP(net.ParseIP(ip)) {
			t.Error(ip)
		}
	}
	for _, ip := range []string{"0.0.0.0", "::", "127.0.0.1", "::1", "::ffff:127.0.0.1", "10.0.0.1",
		"172.16.0.1", "192.168.1.1", "100.64.0.1", "169.254.169.254", "fe80::1", "fc00::1",
		"192.0.2.1", "198.18.0.1", "203.0.113.1", "224.0.0.1", "240.0.0.1", "2001:db8::1", "2002::1", "3fff::1"} {
		if IsPublicIP(net.ParseIP(ip)) {
			t.Error(ip)
		}
	}
	for _, raw := range []string{"file:///etc/passwd", "http://a:b@example.com", "http://example.com:81",
		"http://localhost", "http://a.localhost.", "http://x.internal", "http://x.local", "http://x.lan", "http://a.home.arpa",
		"http://127.1", "http://0x7f000001", "http://0177.0.0.1", "http://a..com", "http://8.8.8.8/%0a"} {
		u, err := url.Parse(raw)
		if err != nil || ValidPublicURL(u, 4096) {
			t.Error(raw, err)
		}
	}
	u, _ := url.Parse("https://EXAMPLE.org.:443/a")
	if HostKey(u) != "example.org" || !ValidPublicURL(u, len(u.String())) || ValidPublicURL(u, len(u.String())-1) {
		t.Fatal(u)
	}
}

func TestSafeClientDNSAndRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "cdn.example.org" {
			t.Error(r.Host)
		}
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/next", 302)
			return
		}
		if r.Header.Get("Authorization")+r.Header.Get("Cookie")+r.Header.Get("Referer") != "" {
			t.Error("sensitive redirect headers")
		}
		http.Redirect(w, r, "http://169.254.169.254/latest", 302)
	}))
	defer srv.Close()
	opt := SafeClientOptions{
		Timeout: 3 * time.Second,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "8.8.8.8:80" {
				return nil, errors.New("unexpected dial")
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}
	req, _ := http.NewRequest("GET", "http://cdn.example.org/", nil)
	req.Header.Set("Authorization", "secret")
	req.Header.Set("Cookie", "x=secret")
	if _, err := NewSafeClient(opt).Do(req); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	opt.Lookup = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("10.0.0.1")}}, nil
	}
	if _, err := ResolvePublic(context.Background(), opt.Lookup, "cdn.example.org"); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
}

func TestRedirectAndFirstHopLimits(t *testing.T) {
	client := NewSafeClient(SafeClientOptions{MaxURLLen: 20})
	req, _ := http.NewRequest("GET", "https://example.org/", nil)
	if err := client.CheckRedirect(req, make([]*http.Request, 5)); err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(req, make([]*http.Request, 6)); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	for _, raw := range []string{"https://example.org/a", "https://me@example.org/", "http://a.local/"} {
		if _, err := client.Get(raw); !errors.Is(err, ErrBlocked) {
			t.Fatal(raw, err)
		}
	}
}
