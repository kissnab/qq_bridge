// Package fakenapcat 是测试用的假 NapCat（00 §11.3）：一个本地 WebSocket 服务，可以推送脚本化的事件，
// 记录收到的动作，并按设定返回响应。行为按 NapCat 4.18.42 的实测（V0-结果 E08、E12）。
package fakenapcat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Call 是收到的一个动作。
type Call struct {
	Action string
	Params map[string]any
	At     time.Time
}

// Failure 作为 Handler 返回的 data 时，响应的 message 和 wording 是这段说明（模拟 NapCat 的失败说明）。
type Failure struct{ Wording string }

// Handler 处理一个动作，返回响应的 data、retcode。delay>0 时延迟返回；drop=true 时不返回（模拟超时）。
type Handler func(params map[string]any) (data any, retcode int, delay time.Duration, drop bool)

// Fake 是假 NapCat。
type Fake struct {
	Token  string
	SelfID int64
	srv    *httptest.Server

	mu          sync.Mutex
	conns       map[*websocket.Conn]context.CancelFunc
	calls       []Call
	handlers    map[string]Handler
	history     map[string][]map[string]any // 会话键 -> 消息（从早到晚）
	forwards    map[string][]map[string]any
	connCount   atomic.Int64
	nextMsgID   atomic.Int64
	online      atomic.Bool
	EchoFirst   bool // 发送时先推回声再返回响应（E12：41/41 回声先到）
	NoEcho      bool // 不推回声
	sendHandler Handler
}

// New 启动假 NapCat。
func New(token string, selfID int64) *Fake {
	f := &Fake{Token: token, SelfID: selfID, conns: map[*websocket.Conn]context.CancelFunc{}, handlers: map[string]Handler{},
		history: map[string][]map[string]any{}, forwards: map[string][]map[string]any{}, EchoFirst: true}
	f.nextMsgID.Store(1_000_000)
	f.online.Store(true)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// URL 返回 ws:// 地址。
func (f *Fake) URL() string { return "ws" + strings.TrimPrefix(f.srv.URL, "http") }

// Close 关闭服务。
func (f *Fake) Close() {
	f.DropAll()
	f.srv.Close()
}

// Connections 返回累计的连接次数，ActiveConnections 返回当前连接数（AC-12-23：只有一条连接）。
func (f *Fake) Connections() int64 { return f.connCount.Load() }

func (f *Fake) ActiveConnections() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

// Handle 设定某个动作的处理函数。
func (f *Fake) Handle(action string, h Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[action] = h
}

// Calls 返回收到的某个动作的全部调用；action 为空时返回全部。
func (f *Fake) Calls(action string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.calls {
		if action == "" || c.Action == action {
			out = append(out, c)
		}
	}
	return out
}

// AddHistory 在某个会话的历史中追加消息（供 get_*_msg_history 返回），不推送。
func (f *Fake) AddHistory(chat string, msgs ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history[chat] = append(f.history[chat], msgs...)
}

// SetForward 设定合并转发的内容。
func (f *Fake) SetForward(id string, nodes []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forwards[id] = nodes
}

// Push 向所有连接推送一个事件，同时把消息类事件记入历史（模拟平台保存了它）。
func (f *Fake) Push(ev map[string]any) {
	f.record(ev)
	f.PushOnly(ev)
}

// PushOnly 只推送，不记入历史。
func (f *Fake) PushOnly(ev map[string]any) {
	b, _ := json.Marshal(ev)
	f.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = c.Write(ctx, websocket.MessageText, b)
		cancel()
	}
}

// Record 只记入历史，不推送（模拟漏收的实时事件，E08）。
func (f *Fake) Record(ev map[string]any) { f.record(ev) }

func (f *Fake) record(ev map[string]any) {
	pt, _ := ev["post_type"].(string)
	if pt != "message" && pt != "message_sent" {
		return
	}
	key := chatOf(ev)
	if key == "" {
		return
	}
	f.mu.Lock()
	f.history[key] = append(f.history[key], ev)
	f.mu.Unlock()
}

func chatOf(ev map[string]any) string {
	if g := toInt(ev["group_id"]); g != 0 {
		return "qq:g:" + strconv.FormatInt(g, 10)
	}
	if ev["post_type"] == "message_sent" {
		return "qq:p:" + strconv.FormatInt(toInt(ev["target_id"]), 10)
	}
	return "qq:p:" + strconv.FormatInt(toInt(ev["user_id"]), 10)
}

// DropAll 断开所有连接。
func (f *Fake) DropAll() {
	f.mu.Lock()
	for c, cancel := range f.conns {
		cancel()
		c.Close(websocket.StatusGoingAway, "drop")
	}
	f.conns = map[*websocket.Conn]context.CancelFunc{}
	f.mu.Unlock()
}

// SetOnline 设置假后端的 QQ 账号在线态（供 get_status 返回）。
func (f *Fake) SetOnline(v bool) { f.online.Store(v) }

// Heartbeat 构造一条 OneBot 11 心跳 meta_event。
func (f *Fake) Heartbeat(online bool, interval time.Duration) map[string]any {
	return map[string]any{
		"post_type":       "meta_event",
		"meta_event_type": "heartbeat",
		"time":            time.Now().Unix(),
		"self_id":         f.SelfID,
		"interval":        interval.Milliseconds(),
		"status": map[string]any{
			"online": online,
			"good":   true,
		},
	}
}

// NextMessageID 分配一个平台消息 ID。
func (f *Fake) NextMessageID() int64 { return f.nextMsgID.Add(1) }

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	c.SetReadLimit(32 << 20) // 文转图的消息带 base64 图片，真实的 NapCat 也接受大帧
	f.connCount.Add(1)
	ctx, cancel := context.WithCancel(context.Background())
	// 令牌错误：握手仍然成功，随后发一条 retcode=1403 的响应并断开（E08）
	if r.Header.Get("Authorization") != "Bearer "+f.Token {
		b, _ := json.Marshal(map[string]any{"status": "failed", "retcode": 1403, "data": nil, "message": "token验证失败", "wording": "token验证失败"})
		_ = c.Write(ctx, websocket.MessageText, b)
		time.Sleep(50 * time.Millisecond)
		c.Close(websocket.StatusPolicyViolation, "token")
		cancel()
		return
	}
	f.mu.Lock()
	f.conns[c] = cancel
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, c)
		f.mu.Unlock()
		cancel()
		c.Close(websocket.StatusNormalClosure, "")
	}()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			Action string         `json:"action"`
			Params map[string]any `json:"params"`
			Echo   string         `json:"echo"`
		}
		if json.Unmarshal(b, &req) != nil {
			continue
		}
		f.mu.Lock()
		f.calls = append(f.calls, Call{req.Action, req.Params, time.Now()})
		h := f.handlers[req.Action]
		f.mu.Unlock()
		go f.respond(ctx, c, req.Action, req.Params, req.Echo, h)
	}
}

func (f *Fake) respond(ctx context.Context, c *websocket.Conn, action string, params map[string]any, echo string, h Handler) {
	var data any
	retcode := 0
	var delay time.Duration
	drop := false
	if h != nil {
		data, retcode, delay, drop = h(params)
	} else {
		data, retcode = f.builtin(action, params)
		if strings.HasPrefix(action, "send_") && retcode == 0 {
			id := toInt(data.(map[string]any)["message_id"])
			if !f.NoEcho && f.EchoFirst {
				f.Push(f.echoEvent(action, params, id))
			}
			defer func() {
				if !f.NoEcho && !f.EchoFirst {
					f.Push(f.echoEvent(action, params, id))
				}
			}()
		}
	}
	if drop {
		return
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
	status := "ok"
	if retcode != 0 {
		status = "failed"
	}
	wording := ""
	if f, ok := data.(Failure); ok {
		wording, data = f.Wording, nil
	}
	b, _ := json.Marshal(map[string]any{"status": status, "retcode": retcode, "data": data, "echo": echo, "message": wording, "wording": wording})
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = c.Write(wctx, websocket.MessageText, b)
}

func (f *Fake) builtin(action string, params map[string]any) (any, int) {
	switch action {
	case "get_login_info":
		return map[string]any{"user_id": f.SelfID, "nickname": "c小姐"}, 0
	case "get_status":
		return map[string]any{"online": f.online.Load(), "good": true}, 0
	case "send_private_msg", "send_group_msg", "send_private_forward_msg", "send_group_forward_msg":
		return map[string]any{"message_id": f.NextMessageID()}, 0
	case "get_group_msg_history", "get_friend_msg_history":
		var key string
		if action == "get_group_msg_history" {
			key = "qq:g:" + strconv.FormatInt(toInt(params["group_id"]), 10)
		} else {
			key = "qq:p:" + strconv.FormatInt(toInt(params["user_id"]), 10)
		}
		return map[string]any{"messages": f.historyPage(key, toInt(params["message_seq"]), int(toInt(params["count"])))}, 0
	case "get_forward_msg":
		id, _ := params["message_id"].(string)
		f.mu.Lock()
		nodes, ok := f.forwards[id]
		f.mu.Unlock()
		if !ok {
			return nil, 100
		}
		return map[string]any{"messages": nodes}, 0
	}
	return nil, 1404
}

// historyPage 模拟 NapCat 的翻页：message_seq 为 0 时取最新的 count 条；否则取这一条及更早的 count 条。从早到晚返回。
func (f *Fake) historyPage(key string, seq int64, count int) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := f.history[key]
	end := len(all)
	if seq != 0 {
		end = -1
		for i, m := range all {
			if toInt(m["message_id"]) == seq {
				end = i + 1
			}
		}
		if end < 0 {
			return nil
		}
	}
	start := end - count
	if start < 0 {
		start = 0
	}
	out := make([]map[string]any, 0, end-start)
	for _, m := range all[start:end] {
		cp := map[string]any{}
		for k, v := range m {
			cp[k] = v
		}
		if cp["post_type"] == "message_sent" {
			cp["post_type"] = "message"
			delete(cp, "target_id") // 真实的历史记录中，她发出的私聊消息没有可靠的 target_id
		}
		out = append(out, cp)
	}
	return out
}

func (f *Fake) echoEvent(action string, params map[string]any, id int64) map[string]any {
	ev := map[string]any{"post_type": "message_sent", "self_id": f.SelfID, "user_id": f.SelfID, "time": time.Now().Unix(),
		"message_id": id, "message_seq": id, "message": params["message"], "sender": map[string]any{"user_id": f.SelfID, "nickname": "c小姐"},
		"sub_type": "friend", "message_sent_type": "self"}
	if action == "send_group_msg" {
		ev["message_type"] = "group"
		ev["sub_type"] = "normal"
		ev["group_id"] = params["group_id"]
	} else {
		ev["message_type"] = "private"
		ev["target_id"] = params["user_id"]
	}
	return ev
}

// GroupMessage 构造一条群消息事件。
func (f *Fake) GroupMessage(group, user int64, nick string, segs ...map[string]any) map[string]any {
	id := f.NextMessageID()
	return map[string]any{"post_type": "message", "message_type": "group", "sub_type": "normal", "self_id": f.SelfID,
		"user_id": user, "group_id": group, "time": time.Now().Unix(), "message_id": id, "message_seq": id,
		"sender": map[string]any{"user_id": user, "nickname": nick, "card": ""}, "message": segs}
}

// PrivateMessage 构造一条好友私聊事件。
func (f *Fake) PrivateMessage(user int64, nick string, segs ...map[string]any) map[string]any {
	id := f.NextMessageID()
	return map[string]any{"post_type": "message", "message_type": "private", "sub_type": "friend", "self_id": f.SelfID,
		"user_id": user, "target_id": f.SelfID, "time": time.Now().Unix(), "message_id": id, "message_seq": id,
		"sender": map[string]any{"user_id": user, "nickname": nick}, "message": segs}
}

// Text 构造 text 段。
func Text(s string) map[string]any {
	return map[string]any{"type": "text", "data": map[string]any{"text": s}}
}

// At 构造 at 段。
func At(qq string) map[string]any {
	return map[string]any{"type": "at", "data": map[string]any{"qq": qq}}
}

// Reply 构造 reply 段。
func Reply(id int64) map[string]any {
	return map[string]any{"type": "reply", "data": map[string]any{"id": strconv.FormatInt(id, 10)}}
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}
