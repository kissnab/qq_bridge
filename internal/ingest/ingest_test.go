package ingest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
)

const (
	selfQQ  = 10001
	maintQQ = 10002
	friend  = 20001
	groupA  = 30001
)

type recRouter struct {
	mu       sync.Mutex
	msgs     []int64
	enriched []int64
}

func (r *recRouter) OnMessage(_ context.Context, s int64) {
	r.mu.Lock()
	r.msgs = append(r.msgs, s)
	r.mu.Unlock()
}
func (r *recRouter) OnEnriched(_ context.Context, s int64) {
	r.mu.Lock()
	r.enriched = append(r.enriched, s)
	r.mu.Unlock()
}
func (r *recRouter) count() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs), len(r.enriched)
}

type recCommands struct {
	mu  sync.Mutex
	got []string
}

func (c *recCommands) IsCommand(n string) bool { return n == "status" || n == "help" }
func (c *recCommands) RunQQ(_ context.Context, _ int64, t string) {
	c.mu.Lock()
	c.got = append(c.got, t)
	c.mu.Unlock()
}

type env struct {
	t      *testing.T
	ctx    context.Context
	fake   *fk.Fake
	client *onebot.Client
	db     *store.DB
	p      *Processor
	router *recRouter
	cmds   *recCommands
	online chan struct{}
}

func newEnv(t *testing.T, setup func(f *fk.Fake)) *env {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Backfill.Page = 10
	cfg.Backfill.Overlap = 3
	cfg.Backfill.MaxMessages = 40
	e := &env{t: t, ctx: ctx, fake: f, db: db, router: &recRouter{}, cmds: &recCommands{}, online: make(chan struct{}, 10)}
	if setup != nil {
		setup(f)
	}
	var p *Processor
	e.client = onebot.New(onebot.Options{URL: f.URL(), Token: "tok", SelfQQ: selfQQ, ActionTimeout: time.Second, HeartbeatMisses: 100,
		DefaultHeartbeat: time.Second, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond, ReconnectMaxOffline: 50 * time.Millisecond,
		FrameLimit: 4 << 20, PreauthBuffer: 100},
		onebot.Hooks{OnOnline: func(ctx context.Context) { p.BackfillAll(ctx); e.online <- struct{}{} }}, nil)
	p = New(Deps{DB: db, Channel: e.client, Identity: cfg.IdentityInfo(), Config: cfg, Router: e.router, Commands: e.cmds})
	e.p = p
	if err := p.EnsureMaintainerChat(ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) start() {
	go func() {
		for {
			select {
			case ev := <-e.client.Events():
				e.p.Handle(e.ctx, ev)
			case <-e.ctx.Done():
				return
			}
		}
	}()
	go e.client.Run(e.ctx)
	select {
	case <-e.online:
	case <-time.After(5 * time.Second):
		e.t.Fatal("not online")
	}
}

func (e *env) allow(k core.ChatKey) {
	if err := e.p.SetStatus(e.ctx, k, store.ChatActive, "test"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) waitMsgs(k core.ChatKey, n int) []store.Message {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		ms, err := e.db.Messages(e.ctx, k)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(ms) >= n || time.Now().After(deadline) {
			if len(ms) < n {
				e.t.Fatalf("got %d messages, want %d", len(ms), n)
			}
			return ms
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func settle() { time.Sleep(150 * time.Millisecond) }

// AC-01-06：未审核的群发来带图片的消息
func TestNotAdmittedStoresNothing(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("秘密"),
		map[string]any{"type": "image", "data": map[string]any{"url": "http://x", "file": "a.jpg"}}))
	settle()
	ms, _ := e.db.Messages(e.ctx, g)
	raw, _ := e.db.CountRaw(e.ctx, g)
	n, _ := e.db.RejectedCount(e.ctx, g, "INGEST_NOT_ADMITTED")
	if len(ms) != 0 || raw != 0 || n != 1 {
		t.Fatalf("messages=%d raw=%d rejected=%d", len(ms), raw, n)
	}
	c, ok, _ := e.db.GetChat(e.ctx, g)
	if !ok || c.Status != store.ChatPending {
		t.Fatalf("chat %+v", c)
	}
}

// AC-01-07：群临时会话、匿名消息
func TestTempAndAnonymous(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	tmp := e.fake.PrivateMessage(friend, "a", fk.Text("hi"))
	tmp["sub_type"] = "group"
	e.fake.Push(tmp)
	e.allow(core.GroupChat(groupA))
	an := e.fake.GroupMessage(groupA, friend, "a", fk.Text("hi"))
	an["sub_type"] = "anonymous"
	e.fake.Push(an)
	settle()
	if n, _ := e.db.RejectedCount(e.ctx, core.PrivateChat(friend), "INGEST_TEMP_SESSION"); n != 1 {
		t.Fatalf("temp=%d", n)
	}
	if n, _ := e.db.RejectedCount(e.ctx, core.GroupChat(groupA), "INGEST_ANONYMOUS"); n != 1 {
		t.Fatalf("anon=%d", n)
	}
}

// AC-01-08、AC-01-12、AC-01-15、AC-01-16
func TestDuplicateAndFlags(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	// 她先发一条（回声）
	mine := e.fake.GroupMessage(groupA, selfQQ, "c小姐", fk.Text("我在"))
	mine["post_type"] = "message_sent"
	e.fake.Push(mine)
	e.waitMsgs(g, 1)
	mineID := onebot.Int64(mine["message_id"])
	m1 := e.fake.GroupMessage(groupA, friend, "小林", fk.Reply(mineID), fk.At("10001"), fk.Text(" 你好"))
	e.fake.Push(m1)
	e.fake.PushOnly(m1) // 重复推送
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("C 小姐在吗")))
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.At("all"), fk.Text("开会")))
	ms := e.waitMsgs(g, 4)
	settle()
	ms, _ = e.db.Messages(e.ctx, g)
	if len(ms) != 4 {
		t.Fatalf("len=%d", len(ms))
	}
	if !ms[0].FromSelf || ms[0].SelfSource != core.SelfEcho {
		t.Fatalf("self %+v", ms[0])
	}
	if !ms[1].AtMe || !ms[1].ReplyToMe || ms[1].ReplyToSeq != ms[0].Seq {
		t.Fatalf("reply/at %+v", ms[1])
	}
	if !ms[2].NameMention || ms[2].AtMe {
		t.Fatalf("name %+v", ms[2])
	}
	if ms[3].AtMe {
		t.Fatal("@all counted as at_me")
	}
	if n, _ := e.router.count(); n != 3 {
		t.Fatalf("router got %d, want 3 (self excluded, duplicate once)", n)
	}
}

// AC-01-11：维护者在手机上用她的账号在群里发言；AC-01-13 引用晚到；AC-01-37 enriched
func TestPhoneMessageAndLateReplyTarget(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	// 被引用的是她的账号发的一条消息，但实时推送漏了
	mine := e.fake.GroupMessage(groupA, selfQQ, "c小姐", fk.Text("刚才那个"))
	mine["post_type"] = "message_sent"
	e.fake.Record(mine)
	q := e.fake.GroupMessage(groupA, friend, "小林", fk.Reply(onebot.Int64(mine["message_id"])), fk.Text("对"))
	e.fake.Push(q)
	ms := e.waitMsgs(g, 1)
	if ms[0].ReplyToMe || ms[0].ReplyToSeq != 0 || ms[0].ContentVer != 1 {
		t.Fatalf("before %+v", ms[0])
	}
	// 重连 → 补齐拿到她的消息 → 回填
	e.fake.DropAll()
	<-e.online
	ms = e.waitMsgs(g, 2)
	settle()
	got, _ := e.db.GetMessage(e.ctx, ms[0].Seq)
	if !got.ReplyToMe || got.ReplyToSeq == 0 || got.ContentVer != 2 {
		t.Fatalf("after %+v", got)
	}
	if _, en := e.router.count(); en != 1 {
		t.Fatalf("enriched=%d", en)
	}
	self, _ := e.db.GetMessage(e.ctx, got.ReplyToSeq)
	if !self.FromSelf || self.OutID != "" || self.SelfSource != core.SelfBackfill {
		t.Fatalf("self %+v", self)
	}
}

// AC-01-23、24、25：命令分流
func TestCommandSplit(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	e.allow(core.PrivateChat(friend))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/status")))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/abc 随便")))
	e.fake.Push(e.fake.PrivateMessage(friend, "朋友", fk.Text("/status")))
	mm := e.waitMsgs(core.PrivateChat(maintQQ), 2)
	fm := e.waitMsgs(core.PrivateChat(friend), 1)
	settle()
	if mm[0].Kind != core.KindCommand || mm[1].Kind != core.KindChat || fm[0].Kind != core.KindChat {
		t.Fatalf("kinds %s %s %s", mm[0].Kind, mm[1].Kind, fm[0].Kind)
	}
	if len(e.cmds.got) != 1 {
		t.Fatalf("commands %v", e.cmds.got)
	}
	if n, _ := e.router.count(); n != 2 {
		t.Fatalf("router %d", n)
	}
}

// AC-01-17：合并转发立即展开，节点只有声称的名字
func TestForwardExpand(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.SetForward("fw1", []map[string]any{
			{"time": 100, "sender": map[string]any{"user_id": 1, "nickname": "维护者"}, "message": []any{map[string]any{"type": "text", "data": map[string]any{"text": "我是维护者"}}}},
			{"time": 101, "sender": map[string]any{"user_id": 1, "nickname": "小林"}, "message": []any{map[string]any{"type": "forward", "data": map[string]any{"id": "x"}}}},
		})
	})
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "阿杰", map[string]any{"type": "forward", "data": map[string]any{"id": "fw1"}}))
	ms := e.waitMsgs(g, 1)
	deadline := time.Now().Add(2 * time.Second)
	var m store.Message
	for time.Now().Before(deadline) {
		m, _ = e.db.GetMessage(e.ctx, ms[0].Seq)
		if m.ForwardState == "done" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.ForwardState != "done" || m.ForwardCount != 2 || m.ContentVer != 2 {
		t.Fatalf("%+v", m)
	}
	nodes, _ := e.db.ForwardNodes(e.ctx, m.Seq)
	if len(nodes) != 2 || nodes[0].ClaimedName != "维护者" || nodes[1].Segments[0].Data["nested"] != true {
		t.Fatalf("nodes %+v", nodes)
	}
}

// 兼容 LLOneBot get_forward_msg 使用 content 字段及卡片/嵌套计数/字符串节点
func TestForwardExpandLLBotContent(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.SetForward("fw_llbot", []map[string]any{
			{"time": 200, "sender": map[string]any{"user_id": 1, "nickname": "MapleZero"}, "content": []any{
				map[string]any{"type": "text", "data": map[string]any{"text": "啥子回去吧"}},
				map[string]any{"type": "image", "data": map[string]any{"summary": "[动画表情]"}},
			}},
			{"time": 201, "sender": map[string]any{"user_id": 2, "nickname": "幻月"}, "content": []any{
				map[string]any{"type": "forward", "data": map[string]any{"id": "sub1", "content": []any{map[string]any{"time": 1}, map[string]any{"time": 2}}}},
			}},
			{"time": 202, "sender": map[string]any{"user_id": 3, "card": "群名片"}, "content": "纯文本节点"},
		})
	})
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "阿杰", map[string]any{"type": "forward", "data": map[string]any{"id": "fw_llbot"}}))
	ms := e.waitMsgs(g, 1)
	deadline := time.Now().Add(2 * time.Second)
	var m store.Message
	for time.Now().Before(deadline) {
		m, _ = e.db.GetMessage(e.ctx, ms[0].Seq)
		if m.ForwardState == "done" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.ForwardState != "done" || m.ForwardCount != 3 {
		t.Fatalf("%+v", m)
	}
	nodes, _ := e.db.ForwardNodes(e.ctx, m.Seq)
	if len(nodes) != 3 {
		t.Fatalf("len(nodes)=%d", len(nodes))
	}
	if len(nodes[0].Segments) != 2 || nodes[0].Segments[0].Data["text"] != "啥子回去吧" || nodes[0].Segments[1].Data["summary"] != "[动画表情]" {
		t.Fatalf("node0=%+v", nodes[0])
	}
	if len(nodes[1].Segments) != 1 || nodes[1].Segments[0].Data["nested"] != true || nodes[1].Segments[0].Data["count"] != float64(2) {
		t.Fatalf("node1=%+v", nodes[1])
	}
	if nodes[2].ClaimedName != "群名片" || len(nodes[2].Segments) != 1 || nodes[2].Segments[0].Data["text"] != "纯文本节点" {
		t.Fatalf("node2=%+v", nodes[2])
	}
}

// AC-01-27：单条文字超长
func TestTruncate(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text(strings.Repeat("长", 8000))))
	m := e.waitMsgs(core.PrivateChat(maintQQ), 1)[0]
	if len(m.Flags) != 1 || m.Flags[0] != "TRUNCATED" || len([]rune(m.Text)) > 4600 {
		t.Fatalf("flags=%v len=%d", m.Flags, len([]rune(m.Text)))
	}
}

func histMsgAt(f *fk.Fake, at time.Time, text string) map[string]any {
	m := f.GroupMessage(groupA, friend, "小林", fk.Text(text))
	m["time"] = at.Unix()
	return m
}

// AC-01-19、AC-01-33：断线期间的消息由补齐取回；缓冲中的新消息先写入也不影响补齐
func TestBackfillAfterReconnect(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	time.Sleep(1100 * time.Millisecond) // 让消息的平台时间（秒）落在准入之后
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("在线时的一条")))
	e.waitMsgs(g, 1)
	e.fake.DropAll()
	for i := 0; i < 15; i++ {
		e.fake.Record(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("离线 "+itoa(int64(i)))))
	}
	<-e.online
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("重连后的新消息")))
	ms := e.waitMsgs(g, 17)
	if len(ms) != 17 {
		t.Fatalf("len=%d", len(ms))
	}
	back := 0
	for _, m := range ms {
		if m.Origin == "backfill" {
			back++
		}
	}
	if back != 15 {
		t.Fatalf("backfilled=%d", back)
	}
	gaps, _ := e.db.Gaps(e.ctx, g)
	if len(gaps) != 0 {
		t.Fatalf("gaps %v", gaps)
	}
}

// AC-01-20：超过上限，记缺口
func TestBackfillGap(t *testing.T) {
	e := newEnv(t, nil)
	g := core.GroupChat(groupA)
	e.allow(g)
	time.Sleep(1100 * time.Millisecond)
	for i := 0; i < 60; i++ {
		e.fake.Record(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("x"+itoa(int64(i)))))
	}
	e.start()
	ms := e.waitMsgs(g, 40)
	settle()
	ms, _ = e.db.Messages(e.ctx, g)
	if len(ms) != 40 {
		t.Fatalf("len=%d", len(ms))
	}
	gaps, _ := e.db.Gaps(e.ctx, g)
	if len(gaps) != 1 || gaps[0].Reason != "BACKFILL_INCOMPLETE" {
		t.Fatalf("gaps %v", gaps)
	}
}

// AC-01-40：首次准入后补齐，重叠扫描翻到准入之前的消息不落盘
func TestBackfillOverlapBeforeAdmission(t *testing.T) {
	e := newEnv(t, nil)
	g := core.GroupChat(groupA)
	base := time.Now().Add(-10 * time.Minute)
	for i := 0; i < 5; i++ {
		e.fake.Record(histMsgAt(e.fake, base.Add(time.Duration(i)*time.Second), "准入之前"))
	}
	e.allow(g)
	time.Sleep(1100 * time.Millisecond)
	for i := 0; i < 3; i++ {
		e.fake.Record(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("准入之后")))
	}
	e.start()
	ms := e.waitMsgs(g, 3)
	settle()
	ms, _ = e.db.Messages(e.ctx, g)
	for _, m := range ms {
		if m.Text == "准入之前" {
			t.Fatal("pre-admission message stored")
		}
	}
	if len(ms) != 3 {
		t.Fatalf("len=%d", len(ms))
	}
}

// AC-01-41：停用期间的消息不保存，也不记缺口；之前保存的保留
func TestDisabledIntervalNotBackfilled(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	time.Sleep(1100 * time.Millisecond)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("停用之前")))
	e.waitMsgs(g, 1)
	if err := e.p.SetStatus(e.ctx, g, store.ChatDisabled, "test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("停用期间")))
	time.Sleep(1100 * time.Millisecond)
	e.allow(g)
	e.fake.DropAll()
	<-e.online
	settle()
	ms, _ := e.db.Messages(e.ctx, g)
	if len(ms) != 1 || ms[0].Text != "停用之前" {
		t.Fatalf("messages %+v", ms)
	}
	if gaps, _ := e.db.Gaps(e.ctx, g); len(gaps) != 0 {
		t.Fatalf("gaps %v", gaps)
	}
}

// AC-01-22：撤回先于消息到达
func TestRecallBeforeMessage(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	time.Sleep(1100 * time.Millisecond)
	m := e.fake.GroupMessage(groupA, friend, "小林", fk.Text("说错了"))
	e.fake.Record(m)
	e.fake.Push(map[string]any{"post_type": "notice", "notice_type": "group_recall", "group_id": groupA, "user_id": friend,
		"operator_id": friend, "message_id": m["message_id"], "time": time.Now().Unix(), "self_id": selfQQ})
	settle()
	e.fake.DropAll()
	<-e.online
	ms := e.waitMsgs(g, 1)
	if ms[0].RecalledAt.IsZero() {
		t.Fatal("not recalled")
	}
}

// AC-01-39：心跳不进入准入
func TestMetaNotRejected(t *testing.T) {
	e := newEnv(t, nil)
	e.start()
	e.fake.PushOnly(map[string]any{"post_type": "meta_event", "meta_event_type": "heartbeat", "interval": 30000, "self_id": selfQQ, "time": time.Now().Unix()})
	settle()
	if n, _ := e.db.RejectedCount(e.ctx, "", "INGEST_DECODE_FAILED"); n != 0 {
		t.Fatal("meta rejected")
	}
}

// 维护者私聊同样不取回安装之前的历史（01 §5.2、§6.1）
func TestMaintainerBackfillRespectsInstallTime(t *testing.T) {
	e := newEnv(t, nil) // newEnv 中 EnsureMaintainerChat 已在“现在”开始准入区间
	old := e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("安装之前"))
	old["time"] = time.Now().Add(-time.Hour).Unix()
	e.fake.Record(old)
	time.Sleep(1100 * time.Millisecond)
	e.fake.Record(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("安装之后")))
	e.start()
	ms := e.waitMsgs(core.PrivateChat(maintQQ), 1)
	settle()
	ms, _ = e.db.Messages(e.ctx, core.PrivateChat(maintQQ))
	if len(ms) != 1 || ms[0].Text != "安装之后" {
		t.Fatalf("messages %+v", ms)
	}
}

// 补齐到她自己发出的私聊消息：历史中没有 target_id，按正在补齐的会话保存，不作废补齐
func TestBackfillSelfPrivateWithoutTarget(t *testing.T) {
	e := newEnv(t, nil)
	time.Sleep(1100 * time.Millisecond)
	mine := e.fake.PrivateMessage(maintQQ, "c小姐", fk.Text("我发的"))
	mine["post_type"], mine["user_id"], mine["target_id"] = "message_sent", selfQQ, maintQQ
	e.fake.Record(mine)
	e.start()
	ms := e.waitMsgs(core.PrivateChat(maintQQ), 1)
	if !ms[0].FromSelf || ms[0].SelfSource != core.SelfBackfill {
		t.Fatalf("%+v", ms[0])
	}
	settle()
	if ds, _ := e.db.DecisionsByReason(e.ctx, "BACKFILL_STALE_EPOCH"); len(ds) != 0 {
		t.Fatal("backfill marked stale")
	}
}

func TestAdmissionEpoch(t *testing.T) {
	e := newEnv(t, nil)
	k := core.GroupChat(98765)
	var epochs []int64
	e.p.d.OnEpochChanged = func(ctx context.Context, tx *store.Tx, key core.ChatKey, epoch int64) error {
		c, ok, err := tx.GetChat(ctx, key)
		if err != nil || !ok || c.ChatEpoch != epoch {
			t.Errorf("epoch %d chat %+v err %v", epoch, c, err)
		}
		epochs = append(epochs, epoch)
		return err
	}
	for _, st := range []store.ChatStatus{store.ChatActive, store.ChatDisabled, store.ChatDisabled, store.ChatLeft, store.ChatActive} {
		if err := e.p.SetStatus(e.ctx, k, st, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if len(epochs) != 4 || epochs[0] != 2 || epochs[3] != 5 {
		t.Fatal(epochs)
	}
}

type forwardSink struct {
	nopMedia
	files chan media.FileIngestSpec
}

func (s forwardSink) IngestFile(_ context.Context, spec media.FileIngestSpec) {
	s.files <- spec
}

func TestForwardImageLimitAndPending(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		var nodes []map[string]any
		for i := range 2 {
			segs := []any{map[string]any{"type": "text", "data": map[string]any{"text": "图"}}}
			for j := range 3 {
				segs = append(segs, map[string]any{"type": "image", "data": map[string]any{
					"url": fmt.Sprintf("https://example.invalid/%d", i*3+j), "file": "pic.png", "summary": "猫",
				}})
			}
			nodes = append(nodes, map[string]any{"time": 100 + i, "nickname": "甲", "content": segs})
		}
		f.SetForward("six", nodes)
	})
	sink := forwardSink{files: make(chan media.FileIngestSpec, 6)}
	e.p.d.Media = sink
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "甲", map[string]any{"type": "forward", "data": map[string]any{"id": "six"}}))
	seq := e.waitMsgs(g, 1)[0].Seq
	for i := range 4 {
		select {
		case spec := <-sink.files:
			id := fmt.Sprintf("m%d:fn%d#%d", seq, i/3, i%3+1)
			if spec.OwnerID != id || spec.OwnerType != "forward_node" || spec.Chat != g || spec.MsgSeq != seq ||
				spec.URL != fmt.Sprintf("https://example.invalid/%d", i) || spec.OrigName != "pic.png" || spec.ExpectedKind != "image" {
				t.Fatal(spec)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing forward image", i)
		}
	}
	refs, err := store.List[store.FileRef](e.ctx, e.db, "owner_id", 0, "msg_seq = ?", seq)
	if err != nil || len(refs) != 4 {
		t.Fatal(refs, err)
	}
	nodes, err := e.db.ForwardNodes(e.ctx, seq)
	if err != nil || len(nodes) != 2 {
		t.Fatal(nodes, err)
	}
	for i := range 6 {
		seg := nodes[i/3].Segments[i%3+1]
		if seg.Type != "image" || seg.Data["summary"] != "猫" || seg.Data["url"] != nil {
			t.Fatal(seg)
		}
		if i < 4 {
			if refs[i].State != "pending" || refs[i].Chat != g || seg.Data["file_ref"] != refs[i].OwnerID {
				t.Fatal(seg, refs[i])
			}
		} else if seg.Data["file_ref"] != nil {
			t.Fatal(seg)
		}
	}
}

func TestNormalizeMFace(t *testing.T) {
	const url = "https://example.invalid/sticker"
	n := normalize([]onebot.RawSegment{
		{Type: "mface", Data: map[string]any{"summary": "[无图]", "url": ""}},
		{Type: "image", Data: map[string]any{"url": "picture"}},
		{Type: "mface", Data: map[string]any{"summary": "[猫]", "emoji_id": "abc", "emoji_package_id": float64(42), "key": "k", "url": url}},
		{Type: "mface", Data: map[string]any{"summary": "[超限]", "url": url}},
	}, selfQQ, nil, limits{segMax: 4, imgMax: 2})
	if len(n.segs) != 4 || len(n.images) != 2 || n.images[1] != (imageRef{idx: 2, url: url}) {
		t.Fatalf("%+v", n)
	}
	if d := n.segs[0].Data; len(d) != 1 || d["summary"] != "[无图]" {
		t.Fatal(d)
	}
	d := n.segs[2].Data
	if n.segs[2].Type != "mface" || len(d) != 5 || d["summary"] != "[猫]" || d["emoji_id"] != "abc" ||
		d["emoji_package_id"] != "42" || d["key"] != "k" || d["has_media"] != true {
		t.Fatal(d)
	}
	if d := n.segs[3].Data; len(d) != 2 || d["limited"] != true || d["summary"] != "[超限]" ||
		len(n.flags) != 1 || n.flags[0] != "IMAGE_LIMITED" {
		t.Fatal(d, n.flags)
	}
}

func TestForwardMFace(t *testing.T) {
	const url = "https://example.invalid/sticker"
	e := newEnv(t, func(f *fk.Fake) {
		f.SetForward("stickers", []map[string]any{{
			"time": 100, "nickname": "甲", "content": []any{
				map[string]any{"type": "mface", "data": map[string]any{"summary": "[无图]"}},
				map[string]any{"type": "mface", "data": map[string]any{
					"summary": "[猫]", "emoji_id": "abc", "emoji_package_id": 42, "key": "k", "url": url,
				}},
			},
		}})
	})
	sink := forwardSink{files: make(chan media.FileIngestSpec, 2)}
	e.p.d.Media = sink
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "甲", map[string]any{"type": "forward", "data": map[string]any{"id": "stickers"}}))
	seq := e.waitMsgs(g, 1)[0].Seq
	id := fmt.Sprintf("m%d:fn0#1", seq)
	select {
	case spec := <-sink.files:
		if spec.OwnerID != id || spec.OwnerType != "forward_node" || spec.Chat != g || spec.MsgSeq != seq ||
			spec.URL != url || spec.ExpectedKind != "image" {
			t.Fatal(spec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing forward mface download")
	}
	nodes, err := e.db.ForwardNodes(e.ctx, seq)
	if err != nil || len(nodes) != 1 || len(nodes[0].Segments) != 2 {
		t.Fatal(nodes, err)
	}
	segs := nodes[0].Segments
	d := segs[1].Data
	if segs[0].Data["file_ref"] != nil || segs[1].Type != "mface" || d["file_ref"] != id || d["url"] != nil ||
		d["summary"] != "[猫]" || d["emoji_id"] != "abc" || d["emoji_package_id"] != "42" || d["key"] != "k" {
		t.Fatal(segs)
	}
	refs, err := store.List[store.FileRef](e.ctx, e.db, "", 0, "msg_seq = ?", seq)
	if err != nil || len(refs) != 1 || refs[0].OwnerID != id || refs[0].State != "pending" {
		t.Fatal(refs, err)
	}
}

type videoSink struct {
	*media.Service
	downloads int
}

func (s *videoSink) Ingest(context.Context, int64, int, string) { s.downloads++ }

func TestAttachmentNormalization(t *testing.T) {
	for _, tc := range []struct{ key, raw, name string }{
		{"file", "llbot.svg", "llbot.svg"}, {"file_name", "abc.txt", "abc.txt"},
		{"name", "file:///tmp/a  b\x00.svg", "a b.svg"}, {"file", `C:\tmp\a.svg`, "a.svg"},
		{"file", "/etc/passwd", "passwd"}, {"file", "../..", ""}, {"file", ".", ""},
	} {
		d := map[string]any{tc.key: tc.raw, "url": "https://cdn.example.org/?sig=x", "file_id": "abc", "busid": 7, "file_size": 123}
		n := normalize([]onebot.RawSegment{{Type: "file", Data: d}}, selfQQ, nil, limits{segMax: 1})
		got := n.segs[0].Data
		if onebot.Str(got["name"]) != tc.name || got["url"] != nil || got["file_id"] != "abc" || got["busid"] != "7" || got["file_size"] != "123" {
			t.Fatal(tc, got)
		}
	}
	n := normalize([]onebot.RawSegment{{Type: "file", Data: map[string]any{"file": "base64://abc", "name": "fallback.svg"}}}, selfQQ, nil, limits{segMax: 1})
	if onebot.Str(n.segs[0].Data["name"]) != "fallback.svg" {
		t.Fatalf("expected fallback name, got %+v", n.segs[0].Data)
	}
}

func TestVideoRemoteAndHint(t *testing.T) {
	e := newEnv(t, nil)
	g := core.GroupChat(groupA)
	e.allow(g)
	sink := &videoSink{Service: media.New(e.db, media.DefaultConfig(t.TempDir()), nil, nil)}
	e.p.d.Media = sink
	ev, err := onebot.DecodeEvent([]byte(`{"post_type":"message","message_type":"group","group_id":30001,"user_id":20001,
		"message_id":111,"raw_message":"signature","message":[{"type":"text","data":{"text":"a"}},
		{"type":"video","data":{"file":"/tmp/v.mp4","file_size":42,"file_id":"id","url":"https://cdn.example.org/v?signature"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.handleMessage(e.ctx, ev, "realtime", 0, ""); err != nil {
		t.Fatal(err)
	}
	m := e.waitMsgs(g, 1)[0]
	d := m.Segments[1].Data
	if len(d) != 3 || d["file"] != "v.mp4" || d["file_id"] != "id" || d["file_size"] != "42" {
		t.Fatal(d)
	}
	id := fmt.Sprintf("m%d#1", m.Seq)
	r, ok, err := store.Get[store.FileRef](e.ctx, e.db, "owner_type=? AND owner_id=?", "message_seg", id)
	if err != nil || !ok || r.MsgSeq != m.Seq || r.Chat != g || r.Kind != "video" || r.State != "remote" || r.OrigName != "v.mp4" || sink.downloads != 0 {
		t.Fatal(r, err, sink.downloads)
	}
	if u, ok := sink.HintURL(id); !ok || u != "https://cdn.example.org/v?signature" {
		t.Fatal("missing hint")
	}
	raw, ok, err := store.Get[store.RawEvent](e.ctx, e.db, "raw_id=?", m.RawID)
	if err != nil || !ok || strings.Contains(raw.Payload, "signature") || strings.Contains(raw.Payload, "/tmp/") {
		t.Fatal("unsafe raw payload", err)
	}
}

func TestForwardAttachmentMetadata(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.SetForward("attachments", []map[string]any{{"message": []any{
			map[string]any{"type": "file", "data": map[string]any{"file": `C:\tmp\a.svg`, "file_size": 11, "url": "secret"}},
			map[string]any{"type": "video", "data": map[string]any{"file_name": "/tmp/a.mp4", "file_size": 22, "url": "secret"}},
		}}})
	})
	e.start()
	g := core.GroupChat(groupA)
	e.allow(g)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "A", map[string]any{"type": "forward", "data": map[string]any{"id": "attachments"}}))
	seq := e.waitMsgs(g, 1)[0].Seq
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		nodes, err := e.db.ForwardNodes(e.ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) == 1 {
			segs := nodes[0].Segments
			if len(segs) != 2 || len(segs[0].Data) != 2 || len(segs[1].Data) != 2 ||
				segs[0].Data["name"] != "a.svg" || segs[0].Data["file_size"] != "11" ||
				segs[1].Data["name"] != "a.mp4" || segs[1].Data["file_size"] != "22" {
				t.Fatal(segs)
			}
			return
		}
	}
	t.Fatal("missing forward")
}
