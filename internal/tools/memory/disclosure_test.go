package memory

import (
	"testing"

	mem "github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestSharedSearchItem(t *testing.T) {
	it := searchItem(mem.SearchHit{
		Memory: visibility.MemoryView{MemID: "mem_a", VerID: "v1", Category: "event", EvidenceKind: "playful",
			Title: "原标题", Content: "原文", SourceChat: "qq:g:9001"},
		Annotation: "私交说明", Sources: []string{"msg:5"}, HideSourceChat: true, DisclosedContent: "纸船",
	})
	if it.Text != "[mem_a] (event/playful) 纸船 来源=跨会话共同记忆(已脱敏)" ||
		len(it.Sources) != 1 || it.Sources[0] != "mem:mem_a" || it.Memory == nil || it.Memory.VerID != "v1" || it.Memory.FullContent {
		t.Fatalf("脱敏返回错误 %+v", it)
	}
}
