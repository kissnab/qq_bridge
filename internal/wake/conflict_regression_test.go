package wake

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type hookBrain struct {
	mu    sync.Mutex
	calls int
	hook  func(ctx context.Context, callIdx int, spec brain.RunSpec)
}

func (b *hookBrain) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	b.mu.Lock()
	b.calls++
	idx := b.calls
	b.mu.Unlock()
	if spec.BeforeDeliver != nil {
		if err := spec.BeforeDeliver(ctx, 0); err != nil {
			return brain.Result{ErrorClass: brain.ErrDeliveryRecordFailed, Runs: []brain.RunRecord{{}}}
		}
	}
	if b.hook != nil {
		b.hook(ctx, idx, spec)
	}
	r := ok(fmt.Sprintf("回复第%d次", idx))
	r.Runs = []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: true, ResultJSON: []byte(`{}`)}}
	if spec.Usage != nil {
		_ = spec.Usage.MarkDelivering(ctx, 0)
		_ = spec.Usage.RunEnd(ctx, 0, brain.Tokens{}, nil, true)
	}
	return r
}

// M-C05：并发版本冲突进入真实发布入口后，不卡在 publish_failed/publish_pending，
// 而是记录 MEM_PUBLISH_CONFLICT、丢弃冲突批次并失效旧会话，随后自动重试成功发布并前移水位。
func TestMC05_PublishConflictRecoversViaDiscardAndAutoRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := os.WriteFile(filepath.Join(dir, "base.md"), []byte("你是 A小姐。"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := core.Identity{SelfQQ: 10001, MaintainerQQ: 10002}
	chat := id.MaintainerChat()
	now := time.Now()
	if err := db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.EnsureChat(ctx, chat, core.ChatPrivate, "", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	memSvc := memory.New(db, memory.DefaultConfig(), nil, nil, nil)
	// 先创建并发布一条记忆 M1（v1）
	var srcSeq int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		var err error
		srcSeq, _, err = tx.InsertMessage(ctx, store.Message{
			Chat: chat, PlatformID: core.NewID("p"), Sender: core.QQPerson(10002), Origin: "realtime",
			Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "我喜欢打羽毛球"}}},
			Text: "我喜欢打羽毛球", PlatformTime: now, ReceivedAt: now,
		})
		return err
	})
	batInit := core.NewID("bat")
	_ = db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Batch{ID: batInit, AttID: "att_init", State: "open", CreatedAt: now})
	})
	m1, err := memSvc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batInit, Audience: visibility.Audience{Chat: chat, Kind: "private"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(core.QQPerson(10002))}, Title: "运动", Content: "喜欢打羽毛球",
		SourceRefs: []string{fmt.Sprintf("m%d", srcSeq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if _, err := memSvc.PublishBatchTx(ctx, tx, batInit, now); err != nil {
			return err
		}
		_, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "published", "published_at": store.Ms(now)}, "bat_id = ?", batInit)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 新来一条消息触发唤醒
	var msgSeq int64
	_ = db.Write(ctx, func(tx *store.Tx) error {
		var err error
		msgSeq, _, err = tx.InsertMessage(ctx, store.Message{
			Chat: chat, PlatformID: core.NewID("p"), Sender: core.QQPerson(10002), Origin: "realtime",
			Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "现在改打网球了"}}},
			Text: "现在改打网球了", PlatformTime: now.Add(time.Second), ReceivedAt: now.Add(time.Second),
		})
		return err
	})

	stager := &fakeStager{}
	hb := &hookBrain{
		hook: func(hctx context.Context, callIdx int, spec brain.RunSpec) {
			// 取当前尝试所属批次
			attRow, _, _ := store.Get[store.Attempt](hctx, db, "att_id = ?", spec.Att)
			if callIdx == 1 {
				// 第一次尝试基于 v1 暂存更新
				if _, err := memSvc.SaveMemory(hctx, memory.SaveMemoryRequest{
					BatID: attRow.BatID, Audience: visibility.Audience{Chat: chat, Kind: "private"},
					Op: "update", MemID: m1.MemID, Category: "preference", EvidenceKind: "self_report",
					Subjects: []string{string(core.QQPerson(10002))}, Title: "运动", Content: "改打网球了",
					SourceRefs: []string{fmt.Sprintf("m%d", msgSeq)},
				}); err != nil {
					t.Errorf("第1次尝试暂存失败：%v", err)
				}
				// 在本次尝试发布前，并发另一批次抢先修改并发布 M1（制造真实版本冲突）
				batOther := core.NewID("bat")
				_ = db.Write(hctx, func(tx *store.Tx) error {
					return store.Insert(hctx, tx, &store.Batch{ID: batOther, AttID: "att_other", State: "open", CreatedAt: now})
				})
				if _, err := memSvc.SaveMemory(hctx, memory.SaveMemoryRequest{
					BatID: batOther, Audience: visibility.Audience{Chat: chat, Kind: "private"},
					Op: "update", MemID: m1.MemID, Category: "preference", EvidenceKind: "self_report",
					Subjects: []string{string(core.QQPerson(10002))}, Title: "运动", Content: "并发批次先改成了乒乓球",
					SourceRefs: []string{fmt.Sprintf("m%d", msgSeq)},
				}); err != nil {
					t.Errorf("并发批次暂存失败：%v", err)
				}
				_ = db.Write(hctx, func(tx *store.Tx) error {
					if _, err := memSvc.PublishBatchTx(hctx, tx, batOther, time.Now()); err != nil {
						return err
					}
					_, err := store.Update[store.Batch](hctx, tx, map[string]any{"state": "published"}, "bat_id = ?", batOther)
					return err
				})
				return
			}
			// 第二次自动重试：基于最新 head 暂存更新，应顺利发布
			if _, err := memSvc.SaveMemory(hctx, memory.SaveMemoryRequest{
				BatID: attRow.BatID, Audience: visibility.Audience{Chat: chat, Kind: "private"},
				Op: "update", MemID: m1.MemID, Category: "preference", EvidenceKind: "self_report",
				Subjects: []string{string(core.QQPerson(10002))}, Title: "运动", Content: "重试后最终改打网球",
				SourceRefs: []string{fmt.Sprintf("m%d", msgSeq)},
			}); err != nil {
				t.Errorf("第2次重试暂存失败：%v", err)
			}
		},
	}

	cc := ctxbuild.DefaultConfig()
	cc.IdentityPath = filepath.Join(dir, "base.md")
	cfg := DefaultConfig()
	cfg.BackoffDefault, cfg.BackoffServer = 10*time.Millisecond, 10*time.Millisecond
	o := New(Deps{
		DB: db, Brain: hb, Builder: ctxbuild.New(db, cc, id, nil),
		Ledger: usage.New(db, usage.DefaultConfig(), nil, nil),
		Stager: stager, Memory: memSvc, Identity: id, Config: cfg,
	})

	enq, err := o.Enqueue(ctx, Request{
		Kind: KindPrivate.Name, Chat: chat,
		Trigger:   store.Trigger{Reason: "ROUTE_PRIVATE", MsgSeq: msgSeq, Sender: core.QQPerson(10002)},
		NotBefore: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Wake](ctx, tx, map[string]any{"not_before": int64(0)}, "wak_id = ?", enq.Wake)
		return err
	})
	o.schedule(ctx)
	deadline := time.Now().Add(5 * time.Second)
	var w store.Wake
	for time.Now().Before(deadline) {
		w, _, _ = store.Get[store.Wake](ctx, db, "wak_id = ?", enq.Wake)
		if w.State == StateSucceeded || w.State == StatePublishPending || w.State == StateAbandoned {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if w.State != StateSucceeded {
		t.Fatalf("版本冲突后应自动重试并最终 succeeded，不应卡在 %s", w.State)
	}
	if hb.calls != 2 {
		t.Fatalf("期望执行 2 次尝试（第 1 次冲突丢弃 + 第 2 次重试成功），got %d", hb.calls)
	}
	// 检查状态：第 1 次批次为 discarded，旧会话为 lost，存在 MEM_PUBLISH_CONFLICT 决策
	bats, _ := store.List[store.Batch](ctx, db, "created_at ASC", 0, "att_id <> '' AND att_id <> 'att_init' AND att_id <> 'att_other'")
	if len(bats) != 2 || bats[0].State != "discarded" || bats[1].State != "published" {
		t.Fatalf("期望批次状态 [discarded, published]，got %+v", bats)
	}
	sess, _ := store.List[store.Session](ctx, db, "opened_at ASC", 0, "chat = ?", string(chat))
	if len(sess) != 2 || sess[0].State != "lost" || sess[1].State != "active" {
		t.Fatalf("期望旧会话 lost、重试新建 active 会话，got %+v", sess)
	}
	decs, _ := db.DecisionsByReason(ctx, "MEM_PUBLISH_CONFLICT")
	if len(decs) != 1 {
		t.Fatalf("应记录 1 条 MEM_PUBLISH_CONFLICT 决策，got %d", len(decs))
	}
	// 检查最终记忆正文与处理水位已前移
	memRow, _, _ := store.Get[store.Memory](ctx, db, "mem_id = ?", m1.MemID)
	if memRow.Content != "重试后最终改打网球" {
		t.Fatalf("期望最终记忆为重试版本，got %q", memRow.Content)
	}
	cs, _, _ := store.Get[store.ChatState](ctx, db, "chat = ?", string(chat))
	if cs.ProcessedSeq != msgSeq {
		t.Fatalf("期望 processed_seq 前移至 %d，got %d", msgSeq, cs.ProcessedSeq)
	}
}
