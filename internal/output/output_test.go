package output

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ingest"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
)

const (
	selfQQ  = 10001
	maintQQ = 10002
)

type env struct {
	t    *testing.T
	ctx  context.Context
	fake *fk.Fake
	db   *store.DB
	s    *Sender
	p    *ingest.Processor
}

func newEnv(t *testing.T, setup func(*fk.Fake)) *env {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	if setup != nil {
		setup(f)
	}
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.OneBot.ActionTimeout.Duration = 300 * time.Millisecond
	cfg.Send.LateResponseWait.Duration = 300 * time.Millisecond
	cl := onebot.New(onebot.Options{URL: f.URL(), Token: "tok", SelfQQ: selfQQ, ActionTimeout: cfg.OneBot.ActionTimeout.Duration,
		HeartbeatMisses: 100, DefaultHeartbeat: time.Second, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond,
		ReconnectMaxOffline: 50 * time.Millisecond, FrameLimit: 4 << 20, PreauthBuffer: 100}, onebot.Hooks{}, nil)
	p := ingest.New(ingest.Deps{DB: db, Channel: cl, Identity: cfg.IdentityInfo(), Config: cfg})
	s := New(db, cl, p, cfg.IdentityInfo(), cfg, nil, nil)
	p.SetHooks(s, s)
	if err := p.EnsureMaintainerChat(ctx); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			select {
			case ev := <-cl.Events():
				p.Handle(ctx, ev)
			case <-ctx.Done():
				return
			}
		}
	}()
	go cl.Run(ctx)
	go s.Run(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for cl.State() != onebot.StateOnline {
		if time.Now().After(deadline) {
			t.Fatal("not online")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &env{t: t, ctx: ctx, fake: f, db: db, s: s, p: p}
}

func (e *env) waitOut(id string, want store.OutState) store.Outbox {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		o, err := e.db.GetOutbox(e.ctx, id)
		if err == nil && o.State == want {
			return o
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("outbox %s state=%s want %s", id, o.State, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (e *env) maintMsgs() []store.Message {
	ms, err := e.db.Messages(e.ctx, core.PrivateChat(maintQQ))
	if err != nil {
		e.t.Fatal(err)
	}
	return ms
}

// 回声先到、响应后到（E12 的正常时序）：一条记录，标为系统消息，她看不到（AC-12-06 的基础）
func TestSystemEchoFirst(t *testing.T) {
	e := newEnv(t, nil)
	id, err := e.s.SendSystem(e.ctx, "状态：正常")
	if err != nil {
		t.Fatal(err)
	}
	o := e.waitOut(id, store.OutSent)
	time.Sleep(100 * time.Millisecond)
	ms := e.maintMsgs()
	// 假 NapCat 先推回声再写响应，但响应直接交给等待的发送方，回声要排在事件队列中：负载高时可能响应先入库。
	// 两条路径都只产生一条记录、标为系统消息，这是这个用例要验证的
	if len(ms) != 1 {
		t.Fatalf("%+v", ms)
	}
	src := ms[0].SelfSource
	if ms[0].Kind != core.KindSystem || ms[0].OutID != id || (src != core.SelfEcho && src != core.SelfSendResponse) || ms[0].PlatformID != o.PlatformMessageID {
		t.Fatalf("%+v", ms)
	}
	if got, _ := e.db.SearchText(e.ctx, core.PrivateChat(maintQQ), "状态", 5); len(got) != 0 {
		t.Fatal("system message searchable")
	}
}

// AC-01-10：响应到了、回声始终没到：由响应写入
func TestSystemNoEcho(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) { f.NoEcho = true })
	id, _ := e.s.SendSystem(e.ctx, "hello")
	e.waitOut(id, store.OutSent)
	ms := e.maintMsgs()
	if len(ms) != 1 || ms[0].SelfSource != core.SelfSendResponse || ms[0].Kind != core.KindSystem || ms[0].RawID != "" {
		t.Fatalf("%+v", ms)
	}
}

// AC-06-34、AC-06-37：系统消息超时转为 unknown；之后回声到达、成功响应缺失 → 入库即隔离，搜索不到
func TestSuspectWhenResponseMissing(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.Handle("send_private_msg", func(map[string]any) (any, int, time.Duration, bool) { return nil, 0, 0, true })
	})
	id, _ := e.s.SendSystem(e.ctx, "告警：测试")
	e.waitOut(id, store.OutUnknown)
	time.Sleep(500 * time.Millisecond) // 确认等待已结束
	// 平台晚发出：回声到达
	ev := e.fake.PrivateMessage(maintQQ, "c小姐", fk.Text("告警：测试"))
	ev["post_type"], ev["user_id"], ev["target_id"] = "message_sent", selfQQ, maintQQ
	e.fake.Push(ev)
	time.Sleep(200 * time.Millisecond)
	ms := e.maintMsgs()
	if len(ms) != 1 || ms[0].Kind != core.KindSystemSuspect {
		t.Fatalf("%+v", ms)
	}
	if got, _ := e.db.SearchText(e.ctx, core.PrivateChat(maintQQ), "测试", 5); len(got) != 0 {
		t.Fatal("suspect searchable")
	}
}

// AC-06-37b：系统消息明确失败后，之后的账号消息不再被它隔离；失败也释放窗内的误隔离
func TestReleaseAfterFailure(t *testing.T) {
	release := make(chan struct{})
	e := newEnv(t, func(f *fk.Fake) {
		f.Handle("send_private_msg", func(map[string]any) (any, int, time.Duration, bool) {
			<-release
			return nil, 100, 0, false
		})
	})
	id, _ := e.s.SendSystem(e.ctx, "x")
	e.waitOut(id, store.OutSending)
	// 发送中，维护者用她的账号在手机上发了一条
	ev := e.fake.PrivateMessage(maintQQ, "c小姐", fk.Text("手机发的"))
	ev["post_type"], ev["user_id"], ev["target_id"] = "message_sent", selfQQ, maintQQ
	e.fake.Push(ev)
	time.Sleep(150 * time.Millisecond)
	if ms := e.maintMsgs(); len(ms) != 1 || ms[0].Kind != core.KindSystemSuspect {
		t.Fatalf("before %+v", ms)
	}
	close(release)
	e.waitOut(id, store.OutFailed)
	if ms := e.maintMsgs(); ms[0].Kind != core.KindChat {
		t.Fatalf("after %+v", ms)
	}
	// 放行的消息登记为暂缓的回声，04 下一次组装时补入（04 §4.1）
	if n, _ := store.Count[store.HeldMessage](e.ctx, e.db, "msg_seq = ?", e.maintMsgs()[0].Seq); n != 1 {
		t.Fatal("not registered in held_messages")
	}
}

// 超时后晚到的成功响应：改为 sent，并关联
func TestLateResponse(t *testing.T) {
	e := newEnv(t, func(f *fk.Fake) {
		f.Handle("send_private_msg", func(map[string]any) (any, int, time.Duration, bool) {
			return map[string]any{"message_id": 777}, 0, 500 * time.Millisecond, false
		})
	})
	id, _ := e.s.SendSystem(e.ctx, "late")
	o := e.waitOut(id, store.OutSent)
	if o.PlatformMessageID != "777" || o.Reason != "SEND_CONFIRMED_LATE" {
		t.Fatalf("%+v", o)
	}
}

// 06 §8：重启时 sending 改为 unknown，不重发
func TestRecoverSending(t *testing.T) {
	ctx := context.Background()
	db, _ := store.Open(ctx, filepath.Join(t.TempDir(), "a.db"))
	defer db.Close()
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	now := time.Now()
	_ = db.Write(ctx, func(tx *store.Tx) error {
		if err := tx.InsertOutbox(ctx, store.Outbox{ID: "out_a", Source: "system", Chat: core.PrivateChat(maintQQ), Kind: "text", Text: "a",
			State: store.OutPending, PublishedAt: now, ExpiresAt: now.Add(time.Minute)}); err != nil {
			return err
		}
		_, err := tx.UpdateOutbox(ctx, "out_a", store.OutboxUpdate{To: store.OutSending, SendStartedAt: now})
		return err
	})
	s := New(db, nil, nil, cfg.IdentityInfo(), cfg, nil, nil)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	o, _ := db.GetOutbox(ctx, "out_a")
	if o.State != store.OutUnknown || o.ConfirmClosedAt.IsZero() {
		t.Fatalf("%+v", o)
	}
}

func TestReplySentHookSeesLinkedResponseInTransaction(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	p := ingest.New(ingest.Deps{DB: db, Identity: cfg.IdentityInfo(), Config: cfg})
	s := New(db, nil, p, cfg.IdentityInfo(), cfg, nil, nil)
	calls := 0
	s.OnReplySentTx = func(ctx context.Context, tx *store.Tx, o store.Outbox) error {
		calls++
		rows, err := store.EpisodeSources(ctx, tx, o.SesID)
		if err != nil || len(rows) != 1 || rows[0].Body != "已发送" || o.State != store.OutSent {
			t.Errorf("out=%+v rows=%+v err=%v", o, rows, err)
		}
		return err
	}
	for _, source := range []string{"reply", "system"} {
		o := store.Outbox{ID: source, Source: source, Chat: core.PrivateChat(maintQQ), State: store.OutSending, SesID: "patrol"}
		if err := db.Write(ctx, func(tx *store.Tx) error { return tx.InsertOutbox(ctx, o) }); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			s.succeeded(ctx, o, []core.Segment{{Type: "text", Data: map[string]any{"text": "已发送"}}}, source, false)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
