// Package app 把各模块组装成一个运行中的 bridge。main 和端到端测试用同一套组装。
package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/output"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Paths 是数据目录下的固定路径（00 §4.1）。
type Paths struct {
	Data, Run, DB, Sock, Lock, Status string
}

// PathsFor 返回配置对应的路径。
func PathsFor(cfg config.Config) Paths {
	run := filepath.Join(cfg.Paths.Data, "run")
	return Paths{Data: cfg.Paths.Data, Run: run, DB: filepath.Join(cfg.Paths.Data, "agent.db"), Sock: filepath.Join(run, "ctl.sock"),
		Lock: filepath.Join(run, "bridge.lock"), Status: filepath.Join(cfg.Paths.Data, "status.json")}
}

// ClientOptions 把配置转为通道的选项。
func ClientOptions(cfg config.Config, sec config.Secrets) onebot.Options {
	o := cfg.OneBot
	return onebot.Options{URL: o.URL, Token: sec.OneBotToken.Value(), SelfQQ: cfg.Identity.SelfQQ, ActionTimeout: o.ActionTimeout.Duration,
		HeartbeatMisses: o.HeartbeatMisses, ReconnectMin: o.ReconnectMin.Duration, ReconnectMax: o.ReconnectMax.Duration,
		ReconnectMaxOffline: o.ReconnectMaxOffline.Duration, FrameLimit: o.FrameLimitMB << 20, PreauthBuffer: o.PreauthBuffer,
		LateResponseKeep: 5 * time.Minute}
}

// App 是组装好的 bridge。
type App struct {
	Cfg     config.Config
	Paths   Paths
	DB      *store.DB
	Client  *onebot.Client
	Ingest  *ingest.Processor
	Sender  *output.Sender
	Alerter *ops.Alerter
	Status  *ops.StatusWriter
	Ops     *ops.Ops
	log     *slog.Logger

	downSince atomic.Int64
}

// Build 打开数据库并组装各模块。调用方负责单实例锁。
func Build(ctx context.Context, cfg config.Config, sec config.Secrets, log *slog.Logger) (*App, error) {
	if log == nil {
		log = slog.Default()
	}
	p := PathsFor(cfg)
	if err := os.MkdirAll(p.Run, 0o700); err != nil {
		return nil, err
	}
	db, err := store.Open(ctx, p.DB)
	if err != nil {
		return nil, err
	}
	a := &App{Cfg: cfg, Paths: p, DB: db, log: log}
	id := cfg.IdentityInfo()
	a.Client = onebot.New(ClientOptions(cfg, sec), onebot.Hooks{
		OnState:    a.onState,
		OnOnline:   func(ctx context.Context) { a.Ingest.BackfillAll(ctx) },
		OnOversize: func(n int) { a.Ingest.Rejected(context.Background(), "INGEST_FRAME_TOO_LARGE", n) },
		OnBadFrame: func(n int) { a.Ingest.Rejected(context.Background(), "INGEST_DECODE_FAILED", n) },
	}, log)
	a.Ingest = ingest.New(ingest.Deps{DB: db, Channel: a.Client, Identity: id, Config: cfg, Log: log})
	a.Sender = output.New(db, a.Client, a.Ingest, id, cfg, nil, log)
	a.Ingest.SetHooks(a.Sender, a.Sender)
	a.Alerter = ops.NewAlerter(db, a.Sender, nil, log)
	a.Ingest.SetAlerts(a.Alerter)
	a.Status = ops.NewStatusWriter(db, p.Status, nil, log)
	a.Ops = ops.New(db, a.Ingest, a.Alerter, a.Sender, a.Status, id, cfg, nil, log)
	a.Ingest.SetCommands(a.Ops)
	if err := a.Ingest.EnsureMaintainerChat(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err := a.Sender.Recover(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return a, nil
}

func (a *App) onState(s onebot.State, reason string) {
	ctx := context.Background()
	now := time.Now()
	code := core.ReasonCode("CHANNEL_DOWN")
	switch s {
	case onebot.StateConnecting:
		return
	case onebot.StateOnline:
		code = "CHANNEL_ONLINE"
	case onebot.StateAuthFailed:
		code = "CHANNEL_AUTH_FAILED"
	case onebot.StateWrongAccount:
		code = "CHANNEL_WRONG_ACCOUNT"
	case onebot.StateAccountOffline:
		code = "CHANNEL_ACCOUNT_OFFLINE"
	}
	err := a.DB.Write(ctx, func(tx *store.Tx) error {
		if err := tx.SetChannelState(ctx, string(s), now, reason, s == onebot.StateOnline); err != nil {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{Module: "01", SubjectType: "channel", SubjectID: "onebot", Outcome: string(s), Reason: code,
			Detail: map[string]any{"reason": reason}})
	})
	if err != nil {
		a.log.Error("记录通道状态失败", "err", err)
	}
	a.log.Info("通道状态", "module", "01", "state", s, "reason", reason)
	switch s {
	case onebot.StateOnline:
		a.downSince.Store(0)
		for _, k := range []string{"channel_auth_failed", "channel_wrong_account", "channel_account_offline", "channel_down"} {
			a.Alerter.Resolve(ctx, k)
		}
	case onebot.StateAuthFailed, onebot.StateWrongAccount, onebot.StateAccountOffline:
		a.Alerter.Open(ctx, "channel_"+string(s), "channel_"+string(s), "urgent", map[string]any{"reason_code": string(code)})
	case onebot.StateDisconnected:
		a.downSince.CompareAndSwap(0, now.UnixMilli())
	}
}

// Run 启动各循环并处理事件，直到 ctx 取消。
func (a *App) Run(ctx context.Context) {
	go a.Client.Run(ctx)
	go a.Sender.Run(ctx)
	go a.Status.Run(ctx, a.Cfg.Ops.StatusInterval.Duration)
	go a.Ingest.RunResync(ctx, 10*time.Second)
	go func() {
		if err := a.Ops.ServeCtl(ctx, a.Paths.Sock, a.Status); err != nil {
			a.log.Error("本机控制接口启动失败", "err", err)
		}
	}()
	go a.watchDown(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-a.Client.Events():
			a.Ingest.Handle(ctx, ev)
		}
	}
}

// watchDown：断开超过 5 分钟告警（01 §2.3）。
func (a *App) watchDown(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			since := a.downSince.Load()
			if since != 0 && time.Since(time.UnixMilli(since)) > a.Cfg.OneBot.DownAlertAfter.Duration && a.Client.State() == onebot.StateDisconnected {
				a.Alerter.Open(ctx, "channel_down", "channel_down", "normal", nil)
			}
		}
	}
}

// Close 关闭数据库。
func (a *App) Close() error { return a.DB.Close() }
