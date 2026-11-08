package ops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// WakeAdmin 是 03 提供给命令的操作（03 §12）。
type WakeAdmin interface {
	Pause(ctx context.Context, until time.Time, by string) error
	Resume(ctx context.Context, by string) error
	Mute(ctx context.Context, chat core.ChatKey, until time.Time) error
	ResetSession(ctx context.Context, chat core.ChatKey, by string) (int, error)
}

// parseDur 接受 30m、2h、1d；为空时返回 0（表示一直到手动恢复）。
func parseDur(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		return time.Duration(n) * 24 * time.Hour, err
	}
	return time.ParseDuration(s)
}

func (o *Ops) until(arg string) (time.Time, string, error) {
	d, err := parseDur(arg)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("时长格式不对，例如 30m、2h、1d")
	}
	if d == 0 {
		return wake.Forever, "直到手动恢复", nil
	}
	t := o.clock.Now().Add(d)
	return t, "到 " + fmtTime(t), nil
}

// RegisterWake 注册 P1 中需要 03 的命令（12 §2.4）。
func (o *Ops) RegisterWake(w WakeAdmin) {
	by := func(r Request) string { return map[bool]string{true: "ctl", false: "qq"}[r.Entry == EntryLocal] }
	o.Register(&Command{Name: "pause", Usage: "[时长]", Desc: "暂停所有需要模型的唤醒；消息照常保存", QQ: true, Local: true, Run: func(ctx context.Context, r Request) (string, error) {
		arg := ""
		if len(r.Args) > 0 {
			arg = r.Args[0]
		}
		t, desc, err := o.until(arg)
		if err != nil {
			return "", err
		}
		return "已暂停，" + desc, w.Pause(ctx, t, by(r))
	}})
	o.Register(&Command{Name: "resume", Desc: "解除暂停", QQ: true, Local: true, Run: func(ctx context.Context, r Request) (string, error) {
		return "已恢复", w.Resume(ctx, by(r))
	}})
	o.Register(&Command{Name: "mute", Usage: "<会话> [时长]", Desc: "会话静音：消息照常保存，她不会被叫", QQ: true, Local: true, Run: func(ctx context.Context, r Request) (string, error) {
		if len(r.Args) == 0 {
			return "用法：/mute <会话> [时长]", nil
		}
		k, err := o.resolveChat(ctx, r.Args[0])
		if err != nil {
			return "", err
		}
		arg := ""
		if len(r.Args) > 1 {
			arg = r.Args[1]
		}
		t, desc, err := o.until(arg)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("已静音 %s，%s", k, desc), w.Mute(ctx, k, t)
	}})
	o.Register(&Command{Name: "unmute", Usage: "<会话>", Desc: "解除静音", QQ: true, Local: true, Run: func(ctx context.Context, r Request) (string, error) {
		if len(r.Args) == 0 {
			return "用法：/unmute <会话>", nil
		}
		k, err := o.resolveChat(ctx, r.Args[0])
		if err != nil {
			return "", err
		}
		return "已解除静音 " + string(k), w.Mute(ctx, k, time.Time{})
	}})
	o.Register(&Command{Name: "reset", Usage: "<会话>|all", Desc: "关闭 Claude 会话，下次新建", QQ: true, Local: true,
		Confirm: func(r Request) bool { return len(r.Args) > 0 && r.Args[0] == "all" },
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/reset <会话>|all", nil
			}
			var k core.ChatKey
			if r.Args[0] != "all" {
				var err error
				if k, err = o.resolveChat(ctx, r.Args[0]); err != nil {
					return "", err
				}
			}
			n, err := w.ResetSession(ctx, k, by(r))
			return fmt.Sprintf("已关闭 %d 个会话", n), err
		}})
}

// RegisterCheck 注册 /check（12 §6.2、05 §6.4）。准入当场完成；QQ 中模型调用放到后台，结果用系统消息回复，不挡住消息处理。
func (o *Ops) RegisterCheck(start func(ctx context.Context) (*wake.CheckStart, error)) {
	o.Register(&Command{Name: "check", Desc: "认证检查：一次最小的模型调用，会花一点 Pro 额度", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			c, err := start(ctx)
			var refused wake.CheckRefused
			if errors.As(err, &refused) {
				return "没有检查：" + refused.Msg, nil
			}
			if err != nil {
				return "", err
			}
			if r.Entry == EntryLocal {
				return c.Run(ctx), nil
			}
			go func() {
				out := c.Run(ctx) // bridge 停止时取消，收尾仍会完成
				if _, err := o.notif.SendSystem(context.WithoutCancel(ctx), out); err != nil {
					o.log.Error("发送检查结果失败", "err", err)
				}
			}()
			return "开始检查，结果稍后发给你", nil
		}})
}

// RegisterRelations 注册本机命令 relations check（12 §2.4、§7.1）：检查关系网的全部文件。只在本机，因为原因中有文件名（QQ 号）。
func (o *Ops) RegisterRelations(check func() (int, []relations.Problem)) {
	o.Register(&Command{Name: "relations", Usage: "check", Desc: "检查关系网文件", Local: true,
		Run: func(_ context.Context, r Request) (string, error) {
			if len(r.Args) == 0 || r.Args[0] != "check" {
				return "用法：relations check", nil
			}
			n, ps := check()
			var b strings.Builder
			fmt.Fprintf(&b, "有效 %d 个，无效 %d 个", n, len(ps))
			for _, p := range ps {
				b.WriteString("\n" + p.Error())
			}
			return b.String(), nil
		}})
}
