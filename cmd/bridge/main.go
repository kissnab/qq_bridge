// bridge 是 QQ 拟人 Agent 的桥接程序。子命令：run、ctl、doctor（00 §2、12 §2.3、§5）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/kissnab/claude_bridge/internal/app"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/ops"
)

func usage() {
	fmt.Fprintln(os.Stderr, `用法：
  bridge run    [-config config.toml] [-env .env]   运行
  bridge ctl    [-config config.toml] <命令> [参数]  把命令交给运行中的 bridge（12 §2.3）
  bridge doctor [-config config.toml] [-env .env]   自检（12 §5）
  bridge health [-config config.toml]               容器健康检查：状态文件 2 分钟内更新过（12 §4.1）`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	sub, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	cfgPath := fs.String("config", "config.toml", "配置文件")
	envPath := fs.String("env", ".env", "凭证文件")
	_ = fs.Parse(args)
	var err error
	switch sub {
	case "run":
		err = run(*cfgPath, *envPath)
	case "ctl":
		err = ctl(*cfgPath, fs.Args())
	case "doctor":
		os.Exit(doctor(*cfgPath, *envPath))
	case "health":
		os.Exit(health(*cfgPath))
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}

func paths(cfg config.Config) (data, run, db, sock, lock, status string) {
	p := app.PathsFor(cfg)
	return p.Data, p.Run, p.DB, p.Sock, p.Lock, p.Status
}

func loadConfig(path string) (config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return cfg, err
	}
	loc, err := time.LoadLocation(cfg.Identity.Timezone)
	if err != nil {
		return cfg, err
	}
	time.Local = loc // 作息和“每天”按配置的时区计算，不依赖容器时区（00 §3.4）
	return cfg, nil
}

// lockFile 取得单实例锁（12 §5：两个连接会漏事件，E08）。
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("已有一个 bridge 在运行（单实例锁）")
	}
	return f, nil
}

func clientOptions(cfg config.Config, sec config.Secrets) onebot.Options {
	return app.ClientOptions(cfg, sec)
}

func run(cfgPath, envPath string) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)
	if err := config.CheckEnvironment(); err != nil {
		return err
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	sec, err := config.LoadEnv(envPath)
	if err != nil {
		return err
	}
	if !sec.OneBotToken.Present() {
		return errors.New(".env 中缺少 ONEBOT_TOKEN")
	}
	p := app.PathsFor(cfg)
	if err := os.MkdirAll(p.Run, 0o700); err != nil {
		return err
	}
	lock, err := lockFile(p.Lock)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	a, err := app.Build(ctx, cfg, sec, log)
	if err != nil {
		return err
	}
	defer a.Close()
	log.Info("bridge 已启动", "version", ops.Version)
	a.Run(ctx)
	log.Info("正在停止")
	time.Sleep(200 * time.Millisecond)
	return nil
}

func ctl(cfgPath string, args []string) error {
	if len(args) == 0 {
		return errors.New("需要一个命令，例如：bridge ctl status")
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	_, _, _, sock, _, _ := paths(cfg)
	args[0] = strings.TrimPrefix(args[0], "/")
	resp, err := ops.CallCtl(sock, args, 10*time.Minute)
	if err != nil {
		return fmt.Errorf("无法连接运行中的 bridge（%v）。bridge 没有运行时，用 bridge doctor 检查", err)
	}
	fmt.Println(resp.Text)
	return nil
}

// health 用于容器的健康检查：状态文件的更新时间不超过 2 分钟（12 §4.1、§8.2）。
func health(cfgPath string) int {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	s, err := ops.ReadStatusFile(app.PathsFor(cfg).Status)
	if err != nil || time.Since(s.UpdatedAt) > 2*time.Minute {
		fmt.Fprintln(os.Stderr, "状态文件不存在或已过期")
		return 1
	}
	return 0
}
