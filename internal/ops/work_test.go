package ops

import (
	"context"
	"testing"
	"time"
)

// 评审 R1：停止之后不再接受新的后台维护工作；RunWork 等已经开始的工作结束才返回
func TestBackgroundWork(t *testing.T) {
	o := &Ops{}
	if _, _, ok := o.beginWork(); ok {
		t.Fatal("accepted before RunWork")
	}
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() { o.RunWork(ctx); close(returned) }()
	var done func()
	var wctx context.Context
	for i := 0; i < 100; i++ {
		var ok bool
		if wctx, done, ok = o.beginWork(); ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if done == nil {
		t.Fatal("not accepted while running")
	}
	cancel()
	select {
	case <-returned:
		t.Fatal("RunWork returned while work in progress")
	case <-time.After(50 * time.Millisecond):
	}
	if wctx.Err() == nil {
		t.Fatal("work context not cancelled on stop")
	}
	if _, _, ok := o.beginWork(); ok {
		t.Fatal("accepted after stop")
	}
	done()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("RunWork did not return")
	}
}
