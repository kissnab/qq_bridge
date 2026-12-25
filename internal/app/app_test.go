package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
)

const (
	selfQQ  = 10001
	maintQQ = 10002
	groupA  = 30001
	friend  = 20001
)

type env struct {
	t    *testing.T
	ctx  context.Context
	fake *fk.Fake
	a    *App
}

func start(t *testing.T) *env {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	// Unix 套接字路径有长度限制，用短目录
	dir, err := os.MkdirTemp("", "cb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data = dir
	cfg.OneBot.URL = f.URL()
	cfg.OneBot.ReconnectMin.Duration = 20 * time.Millisecond
	cfg.OneBot.ReconnectMax.Duration = 50 * time.Millisecond
	cfg.Ops.StatusInterval.Duration = 100 * time.Millisecond
	a, err := Build(ctx, cfg, config.Secrets{OneBotToken: config.NewSecret("tok"), ClaudeIssuedAt: time.Now().Format("2006-01-02")}, nil, WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); time.Sleep(100 * time.Millisecond); a.Close() })
	go a.Run(ctx)
	e := &env{t: t, ctx: ctx, fake: f, a: a}
	e.wait(func() bool { st, _, _, _ := a.DB.ChannelState(ctx); return st == "online" })
	return e
}

func (e *env) wait(cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatal("condition not met")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// 维护者发命令，回复经系统消息发出（AC-12-06）
func (e *env) command(text string) string {
	e.t.Helper()
	before := len(e.fake.Calls("send_private_msg"))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text(text)))
	var reply string
	e.wait(func() bool {
		calls := e.fake.Calls("send_private_msg")
		if len(calls) <= before {
			return false
		}
		b, _ := json.Marshal(calls[len(calls)-1].Params["message"])
		reply = string(b)
		return true
	})
	return reply
}

func TestCommandsEndToEnd(t *testing.T) {
	e := start(t)
	r := e.command("/status")
	if !strings.Contains(r, "通道：online") {
		t.Fatalf("status reply %s", r)
	}
	// 回复的回声标为系统消息；命令本身是 command：她都看不到
	e.wait(func() bool {
		ms, _ := e.a.DB.Messages(e.ctx, core.PrivateChat(maintQQ))
		return len(ms) == 2 && ms[1].Kind == core.KindSystem
	})
	ms, _ := e.a.DB.Messages(e.ctx, core.PrivateChat(maintQQ))
	if ms[0].Kind != core.KindCommand {
		t.Fatalf("command kind %s", ms[0].Kind)
	}

	// 未审核的群：/allow 之后才保存
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("之前")))
	time.Sleep(100 * time.Millisecond)
	r = e.command("/allow qq:g:30001")
	if !strings.Contains(r, "已准入") {
		t.Fatalf("allow %s", r)
	}
	// /deny 需要确认码（AC-12-26）
	r = e.command("/deny qq:g:30001")
	if !strings.Contains(r, "/confirm") {
		t.Fatalf("deny %s", r)
	}
	c, _, _ := e.a.DB.GetChat(e.ctx, core.GroupChat(groupA))
	if c.Status != store.ChatActive {
		t.Fatal("deny ran without confirm")
	}
	i := strings.Index(r, "/confirm ")
	code := r[i+9 : i+15]
	r = e.command("/confirm " + code)
	if !strings.Contains(r, "已停用") {
		t.Fatalf("confirm %s", r)
	}
	c, _, _ = e.a.DB.GetChat(e.ctx, core.GroupChat(groupA))
	if c.Status != store.ChatDisabled {
		t.Fatalf("status %s", c.Status)
	}
	// 普通好友发命令：不执行（AC-12-01）
	before := len(e.fake.Calls("send_private_msg"))
	e.fake.Push(e.fake.PrivateMessage(friend, "朋友", fk.Text("/status")))
	time.Sleep(200 * time.Millisecond)
	if len(e.fake.Calls("send_private_msg")) != before {
		t.Fatal("non-maintainer command executed")
	}
}

// AC-12-23：在线自检经控制接口，不另开连接；状态文件只有数字
func TestCtlAndStatusFile(t *testing.T) {
	e := start(t)
	resp, err := ops.CallCtl(e.a.Paths.Sock, []string{"__status"}, 2*time.Second)
	if err != nil || resp.Status == nil || resp.Status.Channel.State != "online" {
		t.Fatalf("ctl %+v %v", resp, err)
	}
	if n := e.fake.ActiveConnections(); n != 1 {
		t.Fatalf("connections %d", n)
	}
	resp, err = ops.CallCtl(e.a.Paths.Sock, []string{"chats"}, 2*time.Second)
	if err != nil || !strings.Contains(resp.Text, "qq:p:10002") {
		t.Fatalf("chats %+v %v", resp, err)
	}
	e.wait(func() bool {
		s, err := ops.ReadStatusFile(filepath.Join(e.a.Paths.Data, "status.json"))
		return err == nil && s.Channel.State == "online"
	})
	s, err := ops.ReadStatusFile(filepath.Join(e.a.Paths.Data, "status.json"))
	if err != nil || s.Channel.State != "online" || s.Chats.Active != 1 {
		t.Fatalf("status file %+v %v", s, err)
	}
	if s.Brain.Provider != "claude" || s.Brain.Gen != 1 || s.Brain.State != "healthy" {
		t.Fatalf("expected brain status in status.json, got %+v", s.Brain)
	}
}

func TestCtlBrainHotSwitch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	dir, err := os.MkdirTemp("", "cb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "fakeclaude.sh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data = dir
	cfg.OneBot.URL = f.URL()
	cfg.Brain.ClaudeBin = bin
	cfg.OneBot.ReconnectMin.Duration = 20 * time.Millisecond
	cfg.OneBot.ReconnectMax.Duration = 50 * time.Millisecond
	cfg.Ops.StatusInterval.Duration = 100 * time.Millisecond
	a, err := Build(ctx, cfg, config.Secrets{
		OneBotToken:    config.NewSecret("tok"),
		ClaudeToken:    config.NewSecret("oauth-tok"),
		ClaudeIssuedAt: time.Now().Format("2006-01-02"),
	}, nil, WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); time.Sleep(100 * time.Millisecond); a.Close() })
	go a.Run(ctx)
	e := &env{t: t, ctx: ctx, fake: f, a: a}
	e.wait(func() bool { st, _, _, _ := a.DB.ChannelState(ctx); return st == "online" })

	if resp, err := ops.CallCtl(e.a.Paths.Sock, []string{"brain", "model", "chat", "claude-sonnet-5-5"}, 2*time.Second); err != nil || !strings.Contains(resp.Text, "claude-sonnet-5-5") {
		t.Fatalf("brain model ctl %+v %v", resp, err)
	}
	if snap := e.a.Runtime.Snapshot(); snap.Gen != 2 || snap.ModelChat != "claude-sonnet-5-5" {
		t.Fatalf("expected runtime updated, got %+v", snap)
	}
	if resp, err := ops.CallCtl(e.a.Paths.Sock, []string{"brain", "reload", "--force"}, 2*time.Second); err != nil || !strings.Contains(resp.Text, "gen=3") {
		t.Fatalf("brain reload ctl %+v %v", resp, err)
	}
}

// 通道认证失败时告警；QQ 不可用，告警只留在状态中（AC-12-09 的基础）
func TestAuthFailedAlert(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := fk.New("right", selfQQ)
	defer f.Close()
	dir, _ := os.MkdirTemp("", "cb")
	defer os.RemoveAll(dir)
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data = dir
	cfg.OneBot.URL = f.URL()
	a, err := Build(ctx, cfg, config.Secrets{OneBotToken: config.NewSecret("wrong"), ClaudeIssuedAt: time.Now().Format("2006-01-02")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); time.Sleep(100 * time.Millisecond); a.Close() }()
	go a.Run(ctx)
	deadline := time.Now().Add(4 * time.Second)
	for {
		as, _ := a.DB.OpenAlerts(ctx)
		if len(as) == 1 && as[0].Type == "channel_auth_failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("alerts %+v", as)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// LLBot 掉 QQ 后 OneBot WS 仍连通，但心跳 status.online=false：
// bridge 应立刻切换为 account_offline、打开 channel_account_offline 告警、在 /status 显示原因，恢复后自动解除告警。
func TestAccountOfflineHeartbeatAlertLifecycle(t *testing.T) {
	e := start(t)

	// 推送 QQ 离线心跳
	e.fake.PushOnly(e.fake.Heartbeat(false, 30*time.Second))
	e.wait(func() bool {
		st, _, _, _ := e.a.DB.ChannelState(e.ctx)
		if st != "account_offline" {
			return false
		}
		as, _ := e.a.DB.OpenAlerts(e.ctx)
		for _, a := range as {
			if a.Type == "channel_account_offline" {
				return true
			}
		}
		return false
	})

	resp, err := ops.CallCtl(e.a.Paths.Sock, []string{"status"}, 2*time.Second)
	if err != nil || !strings.Contains(resp.Text, "通道：account_offline") || !strings.Contains(resp.Text, "status.online=false") {
		t.Fatalf("expected account_offline with reason in /status, got resp=%+v err=%v", resp, err)
	}

	// 推送 QQ 恢复在线心跳：状态回到 online 且告警自动解除
	e.fake.PushOnly(e.fake.Heartbeat(true, 30*time.Second))
	e.wait(func() bool {
		st, _, _, _ := e.a.DB.ChannelState(e.ctx)
		if st != "online" {
			return false
		}
		as, _ := e.a.DB.OpenAlerts(e.ctx)
		for _, a := range as {
			if a.Type == "channel_account_offline" {
				return false
			}
		}
		return true
	})
}

func TestRecoveryMissingDriverFails(t *testing.T) {
	e := start(t)
	if err := e.a.recoveryChecks().ProxyFor(e.ctx, "api:removed"); err == nil {
		t.Fatal("missing driver passed health check")
	}
}
