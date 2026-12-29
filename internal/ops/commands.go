package ops

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/wake"
)

// Entry 是命令的入口（12 §2.1）。QQ 入口不能返回聊天内容；本机入口可以。
type Entry int

const (
	EntryQQ Entry = iota
	EntryLocal
)

// Request 是一次命令执行。
type Request struct {
	Entry Entry
	Args  []string
}

// Command 是注册表中的一项（12 §2.2）。
type Command struct {
	Name    string
	Usage   string
	Desc    string
	QQ      bool // 可以在 QQ 中使用
	Local   bool // 可以在本机使用
	Confirm func(r Request) bool
	Run     func(ctx context.Context, r Request) (string, error)
}

// ChatAdmin 改变会话的准入状态（01 §5.2）。
type ChatAdmin interface {
	SetStatus(ctx context.Context, k core.ChatKey, st store.ChatStatus, by string) error
}

// StatusSource 提供运行状态（第 4 节）。
type StatusSource interface {
	Snapshot(ctx context.Context) Status
}

type pendingConfirm struct {
	run     func(context.Context) (string, error)
	args    []string
	entry   Entry
	expires time.Time
}

// Ops 是命令注册表和两个入口。
type Ops struct {
	stickerCtl func(context.Context, StickerCtlRequest) StickerCtlResponse
	LiveConfig func() config.Config
	Publication func(context.Context, string, bool) wake.PublishResult
	Discover func(context.Context, string) DiscoveryResult
	db     *store.DB
	chats  ChatAdmin
	alerts *Alerter
	notif  Notifier
	status StatusSource
	id     core.Identity
	cfg    config.Config
	clock  core.Clock
	log    *slog.Logger

	mu       sync.Mutex
	cmds     map[string]*Command
	confirms map[string]pendingConfirm

	// 需要模型的维护工作（/check）：用工作层的上下文执行，停止时等它们收尾（评审 R1）
	bgMu      sync.Mutex
	bgCtx     context.Context // RunWork 设置；为空表示还没开始或已经停止
	bgStopped bool
	bg        sync.WaitGroup
}

// StartWork 同步登记工作层上下文并返回阻塞到收尾完成的函数，供 App.Run 在启动通道前调用以消除启动竞态。
func (o *Ops) StartWork(ctx context.Context) func() {
	o.bgMu.Lock()
	o.bgCtx = ctx
	o.bgStopped = false
	o.bgMu.Unlock()
	return func() {
		<-ctx.Done()
		o.bgMu.Lock()
		o.bgStopped = true // 在同一把锁下：之后不会再有 bg.Add，Wait 是安全的
		o.bgMu.Unlock()
		o.bg.Wait()
	}
}

// RunWork 运行到 ctx 取消：期间接受后台维护工作，取消后不再接受新的，等已经开始的结束再返回。
// App 把它放在工作层，所以 App.Run 返回之前这些工作都已收尾。
func (o *Ops) RunWork(ctx context.Context) {
	o.StartWork(ctx)()
}

// beginWork 占一个后台工作的位置。停止中或还没运行时返回 ok=false。done 必须调用一次。
func (o *Ops) beginWork() (ctx context.Context, done func(), ok bool) {
	o.bgMu.Lock()
	defer o.bgMu.Unlock()
	if o.bgStopped || o.bgCtx == nil || o.bgCtx.Err() != nil {
		return nil, nil, false
	}
	o.bg.Add(1)
	return o.bgCtx, o.bg.Done, true
}

// New 创建 Ops 并注册 P0 的命令。
func New(db *store.DB, chats ChatAdmin, alerts *Alerter, notif Notifier, status StatusSource, id core.Identity, cfg config.Config, clock core.Clock, log *slog.Logger) *Ops {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	o := &Ops{db: db, chats: chats, alerts: alerts, notif: notif, status: status, id: id, cfg: cfg, clock: clock, log: log.With("module", "12"),
		cmds: map[string]*Command{}, confirms: map[string]pendingConfirm{}}
	o.registerP0()
	return o
}

// Register 加入一个命令（00 §12：命令注册表）。
func (o *Ops) Register(c *Command) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, dup := o.cmds[c.Name]; dup {
		panic("重复注册的命令：" + c.Name)
	}
	o.cmds[c.Name] = c
}

// IsCommand 实现 ingest.CommandSink：只认已注册、允许在 QQ 中使用的命令（01 §7）。
func (o *Ops) IsCommand(name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.cmds[name]
	return ok && c.QQ
}

// RunQQ 实现 ingest.CommandSink：执行维护者私聊中的命令，回复经系统消息发出（12 §2.5）。
// 01 已经保证只有维护者的私聊才会到这里；权限只看 QQ 号，不经过模型。
func (o *Ops) RunQQ(ctx context.Context, msgSeq int64, text string) {
	args := strings.Fields(strings.TrimPrefix(strings.TrimSpace(text), "/"))
	out := o.Exec(ctx, EntryQQ, args, "m"+strconv.FormatInt(msgSeq, 10))
	if r := []rune(out); len(r) > o.cfg.Ops.ReplyMax {
		out = string(r[:o.cfg.Ops.ReplyMax]) + "\n（已截断，完整内容请用本机命令查看）"
	}
	if _, err := o.notif.SendSystem(ctx, out); err != nil {
		o.log.Error("发送命令回复失败", "err", err)
	}
}

// Exec 执行一个命令，返回回复文字。subject 是触发它的对象（QQ 消息编号，或 "ctl"）。
func (o *Ops) Exec(ctx context.Context, entry Entry, args []string, subject string) string {
	if len(args) == 0 {
		return "没有命令。发 /help 查看"
	}
	o.mu.Lock()
	c, ok := o.cmds[args[0]]
	o.mu.Unlock()
	reason := core.ReasonCode("OPS_COMMAND")
	var out string
	var err error
	switch {
	case !ok:
		out, reason = "不认识的命令："+args[0]+"。发 /help 查看", "OPS_COMMAND_DENIED"
	case entry == EntryQQ && !c.QQ, entry == EntryLocal && !c.Local:
		out, reason = "这个命令不能在这里使用", "OPS_COMMAND_DENIED"
	default:
		req := Request{Entry: entry, Args: args[1:]}
		if c.Confirm != nil && c.Confirm(req) {
			out, reason = o.askConfirm(entry, args, nil), "OPS_CONFIRM_REQUIRED"
		} else {
			out, err = c.Run(ctx, req)
			if err != nil {
				out, reason = "出错："+err.Error(), "OPS_COMMAND_FAILED"
			}
		}
	}
	_ = o.db.Write(ctx, func(tx *store.Tx) error {
		return tx.InsertDecision(ctx, store.Decision{At: o.clock.Now(), Module: "12", SubjectType: "command", SubjectID: subject,
			Outcome: map[bool]string{true: "local", false: "qq"}[entry == EntryLocal], Reason: reason, Detail: map[string]any{"args": args}})
	})
	return out
}

func (o *Ops) askConfirm(entry Entry, args []string, run func(context.Context) (string, error)) string {
	o.mu.Lock()
	var code string
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			o.mu.Unlock()
			return "无法生成确认码"
		}
		code = fmt.Sprintf("%06d", n.Int64())
		if p, exists := o.confirms[code]; !exists || o.clock.Now().After(p.expires) {
			break
		}
	}
	o.confirms[code] = pendingConfirm{run: run, args: append([]string(nil), args...), entry: entry, expires: o.clock.Now().Add(o.cfg.Ops.ConfirmTTL.Duration)}
	o.mu.Unlock()
	return fmt.Sprintf("将要执行：/%s\n%d 分钟内发 /confirm %s 确认", strings.Join(args, " "), int(o.cfg.Ops.ConfirmTTL.Minutes()), code)
}

func (o *Ops) confirm(ctx context.Context, r Request) (string, error) {
	if len(r.Args) != 1 {
		return "用法：/confirm <确认码>", nil
	}
	o.mu.Lock()
	p, ok := o.confirms[r.Args[0]]
	if ok && p.entry == r.Entry {
		delete(o.confirms, r.Args[0])
	}
	o.mu.Unlock()
	if !ok || p.entry != r.Entry {
		return "确认码不对", nil
	}
	if o.clock.Now().After(p.expires) {
		_ = o.db.Write(ctx, func(tx *store.Tx) error {
			return tx.InsertDecision(ctx, store.Decision{Module: "12", SubjectType: "command", SubjectID: "confirm", Outcome: "expired", Reason: "OPS_CONFIRM_EXPIRED"})
		})
		return "确认码已过期，请重新执行命令", nil
	}
	if p.run != nil {
		return p.run(ctx)
	}
	o.mu.Lock()
	c := o.cmds[p.args[0]]
	o.mu.Unlock()
	return c.Run(ctx, Request{Entry: r.Entry, Args: p.args[1:]})
}

// resolveChat 接受会话键或 /chats 给出的短编号。
func (o *Ops) resolveChat(ctx context.Context, arg string) (core.ChatKey, error) {
	arg = strings.TrimPrefix(arg, "#")
	if n, err := strconv.Atoi(arg); err == nil {
		chats, err := o.db.ListChats(ctx, "")
		if err != nil {
			return "", err
		}
		if n < 1 || n > len(chats) {
			return "", fmt.Errorf("没有编号 %d 的会话", n)
		}
		return chats[n-1].Key, nil
	}
	k := core.ChatKey(arg)
	if _, _, err := core.ParseChat(k); err != nil {
		return "", err
	}
	return k, nil
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(time.Local).Format("01-02 15:04")
}

func (o *Ops) registerP0() {
	o.Register(&Command{Name: "help", Desc: "列出命令", QQ: true, Local: true, Run: o.help})
	o.Register(&Command{Name: "status", Desc: "运行状态", QQ: true, Local: true, Run: o.statusCmd})
	o.Register(&Command{Name: "chats", Usage: "[pending|active|disabled|left]", Desc: "列出会话", QQ: true, Local: true, Run: o.chatsCmd})
	o.Register(&Command{Name: "allow", Usage: "<会话>", Desc: "准入一个会话", QQ: true, Local: true, Run: o.setStatus(store.ChatActive)})
	o.Register(&Command{Name: "deny", Usage: "<会话>", Desc: "停用一个会话：取消待执行的思考和未发出的回复", QQ: true, Local: true,
		Confirm: func(Request) bool { return true }, Run: o.setStatus(store.ChatDisabled)})
	o.Register(&Command{Name: "confirm", Usage: "<确认码>", Desc: "确认需要确认的命令", QQ: true, Local: true, Run: o.confirm})
	o.Register(&Command{Name: "alerts", Desc: "未解决的告警", QQ: true, Local: true, Run: o.alertsCmd})
	o.Register(&Command{Name: "ack", Usage: "<告警编号>", Desc: "不再提醒这条告警", QQ: true, Local: true, Run: o.ackCmd})
	o.Register(&Command{Name: "trace", Usage: "<编号>", Desc: "追溯：QQ 中只有编号和原因码", QQ: true, Local: true, Run: o.traceCmd})
}

func (o *Ops) help(_ context.Context, r Request) (string, error) {
	o.mu.Lock()
	names := make([]string, 0, len(o.cmds))
	for n, c := range o.cmds {
		if (r.Entry == EntryQQ && c.QQ) || (r.Entry == EntryLocal && c.Local) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		c := o.cmds[n]
		fmt.Fprintf(&b, "/%s %s  %s\n", n, c.Usage, c.Desc)
	}
	o.mu.Unlock()
	return strings.TrimSpace(b.String()), nil
}

func checkMode(cfg config.Config) string {
	if !cfg.Brain.Roles.IsExplicit() {
		return "巡群沿用聊天策略"
	}
	list := cfg.IsolatedChats()
	if len(list) == 0 {
		return "全群启用独立巡群"
	}
	if list[0] == "none" {
		return "独立巡群已关闭，沿用聊天策略"
	}
	return fmt.Sprintf("独立巡群灰度 %d 个群", len(list))
}

func roleSummary(roles config.ResolvedRoles, mode string) string {
	if len(roles) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n角色配置（" + mode + "）")
	for _, name := range config.RoleNames() {
		if v, ok := roles[name]; ok && !v.Disabled() {
			fmt.Fprintf(&b, "\n%s=%s/%s", name, v.Provider, v.Model)
			if v.InheritedFrom != "" {
				fmt.Fprintf(&b, " ← %s", v.InheritedFrom)
			}
			for _, warning := range v.Warnings {
				fmt.Fprintf(&b, " ⚠ %s", warning)
			}
		}
	}
	return b.String()
}

func (o *Ops) statusCmd(ctx context.Context, _ Request) (string, error) {
	s := o.status.Snapshot(ctx)
	var b strings.Builder
	if s.Channel.State != "online" && s.Channel.Reason != "" {
		fmt.Fprintf(&b, "通道：%s（自 %s，%s）\n", s.Channel.State, fmtTime(s.Channel.Since), s.Channel.Reason)
	} else {
		fmt.Fprintf(&b, "通道：%s（自 %s）\n", s.Channel.State, fmtTime(s.Channel.Since))
	}
	if s.Brain.Provider != "" {
		fmt.Fprintf(&b, "大脑：%s（gen=%d，状态=%s，模型=%s）\n", s.Brain.Provider, s.Brain.Gen, s.Brain.State, s.Brain.ModelChat)
		if summary := roleSummary(s.Brain.ResolvedRoles, s.Brain.CheckMode); summary != "" {
			b.WriteString(strings.TrimPrefix(summary, "\n") + "\n")
		}
	}
	fmt.Fprintf(&b, "今天：收到 %d 条，她发出 %d 条\n", s.Today.Received, s.Today.SentBySelf)
	fmt.Fprintf(&b, "待发消息：%d\n", s.Queue.Outbox)
	fmt.Fprintf(&b, "会话：%d 个准入，%d 个待审核\n", s.Chats.Active, s.Chats.Pending)
	fmt.Fprintf(&b, "告警：%d 条未解决", s.Alerts.Open)
	if len(s.Alerts.Types) > 0 {
		fmt.Fprintf(&b, "（%s）", strings.Join(s.Alerts.Types, "、"))
	}
	fmt.Fprintf(&b, "\n版本：bridge %s，数据库 %d", s.Versions.Bridge, s.Versions.Schema)
	return b.String(), nil
}

func (o *Ops) chatsCmd(ctx context.Context, r Request) (string, error) {
	all, err := o.db.ListChats(ctx, "")
	if err != nil {
		return "", err
	}
	filter := ""
	if len(r.Args) > 0 {
		filter = r.Args[0]
	}
	var b strings.Builder
	for i, c := range all {
		if filter != "" && string(c.Status) != filter {
			continue
		}
		last, _ := o.db.LatestPlatformTime(ctx, c.Key)
		fmt.Fprintf(&b, "#%d %s %s 最近 %s", i+1, c.Key, c.Status, fmtTime(last))
		if r.Entry == EntryLocal && c.DisplayName != "" {
			fmt.Fprintf(&b, " %s", c.DisplayName) // 群名只在本机显示（12 §2.4）
		}
		if o.id.IsMaintainerChat(c.Key) {
			b.WriteString("（维护者）")
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "没有会话", nil
	}
	return strings.TrimSpace(b.String()), nil
}

func (o *Ops) setStatus(st store.ChatStatus) func(context.Context, Request) (string, error) {
	return func(ctx context.Context, r Request) (string, error) {
		if len(r.Args) != 1 {
			return "需要一个会话：会话键或 /chats 中的编号", nil
		}
		k, err := o.resolveChat(ctx, r.Args[0])
		if err != nil {
			return "", err
		}
		by := map[bool]string{true: "ctl", false: "qq"}[r.Entry == EntryLocal]
		if err := o.chats.SetStatus(ctx, k, st, "cmd:"+by); err != nil {
			return "", err
		}
		if st == store.ChatActive {
			return fmt.Sprintf("已准入 %s。之前的历史不补取；之后的消息会保存", k), nil
		}
		return fmt.Sprintf("已停用 %s。之后的消息不保存，未发出的回复不再发出", k), nil
	}
}

func (o *Ops) alertsCmd(ctx context.Context, _ Request) (string, error) {
	as, err := o.db.OpenAlerts(ctx)
	if err != nil {
		return "", err
	}
	if len(as) == 0 {
		return "没有未解决的告警", nil
	}
	var b strings.Builder
	for _, a := range as {
		fmt.Fprintf(&b, "%s %s ×%d 自 %s", a.ID, a.Type, a.Count, fmtTime(a.FirstAt))
		if !a.AckedAt.IsZero() {
			b.WriteString("（已不再提醒）")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String()), nil
}

func (o *Ops) ackCmd(ctx context.Context, r Request) (string, error) {
	if len(r.Args) != 1 {
		return "用法：/ack <告警编号>", nil
	}
	var ok bool
	err := o.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		if ok, err = tx.AckAlert(ctx, r.Args[0], o.clock.Now()); err != nil || !ok {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{Module: "12", SubjectType: "alert", SubjectID: r.Args[0], Outcome: "acked", Reason: "ALERT_ACKED"})
	})
	if err != nil {
		return "", err
	}
	if !ok {
		return "没有这条未解决的告警", nil
	}
	return "这条告警不再提醒；解决时仍会通知", nil
}

// traceCmd：QQ 中只返回编号、原因码；本机加 --content 才显示正文（00 §7.3、12 §2.4）。
func (o *Ops) traceCmd(ctx context.Context, r Request) (string, error) {
	if len(r.Args) == 0 {
		return "用法：/trace <编号>，例如 m1842、out_…、alt_…、qq:g:…", nil
	}
	id := r.Args[0]
	content := r.Entry == EntryLocal && len(r.Args) > 1 && r.Args[1] == "--content"
	var b strings.Builder
	var subjType string
	switch {
	case strings.HasPrefix(id, "m"):
		seq, err := strconv.ParseInt(id[1:], 10, 64)
		if err != nil {
			return "", errors.New("消息编号不对")
		}
		m, err := o.db.GetMessage(ctx, seq)
		if err != nil {
			return "没有这条消息", nil
		}
		fmt.Fprintf(&b, "%s 会话 %s 来源 %s 类别 %s 内容版本 %d 时间 %s", id, m.Chat, m.Origin, m.Kind, m.ContentVer, fmtTime(m.PlatformTime))
		if m.OutID != "" {
			fmt.Fprintf(&b, " 待发消息 %s", m.OutID)
		}
		if len(m.Flags) > 0 {
			fmt.Fprintf(&b, " 标记 %s", strings.Join(m.Flags, ","))
		}
		if content && !strings.HasPrefix(m.Text, approvalListHeader) {
			fmt.Fprintf(&b, "\n正文：%s", m.Text)
		}
		subjType = "message"
	case strings.HasPrefix(id, "out_"):
		ob, err := o.db.GetOutbox(ctx, id)
		if err != nil {
			return "没有这条待发消息", nil
		}
		fmt.Fprintf(&b, "%s 来源 %s 会话 %s 状态 %s 原因 %s 平台 ID %s", id, ob.Source, ob.Chat, ob.State, ob.Reason, ob.PlatformMessageID)
		if content && !strings.HasPrefix(ob.Text, approvalListHeader) {
			fmt.Fprintf(&b, "\n正文：%s", ob.Text)
		}
		subjType = "outbox"
	case strings.HasPrefix(id, "alt_"):
		subjType = "alert"
	case strings.HasPrefix(id, "qq:"):
		subjType = "chat"
	default:
		return "不认识的编号", nil
	}
	ds, err := o.db.RecentDecisions(ctx, subjType, id, 10)
	if err != nil {
		return "", err
	}
	for i := len(ds) - 1; i >= 0; i-- {
		d := ds[i]
		fmt.Fprintf(&b, "\n%s %s %s %s", fmtTime(d.At), d.Module, d.Outcome, d.Reason)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "没有记录", nil
	}
	if !utf8.ValidString(out) {
		return "记录无法显示", nil
	}
	return out, nil
}
