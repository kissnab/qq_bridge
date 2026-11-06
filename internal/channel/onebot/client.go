package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// State 是通道状态（01 §2.3）。
type State string

const (
	StateConnecting     State = "connecting"
	StateOnline         State = "online"
	StateAuthFailed     State = "auth_failed"
	StateWrongAccount   State = "wrong_account"
	StateAccountOffline State = "account_offline"
	StateDisconnected   State = "disconnected"
)

var (
	// ErrTimeout 表示动作在超时时间内没有响应（01 §3.1）。调用方自己决定怎么处理，这里不重试。
	ErrTimeout = errors.New("onebot: 动作超时")
	// ErrChannelDown 表示通道不是 online（01 §2.3）：不排队等待。
	ErrChannelDown = errors.New("onebot: 通道不可用")
	// ErrDisconnected 表示动作发出后连接断开，结果不明。
	ErrDisconnected = errors.New("onebot: 动作发出后连接断开")
)

// Options 是通道的配置。令牌只经这里传入，不打印。
type Options struct {
	URL                 string
	Token               string
	SelfQQ              int64
	ActionTimeout       time.Duration
	AuthTimeout         time.Duration
	HeartbeatMisses     int
	DefaultHeartbeat    time.Duration
	ReconnectMin        time.Duration
	ReconnectMax        time.Duration
	ReconnectMaxOffline time.Duration
	FrameLimit          int // 超过这个大小的帧不解析（01 §4 第 1 步）
	PreauthBuffer       int
	LateResponseKeep    time.Duration // 超时后还等多久的晚到响应
}

// Hooks 是通道向外报告的回调。都在通道自己的 goroutine 中调用，不能阻塞太久。
type Hooks struct {
	OnState      func(s State, reason string)
	OnOnline     func(ctx context.Context) // 每次进入 online 后调用（触发补齐，01 §6.1）
	OnOversize   func(size int)
	OnBadFrame   func(size int)
	OnBotOffline func(e Event)
}

type pending struct {
	ch   chan Response
	late func(Response)
	dead time.Time // 晚到回调的截止时间
}

// Client 维护唯一的一条连接（01 §2.4：单连接）。
type Client struct {
	opt    Options
	hooks  Hooks
	events chan Event
	log    *slog.Logger

	mu      sync.Mutex
	conn    *websocket.Conn
	state   State
	waiters map[string]*pending
	seq     atomic.Int64
}

// New 创建通道。Events 返回的通道只传递 online 之后（含认证前缓冲）的事件。
func New(opt Options, hooks Hooks, log *slog.Logger) *Client {
	if opt.AuthTimeout == 0 {
		opt.AuthTimeout = 10 * time.Second
	}
	if opt.DefaultHeartbeat == 0 {
		opt.DefaultHeartbeat = 30 * time.Second
	}
	if opt.LateResponseKeep == 0 {
		opt.LateResponseKeep = 5 * time.Minute
	}
	if log == nil {
		log = slog.Default()
	}
	return &Client{opt: opt, hooks: hooks, events: make(chan Event, 256), log: log.With("module", "01"),
		state: StateConnecting, waiters: map[string]*pending{}}
}

// Events 返回事件通道。
func (c *Client) Events() <-chan Event { return c.events }

// State 返回当前状态。
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *Client) setState(s State, reason string) {
	c.mu.Lock()
	changed := c.state != s
	c.state = s
	c.mu.Unlock()
	if changed && c.hooks.OnState != nil {
		c.hooks.OnState(s, reason)
	}
}

// Run 连接并在断开后按退避重连，直到 ctx 取消（01 §2.4）。
func (c *Client) Run(ctx context.Context) {
	backoff := c.opt.ReconnectMin
	for ctx.Err() == nil {
		online, endState, reason := c.session(ctx)
		if ctx.Err() != nil {
			break
		}
		max := c.opt.ReconnectMax
		if endState == StateAuthFailed || endState == StateAccountOffline || endState == StateWrongAccount {
			max = c.opt.ReconnectMaxOffline
		} else {
			endState = StateDisconnected
		}
		c.setState(endState, reason)
		if online {
			backoff = c.opt.ReconnectMin
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > max {
			backoff = max
		}
	}
	c.setState(StateDisconnected, "stopped")
}

// session 完成一次连接的全过程。返回是否曾经 online、结束时应处的状态和原因。
func (c *Client) session(ctx context.Context) (wasOnline bool, end State, reason string) {
	c.setState(StateConnecting, "")
	dctx, cancel := context.WithTimeout(ctx, c.opt.AuthTimeout)
	hdr := http.Header{}
	if c.opt.Token != "" {
		hdr.Set("Authorization", "Bearer "+c.opt.Token)
	}
	conn, _, err := websocket.Dial(dctx, c.opt.URL, &websocket.DialOptions{HTTPHeader: hdr})
	cancel()
	if err != nil {
		return false, StateDisconnected, "dial: " + err.Error()
	}
	limit := int64(c.opt.FrameLimit) * 8
	if limit < 32<<20 {
		limit = 32 << 20
	}
	conn.SetReadLimit(limit)

	sctx, scancel := context.WithCancel(ctx)
	defer scancel()
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.conn = nil
		// 还在等待的动作：结果不明（01 §3.3 ChannelDown/Disconnected）
		for echo, p := range c.waiters {
			if p.ch != nil {
				close(p.ch)
			}
			delete(c.waiters, echo)
		}
		c.mu.Unlock()
		conn.Close(websocket.StatusNormalClosure, "")
	}()

	var (
		authed       atomic.Bool
		authRejected atomic.Bool
		offline      atomic.Bool
		lastFrame    atomic.Int64
		heartbeat    atomic.Int64
		buf          []Event
		bufDropped   int
		bufMu        sync.Mutex
	)
	lastFrame.Store(time.Now().UnixMilli())
	heartbeat.Store(int64(c.opt.DefaultHeartbeat / time.Millisecond))
	readErr := make(chan error, 1)
	// 认证完成前连接断开时，立即结束认证请求，不等超时
	actx, acancel := context.WithTimeout(sctx, c.opt.AuthTimeout)
	defer acancel()

	go func() {
		for {
			_, b, err := conn.Read(sctx)
			if err != nil {
				if !authed.Load() {
					acancel()
				}
				readErr <- err
				return
			}
			lastFrame.Store(time.Now().UnixMilli())
			if len(b) > c.opt.FrameLimit {
				if c.hooks.OnOversize != nil {
					c.hooks.OnOversize(len(b))
				}
				continue
			}
			var f frame
			if json.Unmarshal(b, &f) != nil {
				if c.hooks.OnBadFrame != nil {
					c.hooks.OnBadFrame(len(b))
				}
				continue
			}
			if f.PostType == "" {
				var r Response
				if json.Unmarshal(b, &r) == nil {
					if f.Echo != nil {
						c.deliver(r)
					} else if r.Retcode == 1403 {
						// 令牌错误时 NapCat 主动发来的响应（E08）
						authRejected.Store(true)
					}
				}
				continue
			}
			e, err := DecodeEvent(b)
			if err != nil {
				if c.hooks.OnBadFrame != nil {
					c.hooks.OnBadFrame(len(b))
				}
				continue
			}
			if e.IsMeta() {
				if e.MetaType == "heartbeat" && e.Interval > 0 {
					heartbeat.Store(e.Interval)
				}
				continue
			}
			if e.IsBotOffline() {
				offline.Store(true)
				if c.hooks.OnBotOffline != nil {
					c.hooks.OnBotOffline(e)
				}
				c.setState(StateAccountOffline, "bot_offline")
				continue
			}
			if !authed.Load() {
				bufMu.Lock()
				if len(buf) < c.opt.PreauthBuffer {
					buf = append(buf, e)
				} else {
					bufDropped++
				}
				bufMu.Unlock()
				continue
			}
			select {
			case c.events <- e:
			case <-sctx.Done():
				return
			}
		}
	}()

	// 认证：看连接后第一条响应，不看握手（E08、01 §2.2）
	resp, err := c.call(actx, "get_login_info", nil, nil)
	acancel()
	if resp.Retcode == 1403 || authRejected.Load() {
		return false, StateAuthFailed, "OneBot 令牌错误（retcode=1403）"
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, StateDisconnected, "stopped"
		}
		return false, StateDisconnected, "认证完成之前连接断开或超时：" + err.Error()
	}
	var info struct {
		UserID json.Number `json:"user_id"`
	}
	_ = json.Unmarshal(resp.Data, &info)
	uid, _ := info.UserID.Int64()
	if !resp.OK() || uid != c.opt.SelfQQ {
		bufMu.Lock()
		dropped := len(buf) + bufDropped
		buf = nil
		bufMu.Unlock()
		return false, StateWrongAccount, fmt.Sprintf("登录的账号与配置不同；丢弃认证前的 %d 条事件", dropped)
	}
	// 认证通过：按顺序交出缓冲中的事件
	bufMu.Lock()
	pre := buf
	buf = nil
	authed.Store(true)
	bufMu.Unlock()
	for _, e := range pre {
		select {
		case c.events <- e:
		case <-sctx.Done():
			return true, StateDisconnected, "stopped"
		}
	}
	c.setState(StateOnline, "")
	if c.hooks.OnOnline != nil {
		go c.hooks.OnOnline(sctx)
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, StateDisconnected, "stopped"
		case err := <-readErr:
			if offline.Load() {
				return true, StateAccountOffline, "账号离线后断开"
			}
			return true, StateDisconnected, "read: " + err.Error()
		case <-tick.C:
			hb := time.Duration(heartbeat.Load()) * time.Millisecond
			if time.Since(time.UnixMilli(lastFrame.Load())) > hb*time.Duration(c.opt.HeartbeatMisses) {
				return true, StateDisconnected, "心跳超时"
			}
			c.reapLate()
		}
	}
}

func (c *Client) deliver(r Response) {
	c.mu.Lock()
	p, ok := c.waiters[r.Echo]
	var ch chan Response
	var late func(Response)
	if ok {
		delete(c.waiters, r.Echo)
		ch, late = p.ch, p.late
	}
	c.mu.Unlock()
	if !ok {
		return
	}
	if ch != nil {
		ch <- r
		return
	}
	if late != nil {
		go late(r)
	}
}

func (c *Client) reapLate() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, p := range c.waiters {
		if p.ch == nil && now.After(p.dead) {
			delete(c.waiters, k)
		}
	}
}

// call 发出一个动作并等待响应。late 不为空时，超时后到达的响应交给 late。
func (c *Client) call(ctx context.Context, action string, params any, late func(Response)) (Response, error) {
	c.mu.Lock()
	conn := c.conn
	if conn == nil {
		c.mu.Unlock()
		return Response{}, ErrChannelDown
	}
	echo := "b" + strconv.FormatInt(c.seq.Add(1), 10)
	p := &pending{ch: make(chan Response, 1), late: late}
	c.waiters[echo] = p
	c.mu.Unlock()

	if params == nil {
		params = map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"action": action, "params": params, "echo": echo})
	tctx, cancel := context.WithTimeout(ctx, c.opt.ActionTimeout)
	defer cancel()
	if err := conn.Write(tctx, websocket.MessageText, b); err != nil {
		c.mu.Lock()
		delete(c.waiters, echo)
		c.mu.Unlock()
		return Response{}, ErrDisconnected
	}
	select {
	case r, ok := <-p.ch:
		if !ok {
			return Response{}, ErrDisconnected
		}
		return r, nil
	case <-tctx.Done():
		c.mu.Lock()
		if cur, ok := c.waiters[echo]; ok {
			if late != nil {
				cur.ch = nil
				cur.dead = time.Now().Add(c.opt.LateResponseKeep)
			} else {
				delete(c.waiters, echo)
			}
		}
		c.mu.Unlock()
		// 响应恰好在超时的同时到达
		select {
		case r, ok := <-p.ch:
			if ok {
				return r, nil
			}
		default:
		}
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, ErrTimeout
	}
}

// Do 执行一个动作（01 §3.1）。通道不是 online 时直接返回 ErrChannelDown，不排队。
func (c *Client) Do(ctx context.Context, action string, params any) (Response, error) {
	return c.DoLate(ctx, action, params, nil)
}

// DoLate 同 Do，另外在超时之后把晚到的响应交给 late（06 §5.6 第 5 条）。
func (c *Client) DoLate(ctx context.Context, action string, params any, late func(Response)) (Response, error) {
	if c.State() != StateOnline {
		return Response{}, ErrChannelDown
	}
	return c.call(ctx, action, params, late)
}
