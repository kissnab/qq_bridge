package memory

import (
	"strings"
	"testing"
	"time"

	mem "github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestSearchItemTier(t *testing.T) {
	date := time.Date(2099, 1, 2, 0, 0, 0, 0, time.Local)
	for _, hidden := range []bool{true, false} {
		h := mem.SearchHit{HideSourceChat: hidden, DisclosedContent: "共同记忆", Memory: visibility.MemoryView{
			Tier: "temporary", ExpiresAt: date.UnixMilli(), Content: "原文", Title: "标题",
		}}
		for _, label := range []string{"[阶段性，至 2099-01-02]", "[已归档]"} {
			item := searchItem(h)
			if !strings.Contains(item.Text, label) || hidden && (strings.Contains(item.Text, "原文") || strings.Contains(item.Text, "标题")) {
				t.Fatal(item)
			}
			h.Memory.ExpiresAt = 1
		}
	}
}
