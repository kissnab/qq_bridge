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

func TestDisclosureGrantAndDelivery(t *testing.T) {
	for _, action := range []string{"lock", "recall", "revoke", "update"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			db, svc, clk := openTestEnv(t)
			a, src, dst := core.QQPerson(2001), core.PrivateChat(2001), core.GroupChat(9001)
			seq := seedMsg(t, db, src, a, "蓝色纸船", clk.Now())
			bat, _, tc := openBatchAndTool(t, db, src, clk.Now())
			req := memory.SaveMemoryRequest{BatID: bat, TcID: tc, Audience: visibility.Audience{Chat: src, Kind: "private"},
				Op: "create", Category: "event", EvidenceKind: "playful", Subjects: []string{string(a)},
				Title: "纸船", Content: "蓝色纸船", SourceRefs: []string{fmt.Sprintf("m%d", seq)}}
			saved, err := svc.SaveMemory(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			publishBatch(t, db, svc, bat, clk.Now())
			p := &visibility.Policy{EnableCrossChatShared: true,
				ByVersion: map[string]visibility.MemoryDisclosureRule{saved.VerID: {
					Disclosure: visibility.DisclosureSharedOpen, SharedContent: "纸船", ApprovedByProvider: true}},
				PersonFamiliarity: map[core.PersonKey]visibility.FamiliarityLevel{a: visibility.FamiliarityL3},
				ChatMaxLevel: map[core.ChatKey]visibility.FamiliarityLevel{dst: visibility.FamiliarityL3}}
			svc.Checker().SetPolicy(p)
			aud := visibility.Audience{Kind: "group", Chat: dst, TargetSpeakers: []core.PersonKey{a}}
			res, err := svc.Search(ctx, memory.SearchRequest{Query: "纸船", Audience: aud})
			if err != nil || len(res.Hits) != 1 || !res.Hits[0].HideSourceChat {
				t.Fatalf("预召回失败 %+v %v", res, err)
			}
			switch action {
			case "lock":
				in := memory.GrantRequestInput{AttID: "ask", MemID: saved.MemID, ConfirmChat: src, TargetScope: "all"}
				pending, err := svc.RequestGrant(ctx, in)
				if err != nil {
					t.Fatal(err)
				}
				question := seedMsg(t, db, src, core.QQPerson(1001), pending.ConfirmCode, clk.Now())
				if err := db.Write(ctx, func(tx *store.Tx) error {
					return memory.BindConfirmMessageSeqTx(ctx, tx, "ask", src, question, pending.ConfirmCode)
				}); err != nil {
					t.Fatal(err)
				}
				yes := seedMsg(t, db, src, a, "同意公开 "+pending.ConfirmCode, clk.Now())
				svc.Checker().SetPolicy(&visibility.Policy{ByMemory: map[string]visibility.MemoryDisclosureRule{
					saved.MemID: {Disclosure: visibility.DisclosureStrictPrivate}}})
				if _, err := svc.RequestGrant(ctx, in); !errors.Is(err, memory.ErrConfirmChatForbidden) {
					t.Fatalf("申请未拒绝 %v", err)
				}
				_, err = svc.ConfirmGrant(ctx, memory.GrantConfirmInput{Chat: src, ReqID: pending.ReqID,
					EvidenceRef: fmt.Sprintf("m%d", yes), AllowedEvidenceSeqs: []int64{yes}})
				if !errors.Is(err, memory.ErrConfirmChatForbidden) {
					t.Fatalf("核销未拒绝 %v", err)
				}
			case "recall":
				err = db.Write(ctx, func(tx *store.Tx) error {
					_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(clk.Now())}, "msg_seq=?", seq)
					return err
				})
			case "revoke":
				n := seedMsg(t, db, src, a, "撤销", clk.Now())
				_, err = svc.RevokeGrant(ctx, memory.GrantRevokeInput{Chat: src, MemID: saved.MemID,
					EvidenceRef: fmt.Sprintf("m%d", n), AllowedEvidenceSeqs: []int64{n}})
			case "update":
				req.BatID, _, req.TcID = openBatchAndTool(t, db, src, clk.Now())
				req.Op, req.MemID, req.Content = "update", saved.MemID, "新版纸船"
				if _, err := svc.SaveMemory(ctx, req); err != nil {
					t.Fatal(err)
				}
				publishBatch(t, db, svc, req.BatID, clk.Now())
			}
			if err != nil {
				t.Fatal(err)
			}
			err = db.Write(ctx, func(tx *store.Tx) error {
				return svc.CommitDeliveredMemoriesTx(ctx, tx, "ses", "att", aud, "other_batch",
					[]memory.DeliveredMemory{{MemID: saved.MemID, VerID: saved.VerID}}, clk.Now())
			})
			if !errors.Is(err, memory.ErrVisibilityDenied) {
				t.Fatalf("应扣留在途结果 %v", err)
			}
		})
	}
}
