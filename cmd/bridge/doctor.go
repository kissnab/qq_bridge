package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/ops"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

type check struct {
	name string
	ok   bool
	warn bool
	msg  string
}

// doctor 是自检（12 §5）。在线时经控制接口取得运行中进程的状态，不另开 OneBot 连接、不写库；
// 离线时先取得单实例锁，临时连接 NapCat 检查后关闭。两种方式都只报告、不修复。
func doctor(cfgPath, envPath string) int {
	var cs []check
	add := func(name string, err error, warnOnly bool) {
		c := check{name: name, ok: err == nil, warn: warnOnly}
		if err != nil {
			c.msg = err.Error()
		}
		cs = append(cs, c)
	}
	defer func() {
		failed := 0
		for _, c := range cs {
			mark := "通过"
			if !c.ok && c.warn {
				mark = "警告"
			} else if !c.ok {
				mark = "失败"
				failed++
			}
			fmt.Printf("[%s] %s", mark, c.name)
			if c.msg != "" {
				fmt.Printf("：%s", c.msg)
			}
			fmt.Println()
		}
		if failed > 0 {
			os.Exit(1)
		}
	}()

	add("环境中没有 ANTHROPIC_API_KEY", config.CheckEnvironment(), false)
	cfg, sec, _, err := config.NewPair(cfgPath, envPath).Load("")
	add("配置与凭证文件", err, false)
	if err != nil {
		return 1
	}
	data, runDir, dbPath, sock, lockPath, _ := paths(cfg)
	var onlineStatus *ops.Status
	if resp, oerr := ops.CallCtl(sock, []string{"__status"}, 5*time.Second); oerr == nil && resp.Status != nil {
		onlineStatus = resp.Status
	}

	if err == nil && !sec.OneBotToken.Present() {
		err = errors.New("缺少 ONEBOT_TOKEN")
	}
	add("凭证文件（只检查有没有，不显示值）", err, false)
	if err == nil {
		activeProv := cfg.Brain.Provider
		if cfg.Brain.Roles.IsExplicit() {
			activeProv = cfg.Brain.Roles.Chat.Provider
		}
		if onlineStatus != nil && onlineStatus.Brain.Provider != "" {
			activeProv = onlineStatus.Brain.Provider
		}
		prof, ok := cfg.BrainProfileFor(activeProv)
		if !ok || prof.Provider == "claude" {
			var terr error
			if !sec.ClaudeToken.Present() {
				terr = errors.New("缺少 CLAUDE_CODE_OAUTH_TOKEN（Claude 驱动需要）")
			} else if sec.ClaudeIssuedAt == "" {
				terr = errors.New("没有 CLAUDE_TOKEN_ISSUED_AT，无法提醒续期")
			} else if t, perr := time.Parse("2006-01-02", sec.ClaudeIssuedAt); perr != nil {
				terr = fmt.Errorf("CLAUDE_TOKEN_ISSUED_AT 格式不对，应为 YYYY-MM-DD")
			} else if left := time.Until(t.AddDate(1, 0, 0)); left < 30*24*time.Hour {
				terr = fmt.Errorf("订阅令牌约 %d 天后到期", int(left.Hours()/24))
			}
			add("Claude 订阅令牌", terr, true)
		} else {
			var berr error
			if !prof.AllowProd {
				berr = errors.New("allow_prod=false")
			} else if name, ok := strings.CutPrefix(prof.Provider, "api:"); ok {
				if ac, exists := cfg.Brain.API[name]; exists && ac.APIKeyEnv != "" && !sec.APIKey(ac.APIKeyEnv).Present() {
					berr = fmt.Errorf("缺少 %s", ac.APIKeyEnv)
				}
			}
			add("当前大脑驱动："+prof.Provider, berr, true)
		}
		if cfg.Brain.DigestProvider != "" || (onlineStatus != nil && onlineStatus.Brain.DigestProvider != "") {
			dt := resolveDoctorDigestTarget(cfg, onlineStatus, dbPath)
			var derr error
			if dprof, ok := cfg.BrainProfileFor(dt.Provider); !ok {
				derr = errors.New("未定义")
			} else if !dprof.AllowProd {
				derr = errors.New("allow_prod=false")
			} else if name, ok := strings.CutPrefix(dprof.Provider, "api:"); ok {
				if ac, exists := cfg.Brain.API[name]; exists && ac.APIKeyEnv != "" && !sec.APIKey(ac.APIKeyEnv).Present() {
					derr = fmt.Errorf("缺少 %s", ac.APIKeyEnv)
				}
			}
			label := "概要驱动"
			if dt.Independent {
				label = "独立概要驱动"
			}
			add(fmt.Sprintf("%s：%s -> %s", label, dt.Provider, dt.Model), derr, true)
		}
		for _, name := range cfg.APINames() {
			ac := cfg.Brain.API[name]
			var aerr error
			if ac.APIKeyEnv != "" && !sec.APIKey(ac.APIKeyEnv).Present() {
				aerr = fmt.Errorf("缺少 %s", ac.APIKeyEnv)
			}
			add(fmt.Sprintf("API 端点 api:%s（dialect=%s proxy=%s allow_prod=%v）", name, ac.Dialect, redactProxyURL(ac.Proxy), ac.AllowProd != nil && *ac.AllowProd), aerr, true)
		}
	}
	add("数据目录可写", writable(data), false)
	add("剩余空间大于 2 GB", freeSpace(data, 2<<30), true)

	// 在线：bridge 正在运行
	if onlineStatus != nil {
		s := onlineStatus
		add("运行方式：在线（经控制接口，不另开连接）", nil, false)
		var cerr error
		if s.Channel.State != string(onebot.StateOnline) {
			cerr = fmt.Errorf("通道状态 %s %s", s.Channel.State, s.Channel.Reason)
		}
		add("NapCat 连接、认证和账号", cerr, false)
		var aerr error
		if s.Alerts.Open > 0 {
			aerr = fmt.Errorf("%d 条未解决的告警：%v", s.Alerts.Open, s.Alerts.Types)
		}
		add("告警", aerr, true)
		if s.Brain.Provider != "" {
			add(fmt.Sprintf("大脑：%s（gen=%d 状态=%s 模型=%s）", s.Brain.Provider, s.Brain.Gen, s.Brain.State, s.Brain.ModelChat), nil, false)
		}
		add(fmt.Sprintf("数据库版本 %d，程序 %d", s.Versions.Schema, store.LatestVersion()), nil, false)
		return 0
	}

	// 离线：先取得单实例锁，检查期间 bridge 无法启动
	_ = os.MkdirAll(runDir, 0o700)
	lock, err := lockFile(lockPath)
	if err != nil {
		add("运行方式", errors.New("bridge 似乎在运行，但控制接口没有响应"), false)
		return 1
	}
	defer lock.Close()
	add("运行方式：离线（已取得单实例锁）", nil, false)
	if _, err := os.Stat(dbPath); err == nil {
		ctx := context.Background()
		db, err := store.OpenReadOnly(ctx, dbPath)
		if err == nil {
			v, verr := db.SchemaVersion(ctx)
			if verr == nil && v > store.LatestVersion() {
				verr = fmt.Errorf("数据库版本 %d 高于程序 %d", v, store.LatestVersion())
			}
			add("数据库版本", verr, false)
			db.Close()
		} else {
			add("数据库", err, false)
		}
	} else {
		add("数据库", errors.New("还没有创建，第一次运行时会创建"), true)
	}
	if sec.OneBotToken.Present() {
		add("NapCat 连接、认证和账号（临时连接）", probeOneBot(cfg, sec), false)
	}
	return 0
}

func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

func freeSpace(dir string, min uint64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(filepath.Clean(dir), &st); err != nil {
		return err
	}
	free := st.Bavail * uint64(st.Bsize)
	if free < min {
		return fmt.Errorf("只剩 %.1f GB", float64(free)/(1<<30))
	}
	return nil
}

// probeOneBot 做一次临时连接：认证、核对账号后立即关闭（12 §5）。
func probeOneBot(cfg config.Config, sec config.Secrets) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result := make(chan error, 1)
	opt := clientOptions(cfg, sec)
	opt.ReconnectMin, opt.ReconnectMax, opt.ReconnectMaxOffline = time.Hour, time.Hour, time.Hour
	send := func(err error) {
		select {
		case result <- err:
		default:
		}
	}
	c := onebot.New(opt, onebot.Hooks{OnState: func(s onebot.State, reason string) {
		switch s {
		case onebot.StateOnline:
			send(nil)
		case onebot.StateAuthFailed:
			send(errors.New("令牌错误"))
		case onebot.StateWrongAccount:
			send(errors.New("登录的不是配置中的账号"))
		case onebot.StateAccountOffline:
			send(errors.New("账号离线"))
		case onebot.StateDisconnected:
			send(fmt.Errorf("连接不上：%s（NapCat 可能在等待扫码，或者登录服务还没就绪）", reason))
		}
	}}, nil)
	go c.Run(ctx)
	select {
	case err := <-result:
		cancel()
		return err
	case <-ctx.Done():
		return errors.New("超时")
	}
}

// redactProxyURL 对代理 URL 中的用户名/密码做脱敏展示，避免把凭证打印到终端或诊断日志（C08）。
func redactProxyURL(raw string) string {
	s := strings.TrimSpace(raw)
	switch s {
	case "", "direct", "inherit":
		return s
	}
	u, err := url.Parse(s)
	if err != nil {
		if idx := strings.LastIndex(s, "@"); idx >= 0 {
			return "***@" + s[idx+1:]
		}
		return s
	}
	if u.User == nil {
		return s
	}
	u2 := *u
	u2.User = nil
	rendered := u2.String()
	if u2.Scheme != "" {
		prefix := u2.Scheme + "://"
		if strings.HasPrefix(rendered, prefix) {
			return prefix + "***@" + strings.TrimPrefix(rendered, prefix)
		}
	}
	return "***@" + rendered
}

// resolveDoctorDigestTarget 复用运行时生效目标（在线优先用控制接口返回值，离线从 brain_runtime 表恢复，
// 无库时回退静态配置），保证 doctor 与 /brain status 及实际概要请求一致（C09）。
func resolveDoctorDigestTarget(cfg config.Config, online *ops.Status, dbPath string) wake.DigestTarget {
	if online != nil && online.Brain.DigestProvider != "" {
		return wake.DigestTarget{
			Provider:    online.Brain.DigestProvider,
			Model:       online.Brain.DigestModel,
			Independent: online.Brain.DigestIndependent,
		}
	}
	if cfg.Brain.Roles.IsExplicit() {
		return wake.ResolveDigestTarget(wake.RuntimeSnapshot{}, cfg)
	}
	if dbPath != "" {
		if _, err := os.Stat(dbPath); err == nil {
			ctx := context.Background()
			if db, err := store.OpenReadOnly(ctx, dbPath); err == nil {
				defer db.Close()
				if cur, ok, err := store.Get[store.BrainRuntime](ctx, db, "id = 1"); err == nil && ok {
					snap := wake.RuntimeSnapshot{
						Provider:     cur.Provider,
						Gen:          cur.Gen,
						ModelChat:    cur.ModelChat,
						ModelChatLow: cur.ModelChatLow,
						ModelDigest:  cur.ModelDigest,
						ModelCheck:   cur.ModelCheck,
					}
					return wake.ResolveDigestTarget(snap, cfg)
				}
			}
		}
	}
	prof, ok := cfg.BrainProfileFor(cfg.Brain.Provider)
	if !ok {
		prof, _ = cfg.BrainProfileFor("claude")
	}
	snap := wake.RuntimeSnapshot{
		Provider:     prof.Provider,
		Gen:          1,
		ModelChat:    prof.ModelChat,
		ModelChatLow: prof.ModelChatLow,
		ModelDigest:  prof.ModelDigest,
		ModelCheck:   prof.ModelCheck,
	}
	return wake.ResolveDigestTarget(snap, cfg)
}
