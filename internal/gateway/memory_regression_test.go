package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// M-C08 & M-C10：经网关真实取消请求时，使用独立收尾上下文关闭写栅栏、精确回滚第二次暂存、保留第一次暂存、拒绝迟到写，且 tool_calls 可无错完整读回
func TestMC08_MC10_GatewayCancelClosesFenceAndRollsBackSecondWrite(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	staged := map[string]string{} // tcID -> value
	rolledBack := map[string]bool{}
	secondStarted := make(chan struct{})
	secondProceed := make(chan struct{})
	secondDone := make(chan error, 1)
	var db *store.DB

	g, openedDB, url := setup(t, ToolDef{
		Name: "mem_write", InputSchema: json.RawMessage(`{"type":"object"}`), Kinds: []string{"chat"},
		Timeout: 300 * time.Millisecond, MaxPerAttempt: 5, MaxResultTokens: 500,
		Handler: func(hctx context.Context, c Call) (Result, error) {
			var a struct {
				Step string `json:"step"`
			}
			_ = json.Unmarshal(c.Args, &a)
			// 先校验 WriteFence 并模拟暂存写入
			if err := db.Write(hctx, func(tx *store.Tx) error {
				if err := c.WriteFence(hctx, tx, c.ID); err != nil {
					return err
				}
				mu.Lock()
				staged[c.ID] = a.Step
				mu.Unlock()
				return nil
			}); err != nil {
				return Result{}, err
			}
			if a.Step == "second" {
				close(secondStarted)
				<-hctx.Done()
				// 模拟取消后迟到写入（使用未取消上下文尝试绕过），必须被 WriteFence 拒绝
				go func() {
					<-secondProceed
					lateErr := db.Write(context.Background(), func(tx *store.Tx) error {
						return c.WriteFence(context.Background(), tx, c.ID)
					})
					secondDone <- lateErr
				}()
				return Result{}, hctx.Err()
			}
			return Result{Items: []Item{{Text: "ok:" + a.Step, Sources: []string{"mem:1"}}}}, nil
		},
	})
	db = openedDB

	batID := core.NewID("bat")
	now := time.Now()
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Batch{ID: batID, AttID: "att_cancel", State: "open", CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}

	writeFence := func(fctx context.Context, tx *store.Tx, tcID string) error {
		tc, ok, err := store.Get[store.ToolCall](fctx, tx, "tc_id = ?", tcID)
		if err != nil {
			return err
		}
		if !ok || tc.Status != "running" {
			return errors.New("write fenced")
		}
		return nil
	}
	rollback := func(rctx context.Context, tx *store.Tx, bID, tcID string) error {
		if rctx.Err() != nil {
			return rctx.Err()
		}
		mu.Lock()
		delete(staged, tcID)
		rolledBack[tcID] = true
		mu.Unlock()
		return nil
	}

	tok, _ := g.Open(OpenSpec{
		Att: "att_cancel", Wak: "w1", Ses: "s1", BatID: batID, Chat: core.GroupChat(1), Kind: "chat",
		Allowed: []string{"mem_write"}, MaxCalls: 5, Usage: &fakeUsage{},
		CanWriteBatch: true, WriteFence: writeFence, RollbackToolCall: rollback,
	})
	defer g.Close("att_cancel")

	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. 第一次写正常成功
	res1, isErr1 := callArgs(t, ctx, cs, "mem_write", map[string]any{"step": "first"})
	if isErr1 || !strings.Contains(res1, "ok:first") {
		t.Fatalf("第一次写应成功，got isErr=%v text=%q", isErr1, res1)
	}

	// 2. 第二次写过程中取消请求 ctx
	cctx, cancel := context.WithCancel(ctx)
	call2Done := make(chan struct{})
	go func() {
		defer close(call2Done)
		_, _, _ = callArgsErr(cctx, cs, "mem_write", map[string]any{"step": "second"})
	}()
	<-secondStarted
	cancel()
	<-call2Done

	// 等网关异步收尾落盘（最多 2 秒）
	deadline := time.Now().Add(2 * time.Second)
	var tcs []store.ToolCall
	for time.Now().Before(deadline) {
		var lerr error
		tcs, lerr = store.List[store.ToolCall](ctx, db, "started_at ASC", 0, "att_id = ?", "att_cancel")
		if lerr != nil {
			t.Fatalf("M-C10 回归：store.List[ToolCall] 扫描失败：%v", lerr)
		}
		if len(tcs) == 2 && tcs[1].Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(tcs) != 2 {
		t.Fatalf("期望 2 条 tool_calls，got %d", len(tcs))
	}
	if tcs[0].Status != "ok" || tcs[0].Reserved == 0 {
		t.Fatalf("第一次调用状态异常：%+v", tcs[0])
	}
	if tcs[1].Status == "running" {
		t.Fatalf("第二次调用取消后不得停留在 running：%+v", tcs[1])
	}
	// 验证第二次暂存已回滚、第一次暂存仍保留
	mu.Lock()
	if !rolledBack[tcs[1].ID] {
		mu.Unlock()
		t.Fatalf("第二次调用暂存应被回滚")
	}
	if staged[tcs[0].ID] != "first" || staged[tcs[1].ID] != "" {
		mu.Unlock()
		t.Fatalf("期望保留第一次暂存、撤回第二次暂存，got staged=%v", staged)
	}
	mu.Unlock()

	// 触发迟到写入，必须被 WriteFence 拒绝
	close(secondProceed)
	if lateErr := <-secondDone; lateErr == nil {
		t.Fatalf("取消后的迟到写必须被 WriteFence 拒绝")
	}
}

// M-C03 & M-C04：经网关交付记忆时，被截断淘汰的条目不登记接触集；登记事务失败时扣留正文；正常交付的普通记忆写入 session_injections
func TestMC03_MC04_GatewayMemoryDeliveryBoundaryAndWithhold(t *testing.T) {
	ctx := context.Background()
	var committed []DeliveredMemory
	failCommit := false

	g, db, url := setup(t, ToolDef{
		Name: "memory_search", InputSchema: json.RawMessage(`{"type":"object"}`), Kinds: []string{"chat"},
		Timeout: 5 * time.Second, MaxPerAttempt: 5, MaxResultTokens: 35, // 故意给小额度以触发第二条被截断淘汰
		Handler: func(hctx context.Context, c Call) (Result, error) {
			return Result{
				Items: []Item{
					{
						Text:    "[mem_1] 喜欢喝美式咖啡",
						Sources: []string{"mem:mem_1"},
						Memory:  &DeliveredMemory{MemID: "mem_1", VerID: "ver_1", IsPrivateInjection: false},
					},
					{
						Text:    "[mem_2] 这是一条很长很长很长很长很长很长很长很长很长很长很长很长很长很长很长很长很长的私密记忆正文",
						Sources: []string{"mem:mem_2"},
						Memory:  &DeliveredMemory{MemID: "mem_2", VerID: "ver_2", IsPrivateInjection: true},
					},
				},
			}, nil
		},
	})

	commitFn := func(cctx context.Context, tx *store.Tx, sesID, attID string, aud visibility.Audience, batID string, delivered []DeliveredMemory, now time.Time) error {
		if failCommit {
			return errors.New("simulated db write error")
		}
		committed = append([]DeliveredMemory(nil), delivered...)
		for _, dm := range delivered {
			kind := "memory"
			if dm.IsPrivateInjection {
				kind = "private_memory"
			}
			if err := store.Insert(cctx, tx, &store.Injection{
				SesID: sesID, Kind: kind, Key: dm.MemID, Ref: dm.VerID, Outcome: "included", AttID: attID, At: now,
			}); err != nil {
				return err
			}
		}
		return nil
	}

	tok, _ := g.Open(OpenSpec{
		Att: "att_mem", Wak: "w1", Ses: "ses_mem", Chat: core.GroupChat(1), Kind: "chat",
		Allowed: []string{"memory_search"}, MaxCalls: 5, Usage: &fakeUsage{},
		CommitMemoriesTx: commitFn,
	})
	defer g.Close("att_mem")

	cs, err := connect(t, url, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// 1. 正常调用：仅 mem_1 进入交付集并写入 session_injections(kind="memory")，被截断淘汰的 mem_2 不得登记
	txt1, isErr1 := callArgs(t, ctx, cs, "memory_search", map[string]any{})
	if isErr1 || !strings.Contains(txt1, "美式咖啡") || strings.Contains(txt1, "私密记忆正文") {
		t.Fatalf("应仅交付 mem_1 并截断 mem_2，got isErr=%v text=%q", isErr1, txt1)
	}
	if len(committed) != 1 || committed[0].MemID != "mem_1" {
		t.Fatalf("仅实际交付的 mem_1 应参与接触集登记，got %+v", committed)
	}
	injs, err := store.List[store.Injection](ctx, db, "", 0, "ses_id = ?", "ses_mem")
	if err != nil || len(injs) != 1 || injs[0].Kind != "memory" || injs[0].Key != "mem_1" {
		t.Fatalf("应只写入 1 条普通记忆接触集 mem_1，got %+v err=%v", injs, err)
	}

	// 2. 接触集登记事务失败：必须扣留全部正文并返回错误控制文案
	failCommit = true
	txt2, isErr2 := callArgs(t, ctx, cs, "memory_search", map[string]any{})
	if !isErr2 || strings.Contains(txt2, "美式咖啡") || txt2 != controlText[CtlFailed] {
		t.Fatalf("接触集登记失败时必须扣留正文并返回 CtlFailed，got isErr=%v text=%q", isErr2, txt2)
	}
}

func callArgs(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	txt, isErr, err := callArgsErr(ctx, cs, name, args)
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return txt, isErr
}

func callArgsErr(ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) (string, bool, error) {
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, err
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError, nil
}
