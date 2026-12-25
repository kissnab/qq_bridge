package ops

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/replay"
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
func (o *Ops) RegisterCheck(start func(ctx context.Context, args ...string) (*wake.CheckStart, error)) {
	o.Register(&Command{Name: "check", Usage: "[provider [model]]", Desc: "认证检查：一次最小的模型调用，会花一点 Pro 额度", QQ: true, Local: true,
		Run: func(_ context.Context, r Request) (string, error) {
			// 用工作层的上下文，并登记为后台工作：停止时不再开始新的检查，已开始的收尾之后 App.Run 才返回（评审 R1）。
			// 命令本身可能是从收尾层的事件处理进来的，不能用它的上下文
			wctx, done, ok := o.beginWork()
			if !ok {
				return "没有检查：bridge 正在停止", nil
			}
			c, err := start(wctx, r.Args...)
			var refused wake.CheckRefused
			if errors.As(err, &refused) {
				done()
				return "没有检查：" + refused.Msg, nil
			}
			if err != nil {
				done()
				return "", err
			}
			if r.Entry == EntryLocal {
				defer done()
				return c.Run(wctx), nil
			}
			go func() {
				defer done()
				out := c.Run(wctx) // 停止时取消，收尾仍会完成
				if _, err := o.notif.SendSystem(context.WithoutCancel(wctx), out); err != nil {
					o.log.Error("发送检查结果失败", "err", err)
				}
			}()
			return "开始检查（" + c.Target() + "），结果稍后发给你", nil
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

// Replay 是 11 提供给命令的操作。
type Replay interface {
	Start(ctx context.Context, name string) (string, error)
	End(ctx context.Context) (string, error)
	List(ctx context.Context) (string, error)
	Show(ctx context.Context, id string) (string, error)
	Alias(ctx context.Context, id, name, alias string) (string, error)
	Approve(ctx context.Context, id string) (string, error)
	Delete(ctx context.Context, id string) (string, error)
	Point(ctx context.Context, id string, seq int, del bool) (string, error)
	FromChat(ctx context.Context, chat core.ChatKey, from, to time.Time, name string) (string, error)
	StartRun(ctx context.Context, samples, cands, points []string, opt replay.RunOptions) (string, error)
	Runs(ctx context.Context) (string, error)
	Export(ctx context.Context, rpl string) (string, error)
	ImportScores(ctx context.Context, rpl, path string) (string, error)
	Report(ctx context.Context, rpl string) (string, error)
}

// RegisterReplay 注册 /sample 和 /replay（11 §3、§5、§6）。QQ 中只能开始和结束导入、列出、看汇总；
// 会显示内容的（show、from-chat、export 等）只在本机（概要设计 §3.14、AC-11-06）。
func (o *Ops) RegisterReplay(rp Replay) {
	localOnly := func(r Request, sub string) error {
		if r.Entry != EntryLocal {
			return fmt.Errorf("%s 只能在本机用（./ctl …），因为会显示内容", sub)
		}
		return nil
	}
	o.Register(&Command{Name: "sample", Usage: "start <名字>|end|list；本机：show|alias|approve|delete|point|from-chat", Desc: "回放样例", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/sample start <名字>、/sample end、/sample list；本机还有 show <样例>、alias <样例> <名字> <代号>、approve <样例>、delete <样例>、point <样例> <序号> [del]、from-chat <会话> <开始> <结束>（时间写成 2026-11-08T14:00）", nil
			}
			sub, a := r.Args[0], r.Args[1:]
			arg := func(i int) string {
				if i < len(a) {
					return a[i]
				}
				return ""
			}
			switch sub {
			case "start":
				if r.Entry != EntryQQ {
					return "", errors.New("导入要在维护者的 QQ 私聊中进行：开始后把合并转发发给她")
				}
				id, err := rp.Start(ctx, strings.Join(a, " "))
				if err != nil {
					return "", err
				}
				return "开始导入样例 " + id + "。把合并转发发过来，完成后发 /sample end（30 分钟没有新的转发会自动结束）", nil
			case "end":
				return rp.End(ctx)
			case "list":
				return rp.List(ctx)
			}
			if err := localOnly(r, "sample "+sub); err != nil {
				return "", err
			}
			switch sub {
			case "show":
				return rp.Show(ctx, arg(0))
			case "alias":
				return rp.Alias(ctx, arg(0), arg(1), strings.Join(a[min(2, len(a)):], " "))
			case "approve":
				return rp.Approve(ctx, arg(0))
			case "delete":
				return rp.Delete(ctx, arg(0))
			case "point":
				n, err := strconv.Atoi(arg(1))
				if err != nil {
					return "用法：sample point <样例> <序号> [del]", nil
				}
				return rp.Point(ctx, arg(0), n, arg(2) == "del")
			case "from-chat":
				k, err := o.resolveChat(ctx, arg(0))
				if err != nil {
					return "", err
				}
				from, err1 := time.ParseInLocation("2006-01-02T15:04", arg(1), time.Local)
				to, err2 := time.ParseInLocation("2006-01-02T15:04", arg(2), time.Local)
				if err1 != nil || err2 != nil {
					return "时间写成 2026-11-08T14:00", nil
				}
				return rp.FromChat(ctx, k, from, to, strings.Join(a[min(3, len(a)):], " "))
			}
			return "不认识的子命令 " + sub, nil
		}})
	o.Register(&Command{Name: "replay", Usage: "report <回放>|list；本机：run|export|import-scores", Desc: "回放评估", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/replay list、/replay report <回放>；本机还有 run --samples a,b --candidates opus,sonnet[@身份文件] [--points 样例:序号,…] [--digest on|off|both] [--backlog on]、export <回放>、import-scores <回放> <文件>", nil
			}
			sub, a := r.Args[0], r.Args[1:]
			switch sub {
			case "report":
				if len(a) == 0 {
					return "用法：replay report <回放>", nil
				}
				return rp.Report(ctx, a[0])
			case "list":
				return rp.Runs(ctx)
			}
			if err := localOnly(r, "replay "+sub); err != nil {
				return "", err
			}
			switch sub {
			case "run":
				flags := map[string][]string{}
				for i := 0; i+1 < len(a); i += 2 {
					flags[strings.TrimPrefix(a[i], "--")] = strings.Split(a[i+1], ",")
				}
				opt := replay.RunOptions{Backlog: len(flags["backlog"]) > 0 && flags["backlog"][0] == "on"}
				if len(flags["digest"]) > 0 {
					opt.Digest = flags["digest"][0]
				}
				return rp.StartRun(ctx, flags["samples"], flags["candidates"], flags["points"], opt)
			case "export":
				if len(a) == 0 {
					return "用法：replay export <回放>", nil
				}
				return rp.Export(ctx, a[0])
			case "import-scores":
				if len(a) < 2 {
					return "用法：replay import-scores <回放> <文件>", nil
				}
				return rp.ImportScores(ctx, a[0], a[1])
			}
			return "不认识的子命令 " + sub, nil
		}})
}

// BrainAdmin 是 03/05 提供给 /brain 命令的操作。
type BrainAdmin interface {
	BrainStatus(ctx context.Context) (wake.BrainStatusView, error)
	SwitchBrain(ctx context.Context, target string, overrides wake.ModelOverrides, force bool, by string) (wake.RuntimeSnapshot, error)
	SetBrainModels(ctx context.Context, overrides wake.ModelOverrides, by string) (wake.RuntimeSnapshot, error)
	ReloadBrain(ctx context.Context, force bool) (wake.RuntimeSnapshot, error)
}

// RegisterBrain 注册热切换大脑驱动与模型的 /brain 命令。
func (o *Ops) RegisterBrain(b BrainAdmin) {
	by := func(r Request) string {
		if r.Entry == EntryLocal {
			return "ctl"
		}
		return "qq"
	}
	o.Register(&Command{
		Name:  "brain",
		Usage: "[status|use <claude|antigravity|api:<name>> [--force] [chat_model] [low_model]|model <chat|low|digest|check> <model>|reload [--force]]",
		Desc:  "查看或热切换大脑驱动与模型",
		QQ:    true,
		Local: true,
		Confirm: func(r Request) bool {
			return r.Entry == EntryQQ && len(r.Args) > 0 && (r.Args[0] == "use" || r.Args[0] == "switch" || r.Args[0] == "reload")
		},
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 || r.Args[0] == "status" {
				v, err := b.BrainStatus(ctx)
				if err != nil {
					return "", err
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "当前大脑：%s（gen=%d，状态=%s", v.Runtime.Provider, v.Runtime.Gen, v.Effective.State)
				if v.Effective.Reason != "" {
					fmt.Fprintf(&sb, ":%s", v.Effective.Reason)
				}
				fmt.Fprintf(&sb, "）\n主聊连接投影（实际目标见角色配置）：chat=%s low=%s digest=%s check=%s",
					v.Runtime.ModelChat, v.Runtime.ModelChatLow, v.Runtime.ModelDigest, v.Runtime.ModelCheck)
				if v.DigestProvider != "" && (v.DigestProvider != v.Runtime.Provider || (v.DigestModel != "" && v.DigestModel != v.Runtime.ModelDigest)) {
					fmt.Fprintf(&sb, "\n概要：%s -> %s", v.DigestProvider, v.DigestModel)
				}
				sb.WriteString(roleSummary(v.Runtime.ResolvedRoles, checkMode(v.Runtime.Config())))
				if v.Shared.State != wake.BrainHealthy {
					fmt.Fprintf(&sb, "\n共享阻断：%s（%s）", v.Shared.State, v.Shared.Reason)
				}
				for _, p := range v.Providers {
					reg := "未注册"
					if p.Registered {
						reg = "已注册"
						if p.ReadyErr != "" {
							reg = "未就绪:" + p.ReadyErr
						}
					}
					fmt.Fprintf(&sb, "\n- %s：%s，allow_prod=%v，状态=%s", p.Provider, reg, p.AllowProd, p.State)
					if p.Reason != "" {
						fmt.Fprintf(&sb, "（%s）", p.Reason)
					}
					if !p.RetryAt.IsZero() {
						fmt.Fprintf(&sb, "，恢复=%s", p.RetryAt.Format("01-02 15:04:05"))
					}
				}
				return sb.String(), nil
			}
			sub, rest := r.Args[0], r.Args[1:]
			switch sub {
			case "use", "switch":
				force := false
				var pos []string
				for _, arg := range rest {
					if arg == "--force" {
						force = true
					} else {
						pos = append(pos, arg)
					}
				}
				if len(pos) == 0 {
					return "用法：/brain use <claude|antigravity|api:<name>> [--force] [chat_model] [low_model]", nil
				}
				var ov wake.ModelOverrides
				if len(pos) >= 2 {
					ov.Chat = pos[1]
				}
				if len(pos) >= 3 {
					ov.ChatLow = pos[2]
				}
				snap, err := b.SwitchBrain(ctx, pos[0], ov, force, by(r))
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("已切换大脑：%s（gen=%d），模型 chat=%s low=%s digest=%s check=%s",
					snap.Provider, snap.Gen, snap.ModelChat, snap.ModelChatLow, snap.ModelDigest, snap.ModelCheck) + publicationNote(snap), nil
			case "model":
				if len(rest) != 2 {
					return "用法：/brain model <chat|low|digest|check> <model>", nil
				}
				var ov wake.ModelOverrides
				switch rest[0] {
				case "chat":
					ov.Chat = rest[1]
				case "low":
					ov.ChatLow = rest[1]
				case "digest":
					ov.Digest = rest[1]
				case "check":
					ov.Check = rest[1]
				default:
					return "模型槽位只能是 chat、low、digest 或 check", nil
				}
				snap, err := b.SetBrainModels(ctx, ov, by(r))
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("已更新 %s 模型（gen=%d）：chat=%s low=%s digest=%s check=%s",
					snap.Provider, snap.Gen, snap.ModelChat, snap.ModelChatLow, snap.ModelDigest, snap.ModelCheck) + publicationNote(snap), nil
			case "reload":
				force := len(rest) > 0 && rest[0] == "--force"
				snap, err := b.ReloadBrain(ctx, force)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("已按 config.toml 重载大脑：%s（gen=%d），chat=%s", snap.Provider, snap.Gen, snap.ModelChat) + publicationNote(snap), nil
			default:
				return "用法：/brain [status|use|model|reload]", nil
			}
		},
	})
}

func publicationNote(s wake.RuntimeSnapshot) string {
	if s.Publication == nil {
		return ""
	}
	note := " op_id=" + s.Publication.OpID
	if s.Publication.RestartNeeded {
		note += " 待重启冷字段 " + strings.Join(s.Publication.ColdFields, "、")
	}
	return note
}

// RegisterRestart 注册仅限本机（EntryLocal）的优雅重启命令。
// 先向控制套接字返回确认，再在短暂延迟后取消运行上下文，由容器编排的 restart: unless-stopped 重新拉起。
func (o *Ops) RegisterRestart(trigger func()) {
	if trigger == nil {
		return
	}
	var once sync.Once
	o.Register(&Command{
		Name:  "restart",
		Desc:  "优雅重启 bridge（仅本机控制接口可用）",
		QQ:    false,
		Local: true,
		Run: func(_ context.Context, _ Request) (string, error) {
			triggered := false
			once.Do(func() {
				triggered = true
				time.AfterFunc(150*time.Millisecond, trigger)
			})
			if !triggered {
				return "bridge 正在重启中，请稍候...", nil
			}
			return "正在优雅重启 bridge，预计 2~5 秒内恢复...", nil
		},
	})
}
