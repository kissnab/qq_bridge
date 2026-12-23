package memory_test

import (
	"context"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestSaveMemoryParamValidationMessages(t *testing.T) {
	_, s, _ := openTestEnv(t)
	ctx := t.Context()

	_, err := s.SaveMemory(ctx, memory.SaveMemoryRequest{
		Op:       "create",
		Category: "fact",
		Content:  "缺少 evidence_kind",
		Audience: visibility.Audience{Kind: "reflection"},
	})
	if err == nil || !strings.Contains(err.Error(), "evidence_kind") || !strings.Contains(err.Error(), "self_report") {
		t.Fatalf("expected clear evidence_kind hint, got %v", err)
	}

	_, err = s.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID:        "bat_range",
		Op:           "create",
		Category:     "fact",
		EvidenceKind: "self_report",
		Content:      "传入区间来源",
		SourceRefs:   []string{"m100..m150"},
		Audience:     visibility.Audience{Kind: "reflection"},
		Fence:        func(ctx context.Context, tx *store.Tx, tcID string) error { return nil },
	})
	if err == nil || !strings.Contains(err.Error(), "区间") || !strings.Contains(err.Error(), "history_search") {
		t.Fatalf("expected clear range source_refs hint, got %v", err)
	}
}
