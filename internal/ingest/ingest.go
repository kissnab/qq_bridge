// Package ingest 是消息入口（01 §4–§7）：准入、去重、原始事件留底、归一化、保存，以及她的账号发出的消息、
// 撤回、转发展开、补齐和分流。
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/media/svg"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Channel 是本模块用到的通道动作。
type Channel interface {
	Do(ctx context.Context, action string, params any) (onebot.Response, error)
}

// Router 是唤醒判断（02）。P0 没有唤醒，用 NopRouter。
type Router interface {
	OnMessage(ctx context.Context, msgSeq int64)
	OnEnriched(ctx context.Context, msgSeq int64)
}

// MediaSink 接收需要下载的图片（10，01 §5.5）。
type MediaSink interface {
	Ingest(ctx context.Context, msgSeq int64, segIdx int, url string)
}

type AttachmentSink interface {
	IngestAttachment(context.Context, media.AttachmentIngestSpec)
}

func (f svgFileRef) tooLarge() bool {
	n, err := strconv.ParseInt(f.fileSize, 10, 64)
	return err == nil && n > svg.MaxBytes
}

// HintURLRecorder 仅在事务提交后短期保留附件临时链接。
type HintURLRecorder interface {
	RememberHintURL(ownerID, rawURL string)
}

// SampleSink 是 11 的样例导入（01 §7）：导入模式中维护者转发的合并转发交给它。
type SampleSink interface {
	Importing() bool
	Forward(ctx context.Context, forwardID string)
}

// CommandSink 是维护者命令的入口（12 §2.1）。
type CommandSink interface {
	IsCommand(name string) bool
	RunQQ(ctx context.Context, msgSeq int64, text string)
}

// SelfHooks 由发送模块实现（06 §2.1、§5.6）：判断未关联的消息是否落在系统消息的隔离范围内，以及把消息关联到待发消息。
type SelfHooks interface {
	SuspectAt(ctx context.Context, tx *store.Tx, chat core.ChatKey, platformTime time.Time) (bool, error)
	LinkSelf(ctx context.Context, tx *store.Tx, msgSeq int64, chat core.ChatKey, platformID string) error
}

// ChatHooks 在会话停用的事务中被调用（01 §5.2：03 取消唤醒、02 取消推迟的触发）。
type ChatHooks interface {
	OnDeactivated(ctx context.Context, tx *store.Tx, chat core.ChatKey) error
}

// AlertSink 接收需要告警的情况（12 §3）。
type AlertSink interface {
	Open(ctx context.Context, typ, key, level string, detail map[string]any)
	Resolve(ctx context.Context, key string)
}

type nopRouter struct{}

func (nopRouter) OnMessage(context.Context, int64)  {}
func (nopRouter) OnEnriched(context.Context, int64) {}

type nopMedia struct{}

func (nopMedia) Ingest(context.Context, int64, int, string) {}

type nopAlerts struct{}

func (nopAlerts) Open(context.Context, string, string, string, map[string]any) {}
func (nopAlerts) Resolve(context.Context, string)                              {}

// Deps 是 Processor 的依赖。没有提供的使用空实现。
type Deps struct {
	OnEpochChanged func(context.Context, *store.Tx, core.ChatKey, int64) error
	DB             *store.DB
	Channel        Channel
	Identity       core.Identity
	Config         config.Config
	Router         Router
	Media          MediaSink
	Commands       CommandSink
	Samples        SampleSink
	Self           SelfHooks
	Chats          []ChatHooks
	Alerts         AlertSink
	Clock          core.Clock
	Log            *slog.Logger
}

// Processor 处理事件。实时事件由一个循环逐条处理（01 §4）；补齐和转发展开在后台进行，写入时按唯一约束合并。
type Processor struct {
	d     Deps
	names []string
	lim   limits

	syncMu  sync.Mutex
	syncing map[core.ChatKey]bool
}

// New 创建 Processor。
func New(d Deps) *Processor {
	if d.Router == nil {
		d.Router = nopRouter{}
	}
	if d.Media == nil {
		d.Media = nopMedia{}
	}
	if d.Alerts == nil {
		d.Alerts = nopAlerts{}
	}
	if d.Clock == nil {
		d.Clock = core.SystemClock{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	d.Log = d.Log.With("module", "01")
	p := &Processor{d: d, syncing: map[core.ChatKey]bool{}}
	for _, n := range d.Config.Identity.Names {
		p.names = append(p.names, normName(n))
	}
	c := d.Config.Ingest
	p.lim = limits{textMax: c.TextMax, keepHead: c.TextKeepHead, keepTail: c.TextKeepTail, segMax: c.SegmentsMax, imgMax: c.ImagesMax}
	return p
}

// EnsureMaintainerChat 让维护者私聊总是准入（01 §5.2）。
func (p *Processor) EnsureMaintainerChat(ctx context.Context) error {
	return p.SetStatus(ctx, p.d.Identity.MaintainerChat(), store.ChatActive, "config")
}

func (p *Processor) decide(ctx context.Context, tx *store.Tx, subjType, subjID, outcome string, reason core.ReasonCode, detail map[string]any) error {
	return tx.InsertDecision(ctx, store.Decision{At: p.d.Clock.Now(), Module: "01", SubjectType: subjType, SubjectID: subjID,
		Outcome: outcome, Reason: reason, Detail: detail})
}

func (p *Processor) decideNow(ctx context.Context, subjType, subjID, outcome string, reason core.ReasonCode, detail map[string]any) {
	if err := p.d.DB.Write(ctx, func(tx *store.Tx) error { return p.decide(ctx, tx, subjType, subjID, outcome, reason, detail) }); err != nil {
		p.d.Log.Error("写入决定失败", "reason", reason, "err", err)
	}
}

// Rejected 记录一个不解析的帧（01 §4 第 1、2 步）。
func (p *Processor) Rejected(ctx context.Context, reason core.ReasonCode, size int) {
	if err := p.d.DB.InsertRejected(ctx, store.Rejected{Reason: reason, Size: size, At: p.d.Clock.Now()}); err != nil {
		p.d.Log.Error("写入 rejected_events 失败", "err", err)
	}
}

// Handle 处理一个实时事件。
func (p *Processor) Handle(ctx context.Context, e onebot.Event) {
	switch e.PostType {
	case "message", "message_sent":
		p.handleMessage(ctx, e, "realtime", 0, "")
	case "notice":
		p.handleNotice(ctx, e)
	case "request":
		p.handleRequest(ctx, e)
	default:
		p.Rejected(ctx, "INGEST_DECODE_FAILED", e.Size)
	}
}

// chatOf 识别会话和发送者（01 §5.1）。ok=false 时 reason 说明为什么不处理。
func (p *Processor) chatOf(e onebot.Event) (k core.ChatKey, typ core.ChatType, fromSelf bool, reason core.ReasonCode) {
	fromSelf = e.PostType == "message_sent" || (e.UserID != 0 && e.UserID == p.d.Identity.SelfQQ)
	switch e.MessageType {
	case "group":
		if e.SubType == "anonymous" {
			return core.GroupChat(e.GroupID), core.ChatGroup, fromSelf, "INGEST_ANONYMOUS"
		}
		return core.GroupChat(e.GroupID), core.ChatGroup, fromSelf, ""
	case "private":
		peer := e.UserID
		if fromSelf {
			peer = e.TargetID
		}
		if e.SubType != "friend" {
			return core.PrivateChat(peer), core.ChatPrivate, fromSelf, "INGEST_TEMP_SESSION"
		}
		return core.PrivateChat(peer), core.ChatPrivate, fromSelf, ""
	}
	return "", "", fromSelf, "INGEST_DECODE_FAILED"
}

// admitted 判断准入（01 §5.2）。backfill 时另外检查准入区间和代次。
func (p *Processor) admitted(ctx context.Context, tx *store.Tx, k core.ChatKey, platformTime time.Time, checkInterval bool, epoch int64) (bool, error) {
	// 平台时间只精确到秒：按这一秒的末尾判断，避免准入后同一秒内的消息被误判在准入之前
	inInterval := func() (bool, error) {
		return tx.InAdmission(ctx, k, platformTime.Truncate(time.Second).Add(time.Second-time.Millisecond))
	}
	if p.d.Identity.IsMaintainerChat(k) {
		// 维护者私聊始终准入，但同样从第一次启动时算起：补齐不取回安装之前的历史（01 §5.2、§6.1）
		if checkInterval {
			return inInterval()
		}
		return true, nil
	}
	c, ok, err := tx.GetChat(ctx, k)
	if err != nil || !ok || c.Status != store.ChatActive {
		return false, err
	}
	if epoch != 0 && c.Epoch != epoch {
		return false, nil
	}
	if checkInterval {
		return inInterval()
	}
	return true, nil
}

var errStale = errors.New("准入代次已变化")

type afterCommit struct {
	sampleFwd string // 样例导入模式中的转发，交给 11（01 §7）
	seq       int64
	toRouter  bool
	command   string
	forwardID string
	images    []imageRef
	videos    []videoRef
	svgFiles  []svgFileRef
	enriched  []int64
}

// handleMessage 处理一条消息。origin 为 realtime 或 backfill；补齐时 backfillChat 是正在补齐的会话，epoch 是补齐开始时的准入代次。
// 返回 errStale 表示代次已变（补齐应作废）。
func (p *Processor) handleMessage(ctx context.Context, e onebot.Event, origin string, epoch int64, backfillChat core.ChatKey) error {
	backfill := backfillChat != ""
	k, typ, fromSelf, bad := p.chatOf(e)
	if backfill {
		// 补齐时会话是已知的：历史记录中她自己发出的私聊消息没有可靠的对方号码（target_id），不能从消息里推断
		k = backfillChat
		typ, _, _ = core.ParseChat(k)
		if bad == "INGEST_DECODE_FAILED" {
			bad = ""
		}
	}
	now := p.d.Clock.Now()
	if bad != "" {
		if err := p.d.DB.InsertRejected(ctx, store.Rejected{Chat: k, PostType: e.PostType, DetailType: e.MessageType, Reason: bad, At: now}); err != nil {
			p.d.Log.Error("写入 rejected_events 失败", "err", err)
		}
		return nil
	}
	pid := e.PlatformID()
	ptime := time.Unix(e.Time, 0)
	if e.Time == 0 {
		ptime = now
	}
	var ac afterCommit
	rejected := false
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		name := ""
		if typ == core.ChatGroup {
			name = e.GroupName
		}
		if _, err := tx.EnsureChat(ctx, k, typ, name, now); err != nil {
			return err
		}
		ok, err := p.admitted(ctx, tx, k, ptime, backfill, epoch)
		if err != nil {
			return err
		}
		if !ok {
			if backfill && epoch != 0 {
				c, _, _ := tx.GetChat(ctx, k)
				if c.Epoch != epoch {
					return errStale
				}
			}
			rejected = true
			return tx.InsertRejected(ctx, store.Rejected{Chat: k, PostType: e.PostType, DetailType: e.MessageType, Reason: "INGEST_NOT_ADMITTED", At: now})
		}
		dedupe := "msg:" + string(k) + ":" + pid
		existing, found, err := tx.FindByPlatform(ctx, k, pid)
		if err != nil {
			return err
		}
		rawID := core.NewID("raw")
		inserted, err := tx.InsertRaw(ctx, store.RawEvent{ID: rawID, PostType: e.PostType, DetailType: e.MessageType, Chat: k,
			DedupeKey: dedupe, Payload: rawPayload(e), ReceivedAt: now})
		if err != nil {
			return err
		}
		if !inserted {
			if rawID, err = tx.RawIDByDedupe(ctx, dedupe); err != nil {
				return err
			}
		}
		if found {
			// 重复：只补齐缺少的字段（01 §5.3）
			var echoAt time.Time
			if fromSelf && origin == "realtime" {
				echoAt = now
			}
			if err := tx.FillMissing(ctx, existing.Seq, rawID, echoAt); err != nil {
				return err
			}
			if fromSelf && p.d.Self != nil {
				return p.d.Self.LinkSelf(ctx, tx, existing.Seq, k, pid)
			}
			return nil
		}
		n := normalize(e.Message, p.d.Identity.SelfQQ, p.names, p.lim)
		m := store.Message{Chat: k, PlatformID: pid, FromSelf: fromSelf, Origin: origin, Kind: core.KindChat, Segments: n.segs, Text: n.text,
			AtMe: n.atMe && !fromSelf, NameMention: n.nameMention && !fromSelf, Flags: n.flags, PlatformTime: ptime, ReceivedAt: now, RawID: rawID}
		if fromSelf {
			m.Sender = core.QQPerson(p.d.Identity.SelfQQ)
			m.SelfSource = core.SelfEcho
			if origin == "backfill" {
				m.SelfSource = core.SelfBackfill
			} else {
				m.EchoAt = now
			}
			if p.d.Self != nil && p.d.Identity.IsMaintainerChat(k) {
				// 来源不明时在写入时隔离（01 §5.8、06 §2.1）
				sus, err := p.d.Self.SuspectAt(ctx, tx, k, ptime)
				if err != nil {
					return err
				}
				if sus {
					m.Kind = core.KindSystemSuspect
				}
			}
		} else {
			m.Sender = core.QQPerson(e.UserID)
			m.SenderName = e.Sender.Nickname
			m.SenderCard = e.Sender.Card
			if err := tx.TouchPerson(ctx, m.Sender, e.Sender.Nickname, nil, now); err != nil {
				return err
			}
		}
		if n.replyPID != "" {
			m.ReplyPlatformID = n.replyPID
			if target, ok, err := tx.FindByPlatform(ctx, k, n.replyPID); err != nil {
				return err
			} else if ok {
				m.ReplyToSeq = target.Seq
				m.ReplyToMe = target.FromSelf && !fromSelf
			}
		}
		if n.forwardID != "" {
			m.ForwardState = "pending"
		}
		// 样例导入模式中维护者转发的合并转发：不保存为聊天消息，只留 raw_events，交给 11（01 §7、AC-11-02）
		if n.forwardID != "" && !fromSelf && p.d.Identity.IsMaintainerChat(k) && origin == "realtime" && p.d.Samples != nil && p.d.Samples.Importing() {
			ac.sampleFwd = n.forwardID
			return nil
		}
		cmd := ""
		if !fromSelf && p.d.Identity.IsMaintainerChat(k) && p.d.Commands != nil && origin == "realtime" {
			if name, ok := commandName(n.segs); ok && p.d.Commands.IsCommand(name) {
				m.Kind = core.KindCommand
				cmd = n.text
			}
		}
		seq, created, err := tx.InsertMessage(ctx, m)
		if err != nil {
			return err
		}
		if !created {
			return nil
		}
		if at, by, ok, err := tx.TakePendingRecall(ctx, k, pid); err != nil {
			return err
		} else if ok {
			if _, err := tx.Recall(ctx, k, pid, at, by); err != nil {
				return err
			}
		}
		// 这条消息是之前引用找不到的目标：回填（01 §5.5、§5.10）
		fixes, err := tx.ResolveReplies(ctx, k, pid, seq, fromSelf)
		if err != nil {
			return err
		}
		for _, f := range fixes {
			if f.BecameToMe {
				ac.enriched = append(ac.enriched, f.Seq)
			}
		}
		if fromSelf && p.d.Self != nil {
			if err := p.d.Self.LinkSelf(ctx, tx, seq, k, pid); err != nil {
				return err
			}
		}
		ac.seq = seq
		ac.toRouter = !fromSelf && m.Kind == core.KindChat
		ac.command = cmd
		ac.forwardID = n.forwardID
		ac.images = n.images
		for _, v := range n.videos {
			ref := store.FileRef{OwnerType: "message_seg", OwnerID: fmt.Sprintf("m%d#%d", seq, v.idx),
				Chat: k, MsgSeq: seq, Kind: "video", OrigName: v.origName, State: "remote", At: now}
			if err := store.Insert(ctx, tx, &ref); err != nil {
				return err
			}
		}
		ac.videos = n.videos
		for _, f := range n.svgFiles {
			ref := store.FileRef{OwnerType: "message_seg", OwnerID: fmt.Sprintf("m%d#%d", seq, f.idx),
				Chat: k, MsgSeq: seq, Kind: "svg", OrigName: f.origName, State: "remote", At: now}
			if f.tooLarge() {
				ref.State, ref.Reason = "failed", "too_large"
			}
			if err := store.Insert(ctx, tx, &ref); err != nil {
				return err
			}
		}
		ac.svgFiles = n.svgFiles
		return nil
	})
	if errors.Is(err, errStale) {
		return err
	}
	if err != nil {
		p.storeFailed(ctx, k, pid, ptime, err)
		return err
	}
	if ac.sampleFwd != "" {
		go p.d.Samples.Forward(context.WithoutCancel(ctx), ac.sampleFwd)
		return nil
	}
	if rejected || ac.seq == 0 {
		return nil
	}
	if hints, ok := p.d.Media.(HintURLRecorder); ok {
		for _, v := range ac.videos {
			if v.url != "" {
				hints.RememberHintURL(fmt.Sprintf("m%d#%d", ac.seq, v.idx), v.url)
			}
		}
	}
	for _, f := range ac.svgFiles {
		id := fmt.Sprintf("m%d#%d", ac.seq, f.idx)
		if hints, ok := p.d.Media.(HintURLRecorder); ok && f.url != "" {
			hints.RememberHintURL(id, f.url)
		}
		if sink, ok := p.d.Media.(AttachmentSink); ok && !f.tooLarge() {
			sink.IngestAttachment(ctx, media.AttachmentIngestSpec{
				OwnerType: "message_seg", OwnerID: id, Chat: k, MsgSeq: ac.seq, ExpectedKind: "svg",
				OrigName: f.origName, File: f.file, FileID: f.fileID, BusID: f.busID,
			})
		}
	}
	for _, img := range ac.images {
		p.d.Media.Ingest(ctx, ac.seq, img.idx, img.url)
	}
	if ac.forwardID != "" {
		go p.expandForward(context.WithoutCancel(ctx), ac.seq, k, ac.forwardID)
	}
	if ac.command != "" {
		p.d.Commands.RunQQ(ctx, ac.seq, ac.command)
	}
	if ac.toRouter {
		p.d.Router.OnMessage(ctx, ac.seq)
	}
	for _, s := range ac.enriched {
		p.d.Router.OnEnriched(ctx, s)
	}
	return nil
}

func commandName(segs []core.Segment) (string, bool) {
	if len(segs) == 0 || segs[0].Type != "text" {
		return "", false
	}
	t := strings.TrimSpace(fmt.Sprint(segs[0].Data["text"]))
	if !strings.HasPrefix(t, "/") || len(t) < 2 {
		return "", false
	}
	name := strings.Fields(t[1:])
	if len(name) == 0 {
		return "", false
	}
	return name[0], true
}

// storeFailed 写库失败：记下去重键，退回已核对位置，安排单独补齐（01 §8、§6.1）。
func (p *Processor) storeFailed(ctx context.Context, k core.ChatKey, pid string, ptime time.Time, cause error) {
	now := p.d.Clock.Now()
	p.d.Log.Error("保存消息失败", "chat", k, "err", cause)
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		if err := tx.RewindSync(ctx, k, ptime, now.Add(p.d.Config.Backfill.ResyncDelay.Duration)); err != nil {
			return err
		}
		return p.decide(ctx, tx, "chat", string(k), "failed", "INGEST_STORE_FAILED", map[string]any{"dedupe_key": "msg:" + string(k) + ":" + pid})
	})
	if err != nil {
		p.d.Log.Error("记录写库失败也失败了", "err", err)
	}
}

func (p *Processor) handleNotice(ctx context.Context, e onebot.Event) {
	now := p.d.Clock.Now()
	switch e.NoticeType {
	case "group_recall", "friend_recall":
		k := core.GroupChat(e.GroupID)
		if e.NoticeType == "friend_recall" {
			k = core.PrivateChat(e.UserID)
		}
		pid := e.PlatformID()
		by := string(core.QQPerson(e.OperatorID))
		if e.OperatorID == 0 {
			by = string(core.QQPerson(e.UserID))
		}
		err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
			ok, err := p.admitted(ctx, tx, k, now, false, 0)
			if err != nil {
				return err
			}
			if !ok {
				return tx.InsertRejected(ctx, store.Rejected{Chat: k, PostType: e.PostType, DetailType: e.NoticeType, Reason: "INGEST_NOT_ADMITTED", At: now})
			}
			found, err := tx.Recall(ctx, k, pid, time.Unix(e.Time, 0), by)
			if err != nil {
				return err
			}
			if !found {
				if err := tx.AddPendingRecall(ctx, k, pid, time.Unix(e.Time, 0), by); err != nil {
					return err
				}
			}
			return p.decide(ctx, tx, "chat", string(k), "recalled", "MSG_RECALLED", map[string]any{"platform_id": pid, "found": found})
		})
		if err != nil {
			p.d.Log.Error("处理撤回失败", "err", err)
		}
	case "group_decrease":
		if e.UserID == p.d.Identity.SelfQQ {
			k := core.GroupChat(e.GroupID)
			if err := p.SetStatus(ctx, k, store.ChatLeft, "notice:"+e.SubType); err != nil {
				p.d.Log.Error("处理退群失败", "err", err)
			}
			p.d.Alerts.Open(ctx, "chat_left", "chat_left:"+string(k), "normal", map[string]any{"chat": string(k), "reason": "CHAT_LEFT"})
			return
		}
		p.otherNotice(ctx, e)
	default:
		p.otherNotice(ctx, e)
	}
}

func (p *Processor) otherNotice(ctx context.Context, e onebot.Event) {
	k := core.ChatKey("")
	if e.GroupID != 0 {
		k = core.GroupChat(e.GroupID)
	} else if e.UserID != 0 {
		k = core.PrivateChat(e.UserID)
	}
	now := p.d.Clock.Now()
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		ok := false
		if k != "" {
			var err error
			if ok, err = p.admitted(ctx, tx, k, now, false, 0); err != nil {
				return err
			}
		}
		if !ok {
			return tx.InsertRejected(ctx, store.Rejected{Chat: k, PostType: e.PostType, DetailType: e.NoticeType, Reason: "INGEST_NOT_ADMITTED", At: now})
		}
		return p.decide(ctx, tx, "chat", string(k), "ignored", "NOTICE_IGNORED", map[string]any{"notice_type": e.NoticeType, "sub_type": e.SubType})
	})
	if err != nil {
		p.d.Log.Error("记录通知失败", "err", err)
	}
}

// handleRequest 仅在审核开启时保存申请，关闭时保留 P1 手机处理流程。
func (p *Processor) handleRequest(ctx context.Context, e onebot.Event) {
	if p.approvalEnabled() {
		if err := p.collectApproval(ctx, e); err != nil {
			p.d.Log.Error("保存申请失败")
		}
		return
	}
	p.decideNow(ctx, "request", e.RequestType, "received", "REQUEST_RECEIVED", map[string]any{"request_type": e.RequestType, "sub_type": e.SubType})
	p.d.Alerts.Open(ctx, "request", "request:"+e.RequestType+":"+strconv.FormatInt(e.UserID, 10)+":"+strconv.FormatInt(e.GroupID, 10), "normal",
		map[string]any{"request_type": e.RequestType})
}

// SetStatus 改变会话的准入状态（12 的 /allow、/deny，以及退群通知）。离开 active 时在同一个事务中调用各模块的停用回调（01 §5.2）。
func (p *Processor) SetStatus(ctx context.Context, k core.ChatKey, st store.ChatStatus, by string) error {
	var full bool
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		typ, _, _ := core.ParseChat(k)
		if typ == core.ChatGroup && st == store.ChatActive {
			ok, err := groupCapacity(ctx, tx, k)
			if err != nil {
				return err
			}
			if !ok {
				full = true
				return p.decide(ctx, tx, "chat", string(k), "denied", "APPROVAL_CAPACITY_LIMIT", nil)
			}
		}
		return p.SetStatusTx(ctx, tx, k, st, by, p.d.Clock.Now())
	})
	if err == nil && full {
		return errors.New("APPROVAL_CAPACITY_LIMIT")
	}
	return err
}

// SetStatusTx 在调用方的写事务内完成准入、代次变更和清理回调。
func (p *Processor) SetStatusTx(ctx context.Context, tx *store.Tx, k core.ChatKey, st store.ChatStatus, by string, now time.Time) error {
	if p.d.Identity.IsMaintainerChat(k) && st != store.ChatActive {
		return errors.New("维护者私聊始终准入，不能停用")
	}
	typ, id, err := core.ParseChat(k)
	if err != nil {
		return err
	}
	if _, err := tx.EnsureChat(ctx, k, typ, "", now); err != nil {
		return err
	}
	prev, chat, err := tx.SetChatStatus(ctx, k, st, by, now)
	if err != nil {
		return err
	}
	if st != store.ChatActive && typ == core.ChatPrivate && p.approvalEnabled() {
		friend := false
		if err := tx.TouchPerson(ctx, core.QQPerson(id), "", &friend, now); err != nil {
			return err
		}
	}
	if prev == st {
		if st == store.ChatActive || !p.approvalEnabled() {
			return nil
		}
		// 重复停用也是新的决定，必须挡住其间抢占的批准。
		chat.ChatEpoch++
		if _, err := store.Update[store.Chat](ctx, tx, map[string]any{"chat_epoch": chat.ChatEpoch,
			"status_by": by, "status_at": store.Ms(now)}, "chat=?", k); err != nil {
			return err
		}
	}
	if p.d.OnEpochChanged != nil {
		if err := p.d.OnEpochChanged(ctx, tx, k, chat.ChatEpoch); err != nil {
			return err
		}
	}
	reason := core.ReasonCode("CHAT_ACTIVATED")
	if st != store.ChatActive {
		reason = "CHAT_DEACTIVATED"
		if st == store.ChatLeft {
			reason = "CHAT_LEFT"
		}
		if prev == store.ChatActive {
			for _, h := range p.d.Chats {
				if err := h.OnDeactivated(ctx, tx, k); err != nil {
					return err
				}
			}
		}
	}
	return p.decide(ctx, tx, "chat", string(k), string(st), reason, map[string]any{"from": string(prev), "by": by})
}

// SetHooks 在创建之后接上发送模块（两者互相引用）。必须在开始处理事件之前调用。
func (p *Processor) SetHooks(self SelfHooks, chats ...ChatHooks) {
	p.d.Self = self
	p.d.Chats = append(p.d.Chats, chats...)
}

// SetCommands 接上维护者命令的入口（12）。必须在开始处理事件之前调用。
func (p *Processor) SetCommands(c CommandSink) { p.d.Commands = c }

// SetAlerts 接上告警（12）。必须在开始处理事件之前调用。
func (p *Processor) SetAlerts(a AlertSink) { p.d.Alerts = a }

// SetRouter 接上唤醒判断（02）。必须在开始处理事件之前调用。
func (p *Processor) SetRouter(r Router) { p.d.Router = r }

// SetSamples 设置样例导入（11 在 ingest 之后创建）。
func (p *Processor) SetSamples(s SampleSink) { p.d.Samples = s }
