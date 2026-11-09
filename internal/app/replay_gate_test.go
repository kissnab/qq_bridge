package app

import (
	"github.com/kissnab/claude_bridge/internal/wake"
	"testing"
)

func TestReplayGateHonoursPause(t *testing.T) {
	e := start(t)
	if err := e.a.Wake.Pause(e.ctx, wake.Forever, "review"); err != nil {
		t.Fatal(err)
	}
	if why := replayGate(e.ctx, e.a); why == "" {
		t.Fatal("全局暂停已经生效，但回放闸门仍然放行")
	}
}
