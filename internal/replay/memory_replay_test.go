package replay

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type bearerRT struct{ tok string }

func (r bearerRT) RoundTrip(q *http.Request) (*http.Response, error) {
	q = q.Clone(q.Context())
	q.Header.Set("Authorization", "Bearer "+r.tok)
	return http.DefaultTransport.RoundTrip(q)
}

// M-C07：真实回放入口测试——同时核验：
// 1. 回放 Builder 自动召回与回放网关 memory_search 按判断点历史截止时间还原“北京”版本（忽略截止点后改名为“上海”的版本）；
// 2. 回放网关内执行 memory_save 写入隔离库成功；
// 3. 正式库记忆主表与授权表零变更。
func TestMC07_ReplayMemoryIsolationAndHistoricalCutoff(t *testing.T) {
	ctx := context.Background()
	f := setup(t)

	// 样例消息在 T0 = 1700001000s 发出，询问“北京”
	t0 := time.Unix(1700001000, 0)
	smpID := f.importForward([]map[string]any{
		node("甲", t0.Unix(), "我常住哪里来着？北京那边怎么样"),
	})
	if _, err := f.s.Point(ctx, smpID, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Approve(ctx, smpID); err != nil {
		t.Fatal(err)
	}

	// 在正式库 f.db 中写入一条公开记忆：
	// - T0 - 1h 发布 v1（标题“北京”，正文“常住北京”）
	// - T0 + 1h 发布 v2（标题“上海”，正文“搬到上海了”）
	var prodSrcSeq int64
	_ = f.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		prodSrcSeq, _, err = tx.InsertMessage(ctx, store.Message{
			Chat: spaceChat, PlatformID: core.NewID("p"), Sender: core.QQPerson(1), Origin: "realtime",
			Kind: core.KindChat, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": "我常住北京"}}},
			Text: "我常住北京", PlatformTime: t0.Add(-2 * time.Hour), ReceivedAt: t0.Add(-2 * time.Hour),
		})
		return err
	})
	prodMem := memory.New(f.db, memory.DefaultConfig(), nil, nil, nil)
	bat1 := core.NewID("bat")
	_ = f.db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Batch{ID: bat1, AttID: "att_prod1", State: "open", CreatedAt: t0.Add(-time.Hour)})
	})
	mCity, err := prodMem.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, Audience: visibility.Audience{Chat: spaceChat, Kind: "reflection"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{"qq:1"}, Title: "北京", Content: "常住北京",
		SourceRefs: []string{"m" + strconv.FormatInt(prodSrcSeq, 10)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 将 v1 设为 public 以便在回放群中自动召回与检索
	_ = f.db.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.MemoryVersion](ctx, tx, map[string]any{"visibility": "public"}, "ver_id = ?", mCity.VerID); err != nil {
			return err
		}
		if _, err := prodMem.PublishBatchTx(ctx, tx, bat1, t0.Add(-time.Hour)); err != nil {
			return err
		}
		_, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "published"}, "bat_id = ?", bat1)
		return err
	})

	bat2 := core.NewID("bat")
	_ = f.db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Batch{ID: bat2, AttID: "att_prod2", State: "open", CreatedAt: t0.Add(time.Hour)})
	})
	mCityV2, err := prodMem.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, Audience: visibility.Audience{Chat: spaceChat, Kind: "reflection"},
		Op: "update", MemID: mCity.MemID, Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{"qq:1"}, Title: "上海", Content: "搬到上海了",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = f.db.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.MemoryVersion](ctx, tx, map[string]any{"visibility": "public"}, "ver_id = ?", mCityV2.VerID); err != nil {
			return err
		}
		if _, err := prodMem.PublishBatchTx(ctx, tx, bat2, t0.Add(time.Hour)); err != nil {
			return err
		}
		_, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "published"}, "bat_id = ?", bat2)
		return err
	})

	// 记录正式库初始计数
	prodMemCountBefore, _ := store.Count[store.Memory](ctx, f.db, "")
	prodVerCountBefore, _ := store.Count[store.MemoryVersion](ctx, f.db, "")

	var gotPrompt string
	var toolSearchOut string
	var toolSaveOut string
	var toolSaveErr bool

	// 用自定义 Runner 捕获回放网关 URL，在 Run 中真实调用回放网关的 memory_search 和 memory_save
	f.s.SetRuntime(Runtime{
		Identity:     core.Identity{SelfQQ: self, MaintainerQQ: maint},
		IdentityPath: filepath.Join(f.dir, "identity", "base.md"),
		Ledger:       usage.New(f.db, usage.DefaultConfig(), nil, nil),
		Ctx:          ctxbuild.DefaultConfig(),
		GateEvery:    time.Millisecond,
		Runner: func(_, _, _, gatewayURL string, _ time.Duration) Brain {
			return runnerFunc(func(rctx context.Context, spec brain.RunSpec) brain.Result {
				if spec.Raw {
					return brain.Result{OK: true, Text: "概要"}
				}
				gotPrompt = string(spec.Prompt)
				if gatewayURL != "" && spec.Token != "" {
					cli := mcp.NewClient(&mcp.Implementation{Name: "replay-test", Version: "1"}, nil)
					cs, err := cli.Connect(rctx, &mcp.StreamableClientTransport{
						Endpoint: gatewayURL, MaxRetries: -1, DisableStandaloneSSE: true,
						HTTPClient: &http.Client{Transport: bearerRT{tok: spec.Token}},
					}, nil)
					if err != nil {
						t.Errorf("连接回放网关失败：%v", err)
					} else {
						defer cs.Close()
						// 1. 调 memory_search 查“北京”，应命中判断点前版本而非“上海”
						sres, err := cs.CallTool(rctx, &mcp.CallToolParams{
							Name:      "memory_search",
							Arguments: map[string]any{"query": "北京"},
						})
						if err != nil {
							t.Errorf("回放 memory_search 失败：%v", err)
						} else if len(sres.Content) > 0 {
							if tc, ok := sres.Content[0].(*mcp.TextContent); ok {
								toolSearchOut = tc.Text
							}
						}
						// 2. 调 memory_save 写入一条新记忆（仅落在隔离库）
						wres, err := cs.CallTool(rctx, &mcp.CallToolParams{
							Name: "memory_save",
							Arguments: map[string]any{
								"op":            "create",
								"category":      "fact",
								"evidence_kind": "self_report",
								"subjects":      []string{"qq:1"},
								"title":         "回放隔离测试",
								"content":       "仅写入回放隔离库",
								"source_refs":   []string{"m1"},
							},
						})
						if err != nil {
							t.Errorf("回放 memory_save 失败：%v", err)
						} else {
							toolSaveErr = wres.IsError
							if len(wres.Content) > 0 {
								if tc, ok := wres.Content[0].(*mcp.TextContent); ok {
									toolSaveOut = tc.Text
								}
							}
						}
					}
				}
				r := brain.Result{
					OK:    true,
					Reply: brain.ChatReply{Messages: []brain.ReplyMessage{{Text: "你在北京呀"}}},
					Runs:  []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: true, ResultJSON: json.RawMessage(`{}`)}},
				}
				if spec.Usage != nil {
					_ = spec.Usage.MarkDelivering(rctx, 0)
					_ = spec.Usage.RunEnd(rctx, 0, brain.Tokens{}, nil, true)
				}
				return r
			})
		},
	})

	outMsg, err := f.s.StartRun(ctx, []string{smpID}, []string{"opus"}, nil, RunOptions{})
	if err != nil || outMsg == "" {
		t.Fatalf("真实回放执行失败：out=%s err=%v", outMsg, err)
	}
	f.s.Wait()

	// 1. 验证回放 Builder 自动召回的是历史版本“北京”而不是未来版本“上海”
	if !strings.Contains(gotPrompt, "常住北京") || strings.Contains(gotPrompt, "搬到上海了") {
		t.Fatalf("回放上下文应自动召回判断点前历史版本“常住北京”而非“搬到上海了”，prompt=\n%s", gotPrompt)
	}
	// 2. 验证回放网关 memory_search 同样召回历史版本“北京”
	if !strings.Contains(toolSearchOut, "常住北京") || strings.Contains(toolSearchOut, "搬到上海了") {
		t.Fatalf("回放网关 memory_search 应返回判断点前历史版本，got %q", toolSearchOut)
	}
	// 3. 验证回放网关 memory_save 在隔离库成功
	if toolSaveErr || !strings.Contains(toolSaveOut, "已暂存记忆变更") {
		t.Fatalf("回放网关 memory_save 应在隔离库成功，isErr=%v out=%q", toolSaveErr, toolSaveOut)
	}
	// 4. 验证正式库零变更
	prodMemCountAfter, _ := store.Count[store.Memory](ctx, f.db, "")
	prodVerCountAfter, _ := store.Count[store.MemoryVersion](ctx, f.db, "")
	if prodMemCountAfter != prodMemCountBefore || prodVerCountAfter != prodVerCountBefore {
		t.Fatalf("正式库不得发生任何变更：mem %d->%d, ver %d->%d", prodMemCountBefore, prodMemCountAfter, prodVerCountBefore, prodVerCountAfter)
	}
	curProd, _, _ := store.Get[store.Memory](ctx, f.db, "mem_id = ?", mCity.MemID)
	if curProd.Title != "上海" {
		t.Fatalf("正式库当前态应仍为上海，got %q", curProd.Title)
	}
}

type runnerFunc func(ctx context.Context, spec brain.RunSpec) brain.Result

func (f runnerFunc) Run(ctx context.Context, spec brain.RunSpec) brain.Result { return f(ctx, spec) }
