package memory_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestPersistedDisclosure(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	person, src, dst := core.QQPerson(2001), core.PrivateChat(2001), core.GroupChat(9001)
	seq := seedMsg(t, db, src, person, "蓝色纸船", clk.Now())
	req := memory.SaveMemoryRequest{Audience: visibility.Audience{Chat: src, Kind: "private"},
		Op: "create", Category: "event", EvidenceKind: "playful", Subjects: []string{string(person)},
		Title: "纸船", Content: "蓝色纸船", SourceRefs: []string{fmt.Sprintf("m%d", seq)}}
	save := func() memory.SaveMemoryResult {
		t.Helper()
		req.BatID, _, req.TcID = openBatchAndTool(t, db, src, clk.Now())
		saved, err := svc.SaveMemory(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		publishBatch(t, db, svc, req.BatID, clk.Now())
		return saved
	}
	first := save()
	req.Op, req.MemID = "update", first.MemID
	for _, level := range []string{"shared_open", "other"} {
		req.DisclosureLevel = level
		if _, err := svc.SaveMemory(ctx, req); err == nil || errors.Is(err, memory.ErrWriteFenced) {
			t.Fatal(level, err)
		}
	}
	req.DisclosureLevel = "chat_local"
	checkRows := func(ver, level, shared string, approved bool) {
		t.Helper()
		m, ok, err := store.Get[store.Memory](ctx, db, "mem_id=?", first.MemID)
		if err != nil || !ok || m.VerID != ver || m.DisclosureLevel != level || m.SharedContent != shared || m.ApprovedByProvider != approved {
			t.Fatal(m, err)
		}
		v, ok, err := store.Get[store.MemoryVersion](ctx, db, "ver_id=?", ver)
		if err != nil || !ok || v.DisclosureLevel != level || v.SharedContent != shared || v.ApprovedByProvider != approved {
			t.Fatal(v, err)
		}
	}
	if _, err := svc.SetMemoryDisclosure(ctx, first.MemID, visibility.DisclosureSharedOpen, " ", true); err == nil {
		t.Fatal("允许空文案")
	}
	for _, approved := range []bool{false, true} {
		out, err := svc.SetMemoryDisclosure(ctx, first.MemID, visibility.DisclosureSharedOpen, " 纸船 ", approved)
		if err != nil || out.PendingApproval == approved {
			t.Fatal(out, err)
		}
		checkRows(first.VerID, "shared_open", "纸船", approved)
		reader := memory.New(db, memory.DefaultConfig(), nil, clk, nil)
		reader.Checker().SetPolicy(&visibility.Policy{EnableCrossChatShared: true,
			PersonFamiliarity: map[core.PersonKey]visibility.FamiliarityLevel{person: visibility.FamiliarityL3},
			ChatMaxLevel:      map[core.ChatKey]visibility.FamiliarityLevel{dst: visibility.FamiliarityL3}})
		aud := visibility.Audience{Chat: dst, Kind: "group", TargetSpeakers: []core.PersonKey{person}}
		res, err := reader.Search(ctx, memory.SearchRequest{Query: "纸船", Audience: aud})
		if err != nil || !approved && len(res.Hits) != 0 ||
			approved && (len(res.Hits) != 1 || !res.Hits[0].HideSourceChat || res.Hits[0].DisclosedContent != "纸船") {
			t.Fatal(res, err)
		}
	}
	second := save()
	checkRows(second.VerID, "", "", false)
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.Session{ID: "s", Chat: dst, State: "active", SystemParts: []byte("{}"), ModelUsage: []byte("{}"), OpenedAt: clk.Now()}); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.SourceLink{OwnerType: "memory_ver", OwnerID: "derived", SourceType: "memory_ver", SourceRef: second.VerID}); err != nil {
			return err
		}
		v, _, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id=?", second.VerID)
		if err != nil {
			return err
		}
		v.VerID, v.MemID = "derived", "child"
		if err := store.Insert(ctx, tx, &v); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.Injection{SesID: "s", Kind: "memory", Key: "child", Ref: "derived", At: clk.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	out, err := svc.SetMemoryDisclosure(ctx, first.MemID, visibility.DisclosureStrictPrivate, "忽略", true)
	if err != nil || out.LostSessions != 1 {
		t.Fatal(out, err)
	}
	checkRows(second.VerID, "strict_private", "", false)
	reader := memory.New(db, memory.DefaultConfig(), nil, clk, nil)
	if !reader.Checker().IsStrictPrivate(ctx, db, visibility.MemoryView{MemID: "child", VerID: "derived"}) {
		t.Fatal("未继承底层来源硬锁")
	}
	if _, err := reader.RequestGrant(ctx, memory.GrantRequestInput{MemID: first.MemID, ConfirmChat: src, TargetScope: "all"}); !errors.Is(err, memory.ErrConfirmChatForbidden) {
		t.Fatal(err)
	}
	checkRows(save().VerID, "strict_private", "", false)
}
