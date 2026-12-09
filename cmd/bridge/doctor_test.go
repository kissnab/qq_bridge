package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

func boolPtr(v bool) *bool { return &v }

// TestRedactProxyURL 回归 C08：验证带凭证代理 URL 脱敏输出，不含用户名或密码。
func TestRedactProxyURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		forbids []string
	}{
		{"direct", "direct", nil},
		{"inherit", "inherit", nil},
		{"http://127.0.0.1:10808", "http://127.0.0.1:10808", nil},
		{"http://alice:s3cr3t@proxy.example.com:8080", "http://***@proxy.example.com:8080", []string{"alice", "s3cr3t"}},
		{"socks5h://bob:p@ss@127.0.0.1:1080", "socks5h://***@127.0.0.1:1080", []string{"bob", "p@ss"}},
		{"socks5://useronly@127.0.0.1:1080", "socks5://***@127.0.0.1:1080", []string{"useronly"}},
	}
	for _, tc := range cases {
		got := redactProxyURL(tc.in)
		if got != tc.want {
			t.Fatalf("redactProxyURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for _, bad := range tc.forbids {
			if strings.Contains(got, bad) {
				t.Fatalf("redactProxyURL(%q) leaked %q: %q", tc.in, bad, got)
			}
		}
	}
}

// TestResolveDoctorDigestTargetHotSwitch 回归 C09：
// 配置 digest_provider="api:b"（无显式 digest_model），热切换到 api:b 并修改 /brain model digest 为 m-b-override 后，
// 验证 doctor（在线与离线）均与 wake.ResolveDigestTarget 及 /brain status 一致。
func TestResolveDoctorDigestTargetHotSwitch(t *testing.T) {
	cfg := config.Defaults()
	cfg.Brain.Provider = "claude"
	cfg.Brain.DigestProvider = "api:b"
	cfg.Brain.API = map[string]config.APIBrainConfig{
		"b": {
			Dialect:     "deepseek",
			BaseURL:     "https://b.example/v1",
			AllowProd:   boolPtr(true),
			ModelChat:   "m-b-chat",
			ModelDigest: "m-b-default",
		},
	}

	dbPath := filepath.Join(t.TempDir(), "bridge.db")
	db, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Write(context.Background(), func(tx *store.Tx) error {
		return store.Insert(context.Background(), tx, &store.BrainRuntime{
			ID:           1,
			Provider:     "api:b",
			Gen:          3,
			ModelChat:    "m-b-chat",
			ModelChatLow: "m-b-chat",
			ModelDigest:  "m-b-override",
			ModelCheck:   "m-b-chat",
			UpdatedBy:    "test",
			UpdatedAt:    time.Now(),
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	snap := wake.RuntimeSnapshot{
		Provider:     "api:b",
		Gen:          3,
		ModelChat:    "m-b-chat",
		ModelChatLow: "m-b-chat",
		ModelDigest:  "m-b-override",
		ModelCheck:   "m-b-chat",
	}
	want := wake.ResolveDigestTarget(snap, cfg)
	if want.Provider != "api:b" || want.Model != "m-b-override" || want.Independent {
		t.Fatalf("unexpected ResolveDigestTarget: %+v", want)
	}

	// 1) 在线路径：复用控制接口返回的运行时概要目标
	var online ops.Status
	online.Brain.Provider = snap.Provider
	online.Brain.DigestProvider = want.Provider
	online.Brain.DigestModel = want.Model
	online.Brain.DigestIndependent = want.Independent
	gotOnline := resolveDoctorDigestTarget(cfg, &online, "")
	if gotOnline != want {
		t.Fatalf("online doctor target = %+v, want %+v", gotOnline, want)
	}

	// 2) 离线路径：从只读数据库读取 brain_runtime 复用 wake.ResolveDigestTarget
	gotOffline := resolveDoctorDigestTarget(cfg, nil, dbPath)
	if gotOffline != want {
		t.Fatalf("offline doctor target = %+v, want %+v", gotOffline, want)
	}
}
