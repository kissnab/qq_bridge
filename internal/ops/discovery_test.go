package ops

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func TestDiscoveryOutputLimit(t *testing.T) {
	var out limitedOutput
	src := io.LimitReader(strings.NewReader(strings.Repeat("x", discoveryLimit+1)), discoveryLimit+1)
	if n, err := io.Copy(&out, src); err == nil || n > discoveryLimit {
		t.Fatalf("oversized agy output accepted: n=%d err=%v", n, err)
	}
}

func TestDiscoveryURLAndRedirectIsolation(t *testing.T) {
	headers := make(chan string, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		if r.URL.Path == "/old/models" {
			http.Redirect(w, r, "/new/models", 302)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"manual"},{"id":"secret"},{"id":"x","name":"secret"}]}`)
	}))
	defer upstream.Close()
	cfg := config.Defaults()
	cfg.Brain.API = map[string]config.APIBrainConfig{"a": {
		BaseURL: upstream.URL+"/old", Proxy: "direct", APIKeyEnv: "MODEL_KEY", Models: []string{"manual"},
	}}
	sec := config.Secrets{APIKeys: map[string]config.Secret{"MODEL_KEY": config.NewSecret("secret")}}
	r := DiscoveryRequest{Connection: "api:a", BaseURL: upstream.URL+"/new", Proxy: "direct", AllowLAN: true}
	if models := discoverAPI(context.Background(), cfg, sec, r); len(models) == 0 || <-headers != "" {
		t.Fatal("old credential sent to new URL")
	}
	r.Key = "replacement"
	if models := discoverAPI(context.Background(), cfg, sec, r); len(models) == 0 || <-headers != "Bearer replacement" {
		t.Fatal("inline key missing")
	}
	r.Key, r.BaseURL = "", ""
	if models := discoverAPI(context.Background(), cfg, sec, r); len(models) != 0 || <-headers != "Bearer secret" || len(headers) != 0 {
		t.Fatal("redirect followed")
	}
	if cfg.Brain.API["a"].Models[0] != "manual" {
		t.Fatal("manual list overwritten")
	}
}

func TestDiscoveryAgyMutexAndWhitelist(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(`#!/bin/sh
[ "$1" = models ] || exit 1
echo running > "$HOME/started"
while [ ! -f "$HOME/release" ]; do /bin/sleep 0.02; done
echo "gemini-test Example"
`), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rt := wake.NewRuntimeStore(db, config.Defaults(), nil, nil, nil, nil)
	if err := rt.Init(ctx); err != nil {
		t.Fatal(err)
	}
	probe := NewDiscovery(rt, dir)
	if probe(ctx, `{"provider":"antigravity","bin":"sh"}`).OK || probe(ctx, `{"provider":"api","api_key_env":"WEBUI_TOKEN"}`).OK {
		t.Fatal("unexpected parameters accepted")
	}
	const req = `{"provider":"antigravity"}`
	done := make(chan DiscoveryResult, 1)
	go func() { done <- probe(ctx, req) }()
	deadline := time.Now().Add(3*time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agy not started")
		}
		time.Sleep(10*time.Millisecond)
	}
	if probe(ctx, req).OK {
		t.Error("concurrent agy accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if result := <-done; !result.OK || len(result.Models) != 1 || result.Models[0].ID != "gemini-test" {
		t.Fatal(result)
	}
}
