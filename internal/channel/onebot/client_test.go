package onebot

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/testing/fakenapcat"
)

const selfQQ = 10001

func opts(url, token string) Options {
	return Options{URL: url, Token: token, SelfQQ: selfQQ, ActionTimeout: 500 * time.Millisecond, AuthTimeout: time.Second,
		HeartbeatMisses: 3, DefaultHeartbeat: 200 * time.Millisecond, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 50 * time.Millisecond,
		ReconnectMaxOffline: 50 * time.Millisecond, FrameLimit: 4 << 20, PreauthBuffer: 10}
}

type states struct {
	mu sync.Mutex
	s  []State
}

func (st *states) add(s State, _ string) { st.mu.Lock(); st.s = append(st.s, s); st.mu.Unlock() }
func (st *states) has(s State) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, x := range st.s {
		if x == s {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

// AC-01-01：令牌错误，握手 101，随后 retcode=1403 并断开
func TestAuthFailed(t *testing.T) {
	f := fakenapcat.New("right", selfQQ)
	defer f.Close()
	st := &states{}
	c := New(opts(f.URL(), "wrong"), Hooks{OnState: st.add}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return st.has(StateAuthFailed) })
	if st.has(StateOnline) {
		t.Fatal("must not be online")
	}
}

// AC-01-02：登录的账号与配置不同
func TestWrongAccount(t *testing.T) {
	f := fakenapcat.New("tok", 99999)
	defer f.Close()
	st := &states{}
	c := New(opts(f.URL(), "tok"), Hooks{OnState: st.add}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return st.has(StateWrongAccount) })
	if _, err := c.Do(ctx, "send_group_msg", nil); err != ErrChannelDown {
		t.Fatalf("Do err=%v", err)
	}
}

// AC-01-04：心跳超时后主动断开并重连
func TestHeartbeatTimeoutReconnect(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	st := &states{}
	c := New(opts(f.URL(), "tok"), Hooks{OnState: st.add}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return c.State() == StateOnline })
	// 不发心跳：3 × 200ms 后断开，然后重连
	waitFor(t, func() bool { return f.Connections() >= 2 })
	if !st.has(StateDisconnected) {
		t.Fatal("expected disconnected")
	}
}

// AC-01-03：认证前推送的事件，认证通过后按顺序交出
func TestPreauthBufferOrder(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	f.Handle("get_login_info", func(map[string]any) (any, int, time.Duration, bool) {
		go func() {
			for i := 1; i <= 3; i++ {
				f.PushOnly(f.PrivateMessage(20001, "a", fakenapcat.Text(string(rune('0'+i)))))
			}
		}()
		return map[string]any{"user_id": selfQQ}, 0, 100 * time.Millisecond, false
	})
	c := New(opts(f.URL(), "tok"), Hooks{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	var got []string
	for len(got) < 3 {
		select {
		case e := <-c.Events():
			got = append(got, e.Message[0].Data["text"].(string))
		case <-time.After(3 * time.Second):
			t.Fatalf("got %v", got)
		}
	}
	if got[0] != "1" || got[1] != "2" || got[2] != "3" {
		t.Fatalf("order %v", got)
	}
}

func TestActionTimeoutAndLate(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	f.Handle("send_group_msg", func(map[string]any) (any, int, time.Duration, bool) {
		return map[string]any{"message_id": 5}, 0, 800 * time.Millisecond, false
	})
	c := New(opts(f.URL(), "tok"), Hooks{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return c.State() == StateOnline })
	late := make(chan Response, 1)
	_, err := c.DoLate(ctx, "send_group_msg", map[string]any{"group_id": 1}, func(r Response) { late <- r })
	if err != ErrTimeout {
		t.Fatalf("err=%v", err)
	}
	select {
	case r := <-late:
		if r.MessageID() != "5" {
			t.Fatalf("late id=%q", r.MessageID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no late response")
	}
}

func TestHeartbeatOfflineAndRecovery(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	o := opts(f.URL(), "tok")
	o.DefaultHeartbeat = 5 * time.Second
	o.StatusCheckInterval = -1 // 仅测心跳状态上报
	var onlineCount atomic.Int32
	c := New(o, Hooks{OnOnline: func(context.Context) { onlineCount.Add(1) }}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return c.State() == StateOnline && onlineCount.Load() == 1 })

	// LLBot 掉 QQ 后推送 status.online=false 心跳
	f.PushOnly(f.Heartbeat(false, 5*time.Second))
	waitFor(t, func() bool { return c.State() == StateAccountOffline })
	if _, err := c.Do(ctx, "send_group_msg", nil); err != ErrChannelDown {
		t.Fatalf("offline Do err=%v, want ErrChannelDown", err)
	}

	// QQ 恢复在线后推送 status.online=true 心跳：应回到 online 并再次触发 OnOnline 补齐
	f.PushOnly(f.Heartbeat(true, 5*time.Second))
	waitFor(t, func() bool { return c.State() == StateOnline && onlineCount.Load() == 2 })
}

func TestStatusPollOfflineAndRecovery(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	o := opts(f.URL(), "tok")
	o.DefaultHeartbeat = 5 * time.Second
	o.StatusCheckInterval = 40 * time.Millisecond
	var onlineCount atomic.Int32
	c := New(o, Hooks{OnOnline: func(context.Context) { onlineCount.Add(1) }}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return c.State() == StateOnline && onlineCount.Load() == 1 })

	// 即使不推心跳，主动 get_status 巡检也应检出 QQ 离线与恢复
	f.SetOnline(false)
	waitFor(t, func() bool { return c.State() == StateAccountOffline })

	f.SetOnline(true)
	waitFor(t, func() bool { return c.State() == StateOnline && onlineCount.Load() == 2 })
}

func TestConnectWhileAccountOffline(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	f.SetOnline(false)
	st := &states{}
	c := New(opts(f.URL(), "tok"), Hooks{OnState: st.add}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return st.has(StateAccountOffline) })
	if st.has(StateOnline) {
		t.Fatal("must not enter StateOnline when get_status reports online=false")
	}
}

func TestConnectWhileNotLoggedInZeroUID(t *testing.T) {
	f := fakenapcat.New("tok", 0)
	defer f.Close()
	st := &states{}
	c := New(opts(f.URL(), "tok"), Hooks{OnState: st.add}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return st.has(StateAccountOffline) })
	if st.has(StateWrongAccount) {
		t.Fatal("user_id=0 must report account_offline instead of wrong_account")
	}
}

func TestGetStatusUnsupportedFallback(t *testing.T) {
	f := fakenapcat.New("tok", selfQQ)
	defer f.Close()
	f.Handle("get_status", func(map[string]any) (any, int, time.Duration, bool) {
		return nil, 1404, 0, false
	})
	o := opts(f.URL(), "tok")
	o.DefaultHeartbeat = 5 * time.Second
	o.StatusCheckInterval = 30 * time.Millisecond
	c := New(o, Hooks{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	waitFor(t, func() bool { return c.State() == StateOnline })
}
