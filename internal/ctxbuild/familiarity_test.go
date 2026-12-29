package ctxbuild

import (
	"context"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type sharedSearcher struct{}

func (sharedSearcher) Search(context.Context, memory.SearchRequest) (memory.SearchResult, error) {
	return memory.SearchResult{Hits: []memory.SearchHit{{
		Memory: visibility.MemoryView{MemID: "mem_a", VerID: "v1", SourceChat: "qq:g:9001",
			Title: "原标题", Content: "原文", EvidenceKind: "playful"},
		Annotation: "私交说明", Reason: "VIS_SHARED_OPEN", HideSourceChat: true, DisclosedContent: "<纸船>",
	}}}, nil
}

func TestFamiliarityAndSharedRendering(t *testing.T) {
	f := setup(t)
	f.b.SetMemory(sharedSearcher{})
	f.msg(other, "纸船", nil)
	seq := f.msg(maint, "小星", nil)
	spec := BuildSpec{ToSeq: seq, Triggers: []int64{seq}}
	plain, _ := f.build(spec)
	for _, forbidden := range []string{"<familiarity", "qq:g:9001", "原标题", "原文", "私交说明", " source="} {
		if strings.Contains(plain, forbidden) {
			t.Fatalf("出现 %s：%s", forbidden, plain)
		}
	}
	if !strings.Contains(plain, `disclosure="shared">&lt;纸船&gt;</mem>`) {
		t.Fatal(plain)
	}
	f.b.SetDisclosurePolicy(&visibility.Policy{EnableFamiliarityHints: true,
		PersonFamiliarity: map[core.PersonKey]visibility.FamiliarityLevel{core.QQPerson(maint): visibility.FamiliarityL3}})
	got, built := f.build(spec)
	if !strings.Contains(got, `<familiarity chat_cap="L2">`) || !strings.Contains(got, "qq:10002）：L3") ||
		!strings.Contains(got, "qq:20001）：L1") || strings.Index(got, "qq:10002") > strings.Index(got, "qq:20001") {
		t.Fatal(got)
	}
	n, err := store.Count[store.ManifestItem](f.ctx, f.db,
		"manifest_id=? AND section='familiarity' AND item_kind='familiarity_hint' AND outcome='included' AND tokens>0", built.ManifestID)
	if err != nil || n != 1 {
		t.Fatalf("清单 %d %v", n, err)
	}
}
