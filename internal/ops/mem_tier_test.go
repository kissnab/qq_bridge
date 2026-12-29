package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/memory"
)

type tierAdminStub struct {
	disclosureAdminStub
	days int
}

func (m *tierAdminStub) SetMemoryTier(_ context.Context, id, tier string, days int) (memory.TierResult, error) {
	m.days = days
	return memory.TierResult{MemID: id, Tier: tier}, nil
}

func TestQQMemoryTier(t *testing.T) {
	o := &Ops{cmds: map[string]*Command{}}
	m := &tierAdminStub{}
	o.RegisterMemory(m)
	for cmd, want := range map[string]string{
		"search 隐藏正文": "permanent", "tier mem_1 temporary --ttl 7": "temporary",
		"tier mem_1 archive --shared 脱敏文案": "用法",
	} {
		out, err := o.cmds["mem"].Run(t.Context(), Request{Entry: EntryQQ, Args: strings.Fields(cmd)})
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "隐藏") || strings.Contains(out, "脱敏文案") {
			t.Fatal(out, err)
		}
	}
	if m.days != 7 {
		t.Fatal(m.days)
	}
}
