package usage

import (
	"errors"
	"testing"

	"github.com/kissnab/claude_bridge/internal/brain"
)

func TestCrossProviderBudgetAndDedup(t *testing.T) {
	ctx := t.Context()
	l, db, _ := setup(t, map[Scope]int64{ScopeTotal: 20000, ScopeDigest: 10000, ScopeMention: 20000})
	a, err := l.BeginFor(ctx, "api:a", "chat", ScopeMention, 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.BeginFor(ctx, "api:b", "digest", ScopeDigest, 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	blocked := func(scope Scope) {
		t.Helper()
		var insufficient *ErrInsufficient
		if _, err := l.BeginFor(ctx, "api:c", "summary", scope, 1000, false); !errors.As(err, &insufficient) {
			t.Fatal(scope, err)
		}
	}
	blocked(ScopeMention)
	for _, tr := range []*Tracker{a, b} {
		if tr == b {
			blocked(ScopeDigest)
		}
		if err := tr.MarkDelivering(ctx, 0); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := tr.Request(ctx, 0, "same", "same-id", brain.Tokens{Input: 100}); err != nil {
				t.Fatal(err)
			}
		}
		u := brain.Tokens{Input: 100, Output: 10}
		if err := tr.RunEnd(ctx, 0, u, brain.ModelUsage{"same": u}, true); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := tr.Settle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if row, ok, err := db.GetSettlement(ctx, tr.att); err != nil || !ok || row.Weighted != 110 {
			t.Fatal(row, err)
		}
	}
	if left, err := l.Available(ctx, ScopeTotal); err != nil || left != 19780 {
		t.Fatal(left, err)
	}
}
