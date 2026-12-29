package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type disclosureAdminStub struct {
	MemoryAdmin
	shared   string
	approved bool
}

func (*disclosureAdminStub) AdminSearch(context.Context, string, int) ([]memory.AdminSearchItem, error) {
	return []memory.AdminSearchItem{{MemID: "mem_1", Category: "fact", Visibility: "private",
		Title: "隐藏标题", Content: "隐藏正文", DisclosureLevel: "shared_open"}}, nil
}

func (m *disclosureAdminStub) SetMemoryDisclosure(_ context.Context, id string, level visibility.DisclosureLevel, shared string, approved bool) (memory.DiscloseResult, error) {
	m.shared, m.approved = shared, approved
	return memory.DiscloseResult{MemID: id, DisclosureLevel: level, ApprovedByProvider: approved, LostSessions: 2}, nil
}

func TestQQMemoryDisclosureReplies(t *testing.T) {
	o := &Ops{cmds: map[string]*Command{}}
	m := &disclosureAdminStub{}
	o.RegisterMemory(m)
	for _, cmd := range []string{
		"search 隐藏正文",
		"disclose mem_1 shared_open --shared 脱敏 文案 --approved",
		"disclose mem_1 shared_open --approved --shared 脱敏 文案",
	} {
		m.shared, m.approved = "", false
		out, err := o.cmds["mem"].Run(context.Background(), Request{Entry: EntryQQ, Args: strings.Fields(cmd)})
		if err != nil || strings.Count(out, "mem_1") != 1 || !strings.Contains(out, "shared_open") ||
			strings.Contains(out, "隐藏") || strings.Contains(out, "脱敏") || strings.Contains(out, "文案") {
			t.Fatal(out, err)
		}
		if strings.HasPrefix(cmd, "disclose") && (!m.approved || m.shared != "脱敏 文案" || !strings.Contains(out, "重置 2")) {
			t.Fatal(out, m)
		}
	}
}
