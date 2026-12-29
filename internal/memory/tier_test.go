package memory_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestMemoryTierLifecycle(t *testing.T) {
	ctx := t.Context()
	db, svc, clk := openTestEnv(t)
	chat := core.GroupChat(42)
	seq := seedMsg(t, db, chat, core.QQPerson(7), "周末郊游", clk.Now())
	req := memory.SaveMemoryRequest{
		Audience: visibility.Audience{Chat: chat, Kind: "group"}, Op: "create", Tier: "temporary",
		Category: "event", EvidenceKind: "event", Content: "周末郊游", SourceRefs: []string{fmt.Sprint(seq)},
	}
	save := func() {
		t.Helper()
		req.BatID, _, req.TcID = openBatchAndTool(t, db, chat, clk.Now())
		out, err := svc.SaveMemory(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.MemID = out.MemID
		publishBatch(t, db, svc, req.BatID, clk.Now())
	}
	checkRows := func(tier string, expires int64) {
		t.Helper()
		m, ok, err := store.Get[store.Memory](ctx, db, "mem_id=?", req.MemID)
		if err != nil || !ok || m.Tier != tier || m.ExpiresAt != expires || !m.UpdatedAt.Equal(clk.Now()) {
			t.Fatal(m, err)
		}
		v, ok, err := store.Get[store.MemoryVersion](ctx, db, "ver_id=?", m.VerID)
		if err != nil || !ok || v.Tier != tier || v.ExpiresAt != expires {
			t.Fatal(v, err)
		}
	}
	search := func(tc, want string) {
		t.Helper()
		res, err := svc.Search(ctx, memory.SearchRequest{AttID: "tier", TcID: tc, Query: req.Content, Audience: req.Audience})
		if err != nil || want == "" && len(res.Hits) != 0 || want != "" && (len(res.Hits) != 1 || res.Hits[0].EffectiveTier != want) {
			t.Fatal(res, err)
		}
	}
	save()
	expiry := core.Millis(clk.Now().Add(14 * 24 * time.Hour))
	checkRows("temporary", expiry)
	clk.t = clk.t.Add(time.Hour)
	req.Op, req.Tier = "update", ""
	save()
	checkRows("temporary", expiry)
	search("", "temporary")
	search("tool", "temporary")
	req.Tier, req.TTLDays = "temporary", 2
	save()
	expiry = core.Millis(clk.Now().Add(48 * time.Hour))
	checkRows("temporary", expiry)
	req.TTLDays = 0
	clk.t = core.FromMillis(expiry)
	search("", "")
	search("tool", "archive")
	req.Tier = "archive"
	save()
	checkRows("archive", 0)
	search("", "")
	search("tool", "archive")
	n, err := store.Count[store.MemoryAccess](ctx, db, "att_id='tier' AND outcome='filtered' AND reason_code='MEM_ARCHIVED_SKIPPED'")
	if err != nil || n != 2 {
		t.Fatal(n, err)
	}
	clk.t = clk.t.Add(time.Hour)
	if _, err := svc.SetMemoryTier(ctx, req.MemID, "temporary", 3); err != nil {
		t.Fatal(err)
	}
	checkRows("temporary", core.Millis(clk.Now().Add(72*time.Hour)))
	search("", "temporary")
	if _, err := svc.SetMemoryTier(ctx, req.MemID, "temporary", 366); err == nil {
		t.Fatal("允许超过 365 天")
	}
	req.Tier = "permanent"
	save()
	checkRows("permanent", 0)
	req.Op, req.Tier = "delete", "archive"
	save()
	checkRows("permanent", 0)
}
