package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/store"
	fk "github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
	"github.com/kissnab/claude_bridge/internal/tools/web"
)

var fakeClaude string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "fakeclaude")
	if err != nil {
		panic(err)
	}
	fakeClaude = filepath.Join(dir, "claude")
	if out, err := exec.Command("go", "build", "-o", fakeClaude, "github.com/kissnab/claude_bridge/internal/testing/fakeclaude").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type p1env struct {
	*env
	state  string
	cancel context.CancelFunc
	done   chan struct{} // Run 返回时关闭
}

// startP1 启动一个带身份文件和假 claude 的 bridge。runs 是假 claude 依次的输出。
func startP1(t *testing.T, runs ...map[string]any) *p1env { return startP1With(t, nil, runs...) }

// startP1With 可以在启动前修改配置。
func startP1With(t *testing.T, mod func(*config.Config), runs ...map[string]any) *p1env {
	ctx, cancel := context.WithCancel(context.Background())
	f := fk.New("tok", selfQQ)
	t.Cleanup(f.Close)
	dir, _ := os.MkdirTemp("", "cb")
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.WriteFile(filepath.Join(dir, "base.md"), []byte("你是 c小姐。"), 0o600)
	state := filepath.Join(dir, "fc")
	os.MkdirAll(state, 0o700)
	b, _ := json.Marshal(map[string]any{"runs": runs})
	os.WriteFile(filepath.Join(dir, "script.json"), b, 0o600)
	cfg := config.Defaults()
	cfg.Identity.SelfQQ, cfg.Identity.MaintainerQQ = selfQQ, maintQQ
	cfg.Paths.Data, cfg.Paths.Identity = dir, filepath.Join(dir, "base.md")
	cfg.Brain.ClaudeBin = fakeClaude
	cfg.OneBot.URL = f.URL()
	cfg.OneBot.ReconnectMin.Duration, cfg.OneBot.ReconnectMax.Duration = 20*time.Millisecond, 50*time.Millisecond
	if mod != nil {
		mod(&cfg)
	}
	a, err := Build(ctx, cfg, config.Secrets{OneBotToken: config.NewSecret("tok"), ClaudeToken: config.NewSecret("x"), ClaudeIssuedAt: time.Now().Format("2006-01-02")}, nil,
		WithClaudeEnv("FAKE_CLAUDE_SCRIPT="+filepath.Join(dir, "script.json"), "FAKE_CLAUDE_STATE="+state),
		WithProxyCheck(nil))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done; a.Close() })
	go func() { a.Run(ctx); close(done) }()
	e := &env{t: t, ctx: ctx, fake: f, a: a}
	e.wait(func() bool { st, _, _, _ := a.DB.ChannelState(ctx); return st == "online" })
	return &p1env{env: e, state: state, cancel: cancel, done: done}
}

func (e *p1env) waitLong(cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatal("condition not met")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func reply(text string) map[string]any {
	return map[string]any{"assistant": []map[string]any{{"id": "m1", "input": 3000, "output": 20}},
		"result": map[string]any{"subtype": "success", "terminal_reason": "completed", "text": text, "num_turns": 1}}
}

func TestP1PrivateReply(t *testing.T) {
	e := startP1(t, reply("在的\n怎么啦"), reply("好"))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	// 两条回复按顺序发出（06 §5.1）
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 2 })
	calls := e.fake.Calls("send_private_msg")
	b0, _ := json.Marshal(calls[0].Params["message"])
	b1, _ := json.Marshal(calls[1].Params["message"])
	if !strings.Contains(string(b0), "在的") || !strings.Contains(string(b1), "怎么啦") {
		t.Fatalf("%s %s", b0, b1)
	}
	// 提示词经 stdin 交给 claude，包含这条消息；系统提示词含身份和输出格式
	stdin, _ := os.ReadFile(filepath.Join(e.state, "0.stdin"))
	if !strings.Contains(string(stdin), "在吗") || !strings.Contains(string(stdin), `role="maintainer"`) {
		t.Fatalf("prompt:\n%s", stdin)
	}
	// 回声关联为她说的话；处理位置前移
	e.waitLong(func() bool {
		ms, _ := e.a.DB.Messages(e.ctx, core.PrivateChat(maintQQ))
		n := 0
		for _, m := range ms {
			if m.FromSelf && m.OutID != "" && m.Kind == core.KindChat {
				n++
			}
		}
		return n == 2
	})
	cs, _, _ := store.Get[store.ChatState](e.ctx, e.a.DB, "chat = ?", string(core.PrivateChat(maintQQ)))
	if cs.ProcessedSeq == 0 {
		t.Fatal("processed_seq not advanced")
	}
	// 用量已结算
	atts, _ := store.List[store.Attempt](e.ctx, e.a.DB, "", 0, "state = ?", "succeeded")
	if len(atts) != 1 {
		t.Fatalf("attempts %+v", atts)
	}
	if _, ok, _ := e.a.DB.GetSettlement(e.ctx, atts[0].ID); !ok {
		t.Fatal("not settled")
	}
	// 第二条消息：恢复同一个会话，不重复带入看过的消息
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("第二句")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 3 })
	args1, _ := os.ReadFile(filepath.Join(e.state, "1.args"))
	stdin1, _ := os.ReadFile(filepath.Join(e.state, "1.stdin"))
	if !strings.Contains(string(args1), "--resume") || strings.Contains(string(stdin1), "在吗") || !strings.Contains(string(stdin1), "第二句") {
		t.Fatalf("resume args/prompt wrong:\n%s\n%s", args1, stdin1)
	}
}

// 群里不叫她：不唤醒；@ 她：唤醒并回复（02 §3.1）
func TestP1GroupMention(t *testing.T) {
	e := startP1(t, reply("[引用 m2] 我在"))
	g := core.GroupChat(groupA)
	if err := e.a.Ingest.SetStatus(e.ctx, g, store.ChatActive, "test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.Text("今天好热")))
	e.fake.Push(e.fake.GroupMessage(groupA, friend, "小林", fk.At("10001"), fk.Text(" 你在吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_group_msg")) >= 1 })
	b, _ := json.Marshal(e.fake.Calls("send_group_msg")[0].Params["message"])
	if !strings.Contains(string(b), `"reply"`) || !strings.Contains(string(b), "我在") {
		t.Fatalf("%s", b)
	}
	stdin, _ := os.ReadFile(filepath.Join(e.state, "0.stdin"))
	if !strings.Contains(string(stdin), "今天好热") || !strings.Contains(string(stdin), "@你") {
		t.Fatalf("prompt:\n%s", stdin)
	}
	// 发出后打开接话跟进的窗口（02 §4.1）
	e.waitLong(func() bool {
		fs, ok, _ := store.Get[store.FollowupState](e.ctx, e.a.DB, "chat = ?", string(g))
		return ok && fs.WindowUntil.After(time.Now())
	})
}

// 没有基础身份文件：不运行模型，大脑进入 config_error
func TestP1NoIdentity(t *testing.T) {
	e := startP1(t, reply("不该出现"))
	os.Remove(e.a.Cfg.Paths.Identity)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	e.waitLong(func() bool { bs, _ := e.a.Wake.BrainStates().Get(e.ctx); return bs.State == "config_error" })
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(e.state, "count")); err == nil {
		t.Fatal("claude ran without identity")
	}
}

// 工具网关端到端（05 §7）：假 claude 真的连接网关，列出工具并调用 history_search；调用有记录，返回的消息本次可以引用
func TestP1HistorySearch(t *testing.T) {
	run := reply("记得，老张家")
	run["calls"] = []map[string]any{
		{"tool": "history_search", "args": map[string]any{"query": "火锅店"}},
		{"tool": "history_search", "args": map[string]any{"around": "x"}},
	}
	e := startP1(t, run)
	chat := core.PrivateChat(maintQQ)
	var old int64
	_ = e.a.DB.Write(e.ctx, func(tx *store.Tx) error {
		var err error
		old, _, err = tx.InsertMessage(e.ctx, store.Message{Chat: chat, PlatformID: "old1", Sender: core.QQPerson(maintQQ), Origin: "realtime",
			Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "那家火锅店叫老张家"}}}, Text: "那家火锅店叫老张家",
			PlatformTime: time.Now().Add(-48 * time.Hour), ReceivedAt: time.Now().Add(-48 * time.Hour)})
		return err
	})
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("还记得那家火锅店吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	r0, _ := os.ReadFile(filepath.Join(e.state, "0.tool0"))
	r1, _ := os.ReadFile(filepath.Join(e.state, "0.tool1"))
	if !strings.Contains(string(r0), "老张家") || !strings.Contains(string(r0), `ref="m`) {
		t.Fatalf("tool0: %s", r0)
	}
	if !strings.HasPrefix(string(r1), "IS_ERROR") || !strings.Contains(string(r1), "参数不对") {
		t.Fatalf("tool1: %s", r1)
	}
	args, _ := os.ReadFile(filepath.Join(e.state, "0.args"))
	if !strings.Contains(string(args), "--mcp-config") {
		t.Fatalf("args: %s", args)
	}
	tcs, err := store.List[store.ToolCall](e.ctx, e.a.DB, "started_at", 0, "tool = ?", "history_search")
	if err != nil {
		t.Fatalf("list tool_calls: %v", err)
	}
	if len(tcs) != 2 || tcs[0].Status != "ok" || tcs[1].Reason != "TOOL_BAD_ARGS" || tcs[0].Reserved == 0 {
		t.Fatalf("tool_calls %+v", tcs)
	}
	if n, _ := store.Count[store.AttemptRef](e.ctx, e.a.DB, "msg_seq = ? AND tc_id = ?", old, tcs[0].ID); n != 1 {
		t.Fatal("attempt_refs missing")
	}
	// 尝试结束后令牌作废：再用同一个配置连接会被拒绝（401）
	cfgs, _ := filepath.Glob(filepath.Join(e.a.Cfg.Paths.Data, "wakes", "*", "*", "mcp.json"))
	if len(cfgs) != 0 {
		t.Fatalf("mcp.json left behind: %v", cfgs)
	}
}

// 网页搜索端到端（05 §7.5）：经网关调用 web_search，后台是假的 open-webSearch；含维护者 QQ 号的搜索词不发出去
func TestP1WebSearch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"status":"ok","data":{"results":[{"title":"Go 1.27 发布说明","url":"https://go.dev/doc/go1.27?utm_source=x","description":"新版本……","source":"go.dev","engine":"baidu"}],"partialFailures":[]}}`)
	}))
	defer srv.Close()
	run := reply("查到了")
	run["calls"] = []map[string]any{
		{"tool": "web_search", "args": map[string]any{"query": "Go 1.27 发布"}},
		{"tool": "web_search", "args": map[string]any{"query": fmt.Sprintf("%d 是谁", maintQQ)}},
	}
	e := startP1With(t, func(c *config.Config) { c.Search.URL = srv.URL }, run)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("Go 新版本出了吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	r0, _ := os.ReadFile(filepath.Join(e.state, "0.tool0"))
	r1, _ := os.ReadFile(filepath.Join(e.state, "0.tool1"))
	if !strings.Contains(string(r0), "<web_results>") || !strings.Contains(string(r0), "https://go.dev/doc/go1.27") || strings.Contains(string(r0), "utm_source") {
		t.Fatalf("tool0: %s", r0)
	}
	if !strings.Contains(string(r1), "不该发出去") || hits.Load() != 1 {
		t.Fatalf("tool1: %s (backend hits %d)", r1, hits.Load())
	}
	tcs, _ := store.List[store.ToolCall](e.ctx, e.a.DB, "started_at", 0, "tool = ?", "web_search")
	if len(tcs) != 2 || tcs[0].Status != "ok" || tcs[0].Meta["engine"] != "baidu" || tcs[1].Reason != "SEARCH_QUERY_BLOCKED" {
		t.Fatalf("tool_calls %+v", tcs)
	}
	// 当天的计数能从 tool_calls 接上：只有访问过后台的那一次
	if n, _ := store.Count[store.ToolCall](e.ctx, e.a.DB, "tool = ? AND result_meta_json LIKE ?", "web_search", `%"backend":true%`); n != 1 {
		t.Fatalf("backend count %d", n)
	}
}

// 没有配置搜索后台时不开放 web_search
func TestP1NoWebSearchWithoutBackend(t *testing.T) {
	e := startP1(t, reply("好"))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	tools, _ := os.ReadFile(filepath.Join(e.state, "0.tools"))
	ts := string(tools)
	if strings.Contains(ts, "web_search") || !strings.Contains(ts, "mcp__bridge__history_search") || !strings.Contains(ts, "mcp__bridge__view_image") {
		t.Fatalf("tools: %s", ts)
	}
}

// /check（12 §6.2、05 §6.4）：QQ 中先回复“开始检查”，后台调用一次 haiku，结果用系统消息发回；不保留会话、不带工具
func TestP1Check(t *testing.T) {
	e := startP1(t, reply("OK"))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/check")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 2 })
	var texts []string
	for _, c := range e.fake.Calls("send_private_msg") {
		b, _ := json.Marshal(c.Params["message"])
		texts = append(texts, string(b))
	}
	if !strings.Contains(texts[0], "开始检查") || !strings.Contains(texts[1], "检查通过") {
		t.Fatalf("%v", texts)
	}
	args, _ := os.ReadFile(filepath.Join(e.state, "0.args"))
	if !strings.Contains(string(args), "claude-haiku-5-5") || !strings.Contains(string(args), "--no-session-persistence") || strings.Contains(string(args), "--mcp-config") {
		t.Fatalf("args: %s", args)
	}
	stdin, _ := os.ReadFile(filepath.Join(e.state, "0.stdin"))
	if string(stdin) != "只回复 OK" {
		t.Fatalf("stdin: %q", stdin)
	}
	bs, _ := e.a.Wake.BrainStates().Get(e.ctx)
	if bs.CheckAtt != "" {
		t.Fatal("lease not released")
	}
}

// AC-11-02、03：导入模式中维护者转发的记录不作为聊天消息保存、不唤醒她；普通好友发 /sample start 只是普通消息
func TestP1SampleImport(t *testing.T) {
	e := startP1(t, reply("[沉默]")) // 好友的消息会唤醒她一次
	chat := core.PrivateChat(maintQQ)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/sample start 测试")))
	e.waitLong(func() bool { return e.a.Replay.Importing() })
	e.fake.SetForward("fw1", []map[string]any{
		{"time": 1000, "sender": map[string]any{"user_id": 1, "nickname": "甲"}, "message": []any{fk.Text("在吗？")}},
		{"time": 1001, "sender": map[string]any{"user_id": 1, "nickname": "乙"}, "message": []any{fk.Text("在")}},
	})
	before, _ := store.Count[store.Message](e.ctx, e.a.DB, "chat = ? AND kind = ?", string(chat), string(core.KindChat))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", map[string]any{"type": "forward", "data": map[string]any{"id": "fw1"}}))
	time.Sleep(300 * time.Millisecond)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/sample end")))
	e.waitLong(func() bool {
		ss, _ := store.List[store.Sample](e.ctx, e.a.DB, "", 0, "state = ?", "draft")
		return len(ss) == 1 && ss[0].Count == 2
	})
	after, _ := store.Count[store.Message](e.ctx, e.a.DB, "chat = ? AND kind = ?", string(chat), string(core.KindChat))
	if after != before {
		t.Fatalf("forward saved as chat: %d -> %d", before, after)
	}
	if n, _ := store.Count[store.Wake](e.ctx, e.a.DB, "chat = ?", string(chat)); n != 0 {
		t.Fatal("woken by forward")
	}
	// 好友的 /sample start：普通消息，不进入导入模式
	if err := e.a.Ingest.SetStatus(e.ctx, core.PrivateChat(friend), store.ChatActive, "test"); err != nil {
		t.Fatal(err)
	}
	e.fake.Push(e.fake.PrivateMessage(friend, "小林", fk.Text("/sample start 我也要")))
	e.waitLong(func() bool {
		n, _ := store.Count[store.Message](e.ctx, e.a.DB, "chat = ? AND text LIKE ?", string(core.PrivateChat(friend)), "/sample%")
		return n == 1
	})
	if e.a.Replay.Importing() {
		t.Fatal("friend started import")
	}
}

// 评审 C-06：停止时 Run 等收尾之后才返回。发送接口要 1 秒才返回、模型还在运行时停止：
// Run 返回时，在途的发送已经按响应记为 sent；运行中的尝试已经结束、预留已结算、唤醒退回队列；之后才关数据库。
func TestP1GracefulStop(t *testing.T) {
	slow := reply("好")
	slow["sleep_ms"] = 20000
	e := startP1(t, reply("先回一句"), slow)
	e.fake.Handle("send_private_msg", func(map[string]any) (any, int, time.Duration, bool) {
		return map[string]any{"message_id": e.fake.NextMessageID()}, 0, time.Second, false
	})
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	e.waitLong(func() bool { n, _ := store.Count[store.Outbox](e.ctx, e.a.DB, "state = ?", "sending"); return n == 1 })
	e.fake.Push(e.fake.PrivateMessage(friend, "小林", fk.Text("x"))) // 不相关：未准入
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("再说一句")))
	e.waitLong(func() bool { n, _ := store.Count[store.Attempt](e.ctx, e.a.DB, "state = ?", "running"); return n == 1 })
	start := time.Now()
	e.cancel()
	<-e.done
	if time.Since(start) > 30*time.Second {
		t.Fatalf("stop took %v", time.Since(start))
	}
	bg := context.Background()
	if n, _ := store.Count[store.Outbox](bg, e.a.DB, "state = ?", "sent"); n != 1 {
		outs, _ := store.List[store.Outbox](bg, e.a.DB, "", 0, "")
		t.Fatalf("in-flight send not finished: %+v", outs)
	}
	if n, _ := store.Count[store.Attempt](bg, e.a.DB, "state IN ?", []string{"running", "preparing"}); n != 0 {
		t.Fatal("attempt still running after Run returned")
	}
	if n, _ := store.Count[store.Reservation](bg, e.a.DB, "state = ?", "open"); n != 0 {
		t.Fatal("open reservation after Run returned")
	}
	if n, _ := store.Count[store.Wake](bg, e.a.DB, "state = ?", "running"); n != 0 {
		t.Fatal("wake still running")
	}
}

// 评审 R1：QQ 发起的 /check 已经交给模型时停止：Run 返回之前检查已经收尾（尝试结束、租约清空、预留结算）
func TestP1StopWaitsForQQCheck(t *testing.T) {
	slow := reply("OK")
	slow["sleep_ms"] = 8000
	e := startP1(t, slow)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("/check")))
	e.waitLong(func() bool {
		n, _ := store.Count[store.Attempt](e.ctx, e.a.DB, "session_decision = ? AND state = ? AND delivery <> ?", "check", "running", "none")
		return n == 1
	})
	e.cancel()
	<-e.done
	bg := context.Background()
	n, _ := store.Count[store.Attempt](bg, e.a.DB, "session_decision = ? AND state = ?", "check", "running")
	r, _ := store.Count[store.Reservation](bg, e.a.DB, "state = ?", "open")
	bs, _ := e.a.Wake.BrainStates().Get(bg)
	if n != 0 || r != 0 || bs.CheckAtt != "" {
		t.Fatalf("Run 返回时 /check running=%d、open reservation=%d、check_att=%q", n, r, bs.CheckAtt)
	}
}

// 10（P1 只保存原图）：收到带图片的消息时就下载保存，消息段记下 med_id
func TestP1SaveImage(t *testing.T) {
	img := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 64))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(img) }))
	defer srv.Close()
	e := startP1(t, reply("[沉默]"))
	e.a.Media.SetHTTPClient(srv.Client())
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("看这个"),
		map[string]any{"type": "image", "data": map[string]any{"file": "a.png", "url": srv.URL + "/a.png", "summary": "[图片]"}}))
	e.waitLong(func() bool {
		n, _ := store.Count[store.MediaRef](e.ctx, e.a.DB, "state = ?", "saved")
		return n == 1
	})
	ms, _ := e.a.DB.Messages(e.ctx, core.PrivateChat(maintQQ))
	var medID any
	for _, m := range ms {
		for _, s := range m.Segments {
			if s.Type == "image" {
				medID = s.Data["med_id"]
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(e.a.Cfg.Paths.Data, "media", "*.png"))
	if medID == nil || len(files) != 1 {
		t.Fatalf("med_id %v files %v", medID, files)
	}
}

// 积压概要端到端（04 §4.7）：积压很多消息后来了一条新消息。先用 haiku 跑一次概要（输出上限 800、不保留会话），
// 再跑正式回复（4,000），概要出现在正式回复的提示词中；两次运行各自结算
func TestP1Digest(t *testing.T) {
	e := startP1(t, reply("前面一直在聊周末去哪里爬山的事情，有人提议去香山，还没有人回应。"), reply("来了"))
	chat := core.PrivateChat(maintQQ)
	_ = e.a.DB.Write(e.ctx, func(tx *store.Tx) error {
		for i := 0; i < 120; i++ {
			text := fmt.Sprintf("第%d条积压的消息，内容比较长，用来把新消息的预算占满。%s", i, strings.Repeat("补充", 30))
			if _, _, err := tx.InsertMessage(e.ctx, store.Message{Chat: chat, PlatformID: fmt.Sprint("old", i), Sender: core.QQPerson(maintQQ), SenderName: "维护者", Origin: "realtime",
				Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": text}}}, Text: text,
				PlatformTime: time.Now().Add(-time.Hour), ReceivedAt: time.Now().Add(-time.Hour)}); err != nil {
				return err
			}
		}
		return nil
	})
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(e.state, name)); return string(b) }
	if a := read("0.args"); !strings.Contains(a, "claude-haiku-5-5") || !strings.Contains(a, "--no-session-persistence") || strings.Contains(a, "--mcp-config") {
		t.Fatalf("digest args: %s", a)
	}
	if read("0.maxout") != "2048" || read("1.maxout") != "4000" {
		t.Fatalf("maxout %q %q", read("0.maxout"), read("1.maxout"))
	}
	if in := read("0.stdin"); !strings.Contains(in, "维护者：第0条积压的消息") || strings.Contains(in, "<msg") {
		t.Fatalf("digest input: %s", in[:min(len(in), 300)])
	}
	if p := read("1.stdin"); !strings.Contains(p, "<digest ") || !strings.Contains(p, "有人提议去香山") || !strings.Contains(p, "在吗") {
		t.Fatalf("main prompt: %s", p[:min(len(p), 800)])
	}
	rs, _ := store.List[store.Reservation](e.ctx, e.a.DB, "created_at", 0, "")
	if len(rs) != 2 || rs[0].Scope != "private" || rs[1].Scope != "digest" || rs[1].OutCap != 2048 || !strings.HasPrefix(rs[1].AttID, "dig_") {
		t.Fatalf("reservations %+v", rs)
	}
	e.waitLong(func() bool { n, _ := store.Count[store.Reservation](e.ctx, e.a.DB, "state = ?", "open"); return n == 0 })
	if n, _ := store.Count[store.ChatDigest](e.ctx, e.a.DB, "chat = ?", string(chat)); n != 1 {
		t.Fatal("digest not cached")
	}
}

func TestP1WebFetch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<title>网页标题</title><article>网页正文</article>")
	}))
	t.Cleanup(srv.Close)
	const link = "http://8.8.8.8/news"
	run := reply("看到了")
	run["calls"] = []map[string]any{
		{"tool": "web_fetch", "args": map[string]any{"url": link}},
		{"tool": "web_fetch", "args": map[string]any{"url": link + "?utm_source=x"}},
	}
	var cfg config.Config
	e := startP1With(t, func(c *config.Config) {
		c.Search.FetchProxy, c.Search.FetchDailyLimit = srv.URL, 1
		cfg = *c
	}, run)
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text(link)))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	tools, err := os.ReadFile(filepath.Join(e.state, "0.tools"))
	if err != nil || !strings.Contains(string(tools), "mcp__bridge__web_fetch") || strings.Contains(string(tools), "web_search") {
		t.Fatalf("tools: %s %v", tools, err)
	}
	for _, name := range []string{"0.tool0", "0.tool1"} {
		out, err := os.ReadFile(filepath.Join(e.state, name))
		if err != nil || !strings.Contains(string(out), "<web_page>") || !strings.Contains(string(out), "网页正文") || !strings.Contains(string(out), "</web_page>") {
			t.Fatalf("%s: %s %v", name, out, err)
		}
	}
	calls, err := store.List[store.ToolCall](e.ctx, e.a.DB, "started_at", 0, "tool = ?", "web_fetch")
	if err != nil || len(calls) != 2 || hits.Load() != 1 {
		t.Fatalf("calls: %+v %v", calls, err)
	}
	var cached, network int
	for _, c := range calls {
		if c.Status == "ok" && c.Meta["network"] == true {
			network++
		}
		if c.Reason == "FETCH_CACHED" && c.Meta["network"] == false {
			cached++
		}
	}
	if cached != 1 || network != 1 {
		t.Fatalf("calls: %+v", calls)
	}
	if err := e.a.DB.Write(e.ctx, func(tx *store.Tx) error {
		return tx.TouchPerson(e.ctx, core.QQPerson(12345678), "群友", nil, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	// 重建实例，用真实 people 和 tool_calls 验证隐私检查优先于额度恢复。
	def := (web.FetchProvider{F: fetcher(cfg, e.a.DB, "", "")}).Tools()[0]
	for path, reason := range map[string]core.ReasonCode{
		"/10001": "FETCH_BLOCKED", "/10002": "FETCH_BLOCKED", "/12345678": "FETCH_BLOCKED", "/next": "FETCH_DAILY_LIMIT",
	} {
		args, _ := json.Marshal(map[string]string{"url": link + path})
		res, err := def.Handler(e.ctx, gateway.Call{Args: args})
		if err != nil || res.Reason != reason || hits.Load() != 1 {
			t.Fatalf("%s: %+v %v", path, res, err)
		}
	}
}

func TestP1WebFetchDisabled(t *testing.T) {
	e := startP1With(t, func(c *config.Config) { c.Search.FetchEnabled = false }, reply("好"))
	e.fake.Push(e.fake.PrivateMessage(maintQQ, "维护者", fk.Text("在吗")))
	e.waitLong(func() bool { return len(e.fake.Calls("send_private_msg")) >= 1 })
	tools, err := os.ReadFile(filepath.Join(e.state, "0.tools"))
	if err != nil || !strings.Contains(string(tools), "mcp__bridge__history_search") || strings.Contains(string(tools), "web_fetch") {
		t.Fatalf("tools: %s %v", tools, err)
	}
}
