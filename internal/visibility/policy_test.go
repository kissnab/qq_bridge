package visibility

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestTargetsAndLevels(t *testing.T) {
	a, b := core.QQPerson(2001), core.QQPerson(2002)
	g := core.GroupChat(9001)
	msgs := []store.Message{{Seq: 1, Sender: a}, {Seq: 2, Sender: b}, {Seq: 3, Sender: b},
		{Seq: 4, Sender: a, FromSelf: true}, {Seq: 5, Sender: a, RecalledAt: time.Now()}, {Seq: 6}}
	for _, tc := range []struct {
		chat core.ChatKey
		n    int
		trig []int64
		want []core.PersonKey
	}{
		{g, 6, []int64{2, 3, 4, 5, 6}, []core.PersonKey{b}},
		{g, 6, nil, nil},
		{g, 1, nil, []core.PersonKey{a}},
		{core.PrivateChat(2001), 6, []int64{2}, []core.PersonKey{a}},
	} {
		got, n := ResolveTargetSpeakers(tc.chat, msgs[:tc.n], tc.trig)
		if n != min(tc.n, 2) || !slices.Equal(got, tc.want) {
			t.Fatalf("targets=%v count=%d", got, n)
		}
	}
	p := Policy{PersonFamiliarity: map[core.PersonKey]FamiliarityLevel{a: FamiliarityL3, b: "invalid"}}
	if p.EffectiveLevel(a, g) != FamiliarityL2 || p.PersonLevel(b) != FamiliarityL1 ||
		p.EffectiveLevel(a, core.PrivateChat(2001)) != FamiliarityL3 || FamiliarityRank("") != 1 {
		t.Fatal("默认上限或非法值处理错误")
	}
	p.ChatMaxLevel = map[core.ChatKey]FamiliarityLevel{g: "invalid"}
	if p.EffectiveLevel(a, g) != FamiliarityL1 {
		t.Fatal("无效群上限应保守降档")
	}
}

func TestDisclosureBoundaries(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "vis.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, b := core.QQPerson(2001), core.QQPerson(2002)
	g := core.GroupChat(9001)
	m := MemoryView{MemID: "m", VerID: "v", Provider: a, Subjects: []string{string(a)},
		SourceChat: core.PrivateChat(2001), Visibility: "private", EvidenceKind: "self_report", Title: "星空列车"}
	c := NewChecker(DefaultConfig(), nil)
	aud := Audience{Chat: g, Kind: "group", SpeakerTexts: map[core.PersonKey]string{a: m.Title, b: "早"}}
	var links []store.SourceLink
	check := func(aud Audience, allowed bool, reason core.ReasonCode) {
		t.Helper()
		res, err := c.Check(ctx, db, m, links, aud)
		if err != nil || res.Allowed != allowed || res.Reason != reason || !core.ValidReason(reason) {
			t.Fatalf("want %s, got %+v %v", reason, res, err)
		}
		if reason == "VIS_SHARED_OPEN" && (!res.HideSourceChat || res.DisclosedContent != "纸船" || res.IsPrivateInjection) {
			t.Fatalf("脱敏错误 %+v", res)
		}
	}
	check(aud, false, "VIS_SPEAKER_AMBIGUOUS")
	aud.TargetSpeakers = []core.PersonKey{b}
	check(aud, false, "VIS_SPEAKER_AMBIGUOUS")
	aud.TargetSpeakers = []core.PersonKey{a}
	m.Subjects = []string{string(b)}
	check(aud, false, "VIS_SPEAKER_AMBIGUOUS")
	m.Subjects = []string{string(a)}
	check(aud, true, "VIS_PRIVATE_BY_SPEAKER")

	shared := MemoryDisclosureRule{Disclosure: DisclosureSharedOpen, SharedContent: "纸船"}
	p := Policy{EnableCrossChatShared: true, ByVersion: map[string]MemoryDisclosureRule{"v": shared},
		ByMemory: map[string]MemoryDisclosureRule{"m": {Disclosure: DisclosureStrictPrivate}},
		PersonFamiliarity: map[core.PersonKey]FamiliarityLevel{a: FamiliarityL3}}
	c.SetPolicy(&p)
	check(aud, false, "VIS_STRICT_PRIVATE")
	check(Audience{Kind: "private", Chat: m.SourceChat}, true, "VIS_OK")
	check(Audience{Kind: "reflection"}, true, "VIS_OK")
	check(Audience{Kind: "self"}, false, "VIS_STRICT_PRIVATE")
	check(Audience{Kind: "maintainer", Chat: m.SourceChat, IncludePrivateForRelay: true}, false, "VIS_STRICT_PRIVATE")
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.SourceLink{OwnerType: "memory_ver", OwnerID: "v", SourceType: "message", SourceRef: "1"}); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.Injection{SesID: "s", Kind: "private_memory", Key: "m", Ref: "v"}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.Grant{GrantID: "allow", Action: "allow", MemID: "m", MemVerID: "v",
			TargetScope: "all", CoveredSources: []string{"v"}})
	}); err != nil {
		t.Fatal(err)
	}
	check(Audience{Kind: "group", Chat: g}, false, "VIS_STRICT_PRIVATE")
	check(Audience{Kind: "group", Chat: g, SessionID: "s"}, false, "VIS_STRICT_PRIVATE")
	if ok, err := GloballyVisible(ctx, db, m, nil, Audience{Policy: &p, CutoffPublishedAt: 1}); err != nil || ok {
		t.Fatal("全局公开绕过硬锁", err)
	}

	// 派生版本自己的来源为目标群，不能用同群规则覆盖底层私聊锁。
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.MemoryVersion{VerID: "v", MemID: "m", Op: "create",
			SourceChat: m.SourceChat, Provider: a, Visibility: "private", Scope: json.RawMessage("[]"),
			Subjects: []string{string(a)}, Tags: []string{}, MergedFrom: []store.MergedRef{}})
	}); err != nil {
		t.Fatal(err)
	}
	derived := MemoryView{MemID: "new", VerID: "derived", SourceChat: g, Visibility: "group"}
	res, err := c.Check(ctx, db, derived, []store.SourceLink{{SourceType: "memory_ver", SourceRef: "v"}}, aud)
	if err != nil || res.Allowed || res.Reason != "VIS_STRICT_PRIVATE" || !c.IsStrictPrivate(ctx, db, m) {
		t.Fatalf("派生硬锁 %+v %v", res, err)
	}

	m.MemID, m.EvidenceKind = "other", "playful"
	check(aud, false, "VIS_LEVEL_TOO_LOW")
	p.ChatMaxLevel = map[core.ChatKey]FamiliarityLevel{g: FamiliarityL3}
	c.SetPolicy(&p)
	check(aud, false, "VIS_LEVEL_TOO_LOW")
	shared.ApprovedByProvider = true
	p.ByVersion["v"] = shared
	c.SetPolicy(&p)
	check(aud, true, "VIS_SHARED_OPEN")
	m.Subjects = []string{string(a), string(b)}
	check(aud, false, "VIS_SPEAKER_AMBIGUOUS")
	m.Subjects = []string{string(a)}
	m.BasisPos = 3
	early := aud
	early.Cutoff = 2
	check(early, false, "VIS_AFTER_CUTOFF")
	m.BasisPos = 0
	p.ByVersion["v"] = MemoryDisclosureRule{Disclosure: DisclosureSharedOpen, SharedContent: "  "}
	c.SetPolicy(&p)
	check(aud, false, "VIS_PRIVATE_OTHER")
	p.ByVersion["v"] = shared
	c.SetPolicy(&p)
	m.VerID = "v2"
	check(aud, false, "VIS_PRIVATE_OTHER")
	m.VerID = "v"
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Grant{GrantID: "stop", MemID: m.MemID, TargetScope: "chat",
			TargetChat: g, Action: "revoke", CoveredSources: []string{}})
	}); err != nil {
		t.Fatal(err)
	}
	check(aud, false, "VIS_PRIVATE_OTHER")
	msg := store.Message{Chat: m.SourceChat, Sender: a, PlatformID: "test", Kind: core.KindChat, RecalledAt: time.Now(),
		Segments: []core.Segment{}, Flags: []string{}}
	if err := db.Write(ctx, func(tx *store.Tx) error { return store.Insert(ctx, tx, &msg) }); err != nil {
		t.Fatal(err)
	}
	links = []store.SourceLink{{SourceType: "message", SourceRef: "1"}}
	check(aud, false, "VIS_SOURCE_REVOKED")
}

func TestPolicySnapshotAndOverride(t *testing.T) {
	c := NewChecker(DefaultConfig(), nil)
	m := MemoryView{MemID: "m", VerID: "v", SourceChat: core.GroupChat(9001), Visibility: "public"}
	p := &Policy{ByVersion: map[string]MemoryDisclosureRule{"v": {Disclosure: DisclosureStrictPrivate}}}
	c.SetPolicy(p)
	delete(p.ByVersion, "v")
	a := Audience{Kind: "group", Chat: core.GroupChat(9002)}
	if got, err := c.Check(t.Context(), nil, m, nil, a); err != nil || got.Reason != "VIS_STRICT_PRIVATE" {
		t.Fatalf("策略快照被外部修改 %+v %v", got, err)
	}
	a.Policy = p
	if got, err := c.Check(t.Context(), nil, m, nil, a); err != nil || !got.Allowed {
		t.Fatalf("单次覆盖失败 %+v %v", got, err)
	}
	a.Policy = nil
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			c.SetPolicy(p)
			c.SetPolicy(nil)
		}
	}()
	for range 100 {
		if _, err := c.Check(t.Context(), nil, m, nil, a); err != nil {
			t.Error(err)
		}
	}
	wg.Wait()
}
