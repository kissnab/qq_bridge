package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
)

type countingClock struct{ calls atomic.Int64 }

func (c *countingClock) Now() time.Time { c.calls.Add(1); return time.Now() }

func TestBusyHandlerDoesNotHotPoll(t *testing.T) {
	s, _, _, _ := setup(t)
	c := &countingClock{}
	s.clock = c
	s.Register(Handler{Kind: "slow", Run: func(ctx context.Context, _ store.Job) error { <-ctx.Done(); return ctx.Err() }})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for _, key := range []string{"first", "second"} {
		if _, err := s.ScheduleNow(ctx, JobSpec{Kind: "slow", DedupeKey: key, DueAt: time.Now().Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	s.Run(ctx)
	if n := c.calls.Load(); n > 100 {
		t.Fatalf("同种处理器正在执行时，200ms 内调度循环调用时钟 %d 次（持续查库），应等待完成通知或退避", n)
	}
}
