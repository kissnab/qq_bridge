package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// M-C01：按匹配确认码逐单绑定已发送问句；无关回复不绑定；核销与撤回拒绝历史旧证据
func TestMC01_GrantBindByCodeAndNewEvidenceOnly(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	chatA := core.PrivateChat(10001)
	groupG := core.GroupChat(20001)

	bat, _, tc := openBatchAndTool(t, db, chatA, clk.Now())
	m1Seq := seedMsg(t, db, chatA, personA, "我喜欢喝乌龙茶", clk.Now())
	m2Seq := seedMsg(t, db, chatA, personA, "我周末要去爬山", clk.Now())
	m1, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat, TcID: tc, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "喝茶", Content: "喜欢喝乌龙茶",
		SourceRefs: []string{fmt.Sprintf("m%d", m1Seq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat, TcID: tc, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "爬山", Content: "周末去爬山",
		SourceRefs: []string{fmt.Sprintf("m%d", m2Seq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat, clk.Now())

	// 同一次尝试创建两张待确认单
	req1, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_multi", ConfirmChat: chatA, MemID: m1.MemID, TargetScope: "chat", TargetChat: groupG,
	})
	if err != nil {
		t.Fatal(err)
	}
	req2, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_multi", ConfirmChat: chatA, MemID: m2.MemID, TargetScope: "chat", TargetChat: groupG,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 普通回复（不含任何确认码）不得绑定任意待确认单
	plainSeq := seedMsg(t, db, chatA, core.QQPerson(99999), "好的，我先问你两件事", clk.Now())
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return memory.BindConfirmMessageSeqTx(ctx, tx, "att_multi", chatA, plainSeq, "好的，我先问你两件事")
	}); err != nil {
		t.Fatal(err)
	}
	r1Row, _, _ := store.Get[store.GrantRequest](ctx, db, "req_id = ?", req1.ReqID)
	r2Row, _, _ := store.Get[store.GrantRequest](ctx, db, "req_id = ?", req2.ReqID)
	if r1Row.ConfirmMsgSeq != 0 || r2Row.ConfirmMsgSeq != 0 {
		t.Fatalf("普通回复不应绑定确认单：r1=%d r2=%d", r1Row.ConfirmMsgSeq, r2Row.ConfirmMsgSeq)
	}

	// 2. 分别发送含 req1 和 req2 确认码的问句，各自精准绑定到对应消息序号
	ask1Text := "关于乌龙茶能公开吗？请回复 同意公开 " + req1.ConfirmCode
	ask1Seq := seedMsg(t, db, chatA, core.QQPerson(99999), ask1Text, clk.Now())
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return memory.BindConfirmMessageSeqTx(ctx, tx, "att_multi", chatA, ask1Seq, ask1Text)
	}); err != nil {
		t.Fatal(err)
	}
	r1Row, _, _ = store.Get[store.GrantRequest](ctx, db, "req_id = ?", req1.ReqID)
	r2Row, _, _ = store.Get[store.GrantRequest](ctx, db, "req_id = ?", req2.ReqID)
	if r1Row.ConfirmMsgSeq != ask1Seq || r2Row.ConfirmMsgSeq != 0 {
		t.Fatalf("ask1 应只绑定 req1：r1=%d(want %d) r2=%d(want 0)", r1Row.ConfirmMsgSeq, ask1Seq, r2Row.ConfirmMsgSeq)
	}

	ask2Text := "关于爬山能公开吗？请回复 同意公开 " + req2.ConfirmCode
	ask2Seq := seedMsg(t, db, chatA, core.QQPerson(99999), ask2Text, clk.Now())
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return memory.BindConfirmMessageSeqTx(ctx, tx, "att_multi", chatA, ask2Seq, ask2Text)
	}); err != nil {
		t.Fatal(err)
	}
	r2Row, _, _ = store.Get[store.GrantRequest](ctx, db, "req_id = ?", req2.ReqID)
	if r2Row.ConfirmMsgSeq != ask2Seq {
		t.Fatalf("ask2 应绑定 req2：got %d want %d", r2Row.ConfirmMsgSeq, ask2Seq)
	}

	// 3. 核销和撤回拒绝不在 AllowedEvidenceSeqs（本次新消息集合）中的旧消息
	ok1Seq := seedMsg(t, db, chatA, personA, "同意公开 "+req1.ConfirmCode, clk.Now())
	otherNewSeq := seedMsg(t, db, chatA, personA, "嗯嗯", clk.Now())
	if _, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{
		AttID: "att_old", Chat: chatA, ReqID: req1.ReqID,
		EvidenceRef: fmt.Sprintf("m%d", ok1Seq), AllowedEvidenceSeqs: []int64{otherNewSeq},
	}); !errors.Is(err, memory.ErrGrantInvalidEvidence) {
		t.Fatalf("历史旧消息核销应报 ErrGrantInvalidEvidence，got %v", err)
	}
	// 用包含 ok1Seq 的新消息集正常核销
	if _, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{
		AttID: "att_ok", Chat: chatA, ReqID: req1.ReqID,
		EvidenceRef: fmt.Sprintf("m%d", ok1Seq), AllowedEvidenceSeqs: []int64{ok1Seq},
	}); err != nil {
		t.Fatalf("新消息核销应成功：%v", err)
	}
	// 撤回同样拒绝不在本次新消息集中的历史消息
	revSeq := seedMsg(t, db, chatA, personA, "别公开了", clk.Now())
	laterSeq := seedMsg(t, db, chatA, personA, "晚安", clk.Now())
	if _, err := svc.RevokeGrant(ctx, memory.GrantRevokeInput{
		AttID: "att_rev_old", Chat: chatA, MemID: m1.MemID, TargetScope: "all",
		EvidenceRef: fmt.Sprintf("m%d", revSeq), AllowedEvidenceSeqs: []int64{laterSeq},
	}); !errors.Is(err, memory.ErrGrantInvalidEvidence) {
		t.Fatalf("历史旧消息撤回应报 ErrGrantInvalidEvidence，got %v", err)
	}
}

// M-C02：RequestGrant 复查所有底层来源可见性/撤回状态，拒绝群来源私聊申请与混合提供者授权单
func TestMC02_RequestGrantChecksAllSourcesAndSingleProvider(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	personB := core.QQPerson(10002)
	chatA := core.PrivateChat(10001)
	groupG := core.GroupChat(20001)
	groupG2 := core.GroupChat(20002)

	// 1. 群来源记忆在提供者私聊申请应被拒绝（与统一引擎一致）
	bat1, _, tc1 := openBatchAndTool(t, db, groupG, clk.Now())
	gMsg := seedMsg(t, db, groupG, personA, "我在群里说下周团建", clk.Now())
	mGroup, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "团建", Content: "下周团建",
		SourceRefs: []string{fmt.Sprintf("m%d", gMsg)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat1, clk.Now())

	if res, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_g_priv", ConfirmChat: chatA, MemID: mGroup.MemID, TargetScope: "chat", TargetChat: groupG2,
	}); !errors.Is(err, memory.ErrConfirmChatForbidden) || res.MemContent != "" {
		t.Fatalf("群来源在私聊申请应被拒且不返回正文，got res=%+v err=%v", res, err)
	}

	// 2. 混合提供者多来源记忆（A + B 合并）申请公开应被拒绝
	bat2, _, tc2 := openBatchAndTool(t, db, groupG, clk.Now())
	gMsgB := seedMsg(t, db, groupG, personB, "B 说下周团建带烧烤", clk.Now())
	mB, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, TcID: tc2, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personB)}, Title: "烧烤", Content: "团建带烧烤",
		SourceRefs: []string{fmt.Sprintf("m%d", gMsgB)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat2, clk.Now())

	batMerge, _, tcMerge := openBatchAndTool(t, db, groupG, clk.Now())
	mMixed, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batMerge, TcID: tcMerge, Audience: visibility.Audience{Chat: groupG, Kind: "reflection"},
		Op: "create", Category: "event", EvidenceKind: "event",
		Subjects: []string{string(personA), string(personB)}, Title: "团建汇总", Content: "下周团建加烧烤",
		MergeFrom: []store.MergedRef{{MemID: mGroup.MemID, VerID: mGroup.VerID}, {MemID: mB.MemID, VerID: mB.VerID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, batMerge, clk.Now())

	if res, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_mix", ConfirmChat: groupG, MemID: mMixed.MemID, TargetScope: "chat", TargetChat: groupG2,
	}); !errors.Is(err, memory.ErrConfirmChatForbidden) || res.MemContent != "" {
		t.Fatalf("混合提供者记忆应拒绝单提供者授权单，got res=%+v err=%v", res, err)
	}

	// 3. 底层来源消息已撤回时，在原会话申请也必须拒绝且不返回正文
	if err := db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(clk.Now())}, "msg_seq = ?", gMsg)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_rec", ConfirmChat: groupG, MemID: mGroup.MemID, TargetScope: "chat", TargetChat: groupG2,
	}); !errors.Is(err, memory.ErrConfirmChatForbidden) || res.MemContent != "" {
		t.Fatalf("底层来源已撤回时应拒绝申请且不返回正文，got res=%+v err=%v", res, err)
	}
}

// M-C07：历史截止点检索不依赖当前 FTS/向量索引，即使实体后续更名或删除仍能召回历史版本
func TestMC07_CutoffSearchRecallsRenamedAndDeletedHistoricalVersions(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	groupG := core.GroupChat(20001)

	bat1, _, tc1 := openBatchAndTool(t, db, groupG, clk.Now())
	msg1 := seedMsg(t, db, groupG, personA, "我常住北京", clk.Now())
	msg2 := seedMsg(t, db, groupG, personA, "我养了一只橘猫", clk.Now())
	mCity, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "北京", Content: "常住北京",
		SourceRefs: []string{fmt.Sprintf("m%d", msg1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	mCat, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "橘猫", Content: "养了一只橘猫",
		SourceRefs: []string{fmt.Sprintf("m%d", msg2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t1 := clk.Now()
	publishBatch(t, db, svc, bat1, t1)

	// 在 t1 之后设置历史截止点
	cutoffAt := core.Millis(t1.Add(time.Second))
	clk.t = clk.t.Add(time.Minute)

	// 之后将 mCity 改名为“上海”，将 mCat 删除
	bat2, _, tc2 := openBatchAndTool(t, db, groupG, clk.Now())
	msg3 := seedMsg(t, db, groupG, personA, "我搬到上海了", clk.Now())
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, TcID: tc2, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "update", MemID: mCity.MemID, Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "上海", Content: "搬到上海了",
		SourceRefs: []string{fmt.Sprintf("m%d", msg3)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, TcID: tc2, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "delete", MemID: mCat.MemID,
	}); err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat2, clk.Now())

	// 当前态查“北京”和“橘猫”均应为空
	curCity, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group"}, Query: "北京"})
	if len(curCity.Hits) != 0 {
		t.Fatalf("当前态查北京应为 0 条，got %d", len(curCity.Hits))
	}
	curCat, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group"}, Query: "橘猫"})
	if len(curCat.Hits) != 0 {
		t.Fatalf("当前态查橘猫应为 0 条，got %d", len(curCat.Hits))
	}

	// 历史截止点查“北京”和“橘猫”必须精确召回改名/删除前的历史版本
	histCity, err := svc.Search(ctx, memory.SearchRequest{
		Audience: visibility.Audience{Chat: groupG, Kind: "group", CutoffPublishedAt: cutoffAt}, Query: "北京",
	})
	if err != nil || len(histCity.Hits) != 1 || histCity.Hits[0].Memory.Title != "北京" {
		t.Fatalf("历史截止点查北京应召回历史版本，got %+v err=%v", histCity.Hits, err)
	}
	histCat, err := svc.Search(ctx, memory.SearchRequest{
		Audience: visibility.Audience{Chat: groupG, Kind: "group", CutoffPublishedAt: cutoffAt}, Query: "橘猫",
	})
	if err != nil || len(histCat.Hits) != 1 || histCat.Hits[0].Memory.Title != "橘猫" {
		t.Fatalf("历史截止点查橘猫应召回删除前历史版本，got %+v err=%v", histCat.Hits, err)
	}
}

func TestMemorySourceCutoffBoundaries(t *testing.T) {
	db, svc, clk := openTestEnv(t)
	chat, now := core.GroupChat(20001), clk.Now()
	seq := seedMsg(t, db, chat, core.QQPerson(10001), "来源消息", now)
	at := core.Millis(now)
	for _, tt := range []struct {
		name, kind string
		cut, pub   int64
		allowed    bool
	}{
		{"仅按发布时间查询", "group", 0, at, true},
		{"回放包含判断点消息", "group", seq, at, true},
		{"复盘空水位", "reflection", 0, at + 1, false},
		{"复盘排除截止时刻", "reflection", seq, at, false},
		{"复盘包含截止前消息", "reflection", seq, at + 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bat, _, tc := openBatchAndTool(t, db, chat, now)
			_, err := svc.SaveMemory(t.Context(), memory.SaveMemoryRequest{
				BatID: bat, TcID: tc, Op: "create", Category: "fact", EvidenceKind: "self_report",
				Audience: visibility.Audience{Chat: chat, Kind: tt.kind, Cutoff: tt.cut, CutoffPublishedAt: tt.pub},
				Content: "来源消息", SourceRefs: []string{fmt.Sprintf("m%d", seq)},
			})
			if tt.allowed && err != nil {
				t.Fatal(err)
			}
			if !tt.allowed && (err == nil || err.Error() != fmt.Sprintf("来源消息 m%d 超过截止位置", seq)) {
				t.Fatalf("应拒绝窗口外来源，得到 %v", err)
			}
		})
	}
}

// M-C09：合并血缘（merged_from_json）在 RevokeBatch 时检出派生记忆并失效接触过派生记忆的活跃会话
func TestMC09_RevokeBatchFindsMergedDerivedAndInvalidatesSessions(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	groupG := core.GroupChat(20001)

	bat1, _, tc1 := openBatchAndTool(t, db, groupG, clk.Now())
	msg1 := seedMsg(t, db, groupG, personA, "我喜欢吃川菜", clk.Now())
	m1, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "川菜", Content: "喜欢吃川菜",
		SourceRefs: []string{fmt.Sprintf("m%d", msg1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat1, clk.Now())

	bat2, _, tc2 := openBatchAndTool(t, db, groupG, clk.Now())
	msg2 := seedMsg(t, db, groupG, personA, "特别喜欢水煮鱼", clk.Now())
	m2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, TcID: tc2, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "水煮鱼", Content: "特别喜欢水煮鱼",
		SourceRefs: []string{fmt.Sprintf("m%d", msg2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat2, clk.Now())

	// 合并 m1 + m2 生成派生记忆 m3（写入 merged_from_json）
	batMerge, _, tcMerge := openBatchAndTool(t, db, groupG, clk.Now())
	m3, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batMerge, TcID: tcMerge, Audience: visibility.Audience{Chat: groupG, Kind: "reflection"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "饮食偏好", Content: "喜欢川菜尤其是水煮鱼",
		MergeFrom: []store.MergedRef{{MemID: m1.MemID, VerID: m1.VerID}, {MemID: m2.MemID, VerID: m2.VerID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, batMerge, clk.Now())

	// N-01：直接使用发布后的真实投影，原群仍能检索两条源记忆，不能看到派生正文。
	derived, ok, err := store.Get[store.Memory](ctx, db, "mem_id = ?", m3.MemID)
	if err != nil || !ok || derived.Visibility != "reflection_only" {
		t.Fatalf("派生记忆可见性异常：%+v %v", derived, err)
	}
	for query, want := range map[string]string{"川菜": m1.VerID, "水煮鱼": m2.VerID} {
		res, err := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group"}, Query: query})
		if err != nil || len(res.Hits) != 1 || res.Hits[0].Memory.VerID != want {
			t.Fatalf("合并后原群检索 %q：%+v %v", query, res.Hits, err)
		}
	}

	// 一个活跃会话只接触过派生记忆 m3（通过交付登记写入 session_injections）
	sesDerived := seedSession(t, db, groupG, clk.Now())
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return svc.CommitDeliveredMemoriesTx(ctx, tx, sesDerived, "att_der", visibility.Audience{Chat: groupG, Kind: "reflection", SessionID: sesDerived}, "", []memory.DeliveredMemory{{
			MemID: m3.MemID, VerID: m3.VerID,
		}}, clk.Now())
	}); err != nil {
		t.Fatal(err)
	}

	// 撤销源批次 bat1 → 必须检出 m3 派生版本并失效 sesDerived
	revRes, err := svc.RevokeBatch(ctx, bat1, false, "测试合并血缘撤销")
	if err != nil {
		t.Fatalf("RevokeBatch 失败：%v", err)
	}
	foundDerived := false
	for _, dv := range revRes.DerivedWarnings {
		if dv == m3.VerID {
			foundDerived = true
		}
	}
	if !foundDerived {
		t.Fatalf("DerivedWarnings 应包含合并派生版本 %s，got %v", m3.VerID, revRes.DerivedWarnings)
	}
	if revRes.LostSessions < 1 {
		t.Fatalf("应失效接触过派生记忆的活跃会话，got LostSessions=%d", revRes.LostSessions)
	}
	sesRow, _, _ := store.Get[store.Session](ctx, db, "ses_id = ?", sesDerived)
	if sesRow.State != "lost" {
		t.Fatalf("接触过派生记忆的会话应变为 lost，got %s", sesRow.State)
	}
}

// M-C08：若存在仍处于 running 的工具调用写入了批次暂存，PublishBatchTx 拒绝发布未确认暂存
func TestMC08_PublishBatchRejectsUnconfirmedRunningToolCall(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	groupG := core.GroupChat(20001)

	bat, _, tc := openBatchAndTool(t, db, groupG, clk.Now())
	msg := seedMsg(t, db, groupG, personA, "未确认收尾测试", clk.Now())
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat, TcID: tc, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Fence: memory.DefaultWriteFence(bat),
		Op:    "create", Category: "fact", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "未确认", Content: "收尾失败测试",
		SourceRefs: []string{fmt.Sprintf("m%d", msg)},
	}); err != nil {
		t.Fatal(err)
	}
	// 注意：此时 tool_calls(tc) 仍为 running（模拟网关收尾写失败）
	err := db.Write(ctx, func(tx *store.Tx) error {
		_, err := svc.PublishBatchTx(ctx, tx, bat, clk.Now())
		return err
	})
	if !errors.Is(err, memory.ErrWriteFenced) {
		t.Fatalf("存在 running 工具调用暂存时 PublishBatchTx 应报 ErrWriteFenced，got %v", err)
	}
	// 确认 tool_calls.status 更新为 ok 后即可正常发布
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.ToolCall](ctx, tx, map[string]any{"status": "ok", "version_ids": []byte(`[]`)}, "tc_id = ?", tc)
		return err
	})
	// 验证 ToolCall 能被 GORM 完整读回（M-C10）
	tcRow, ok, err := store.Get[store.ToolCall](ctx, db, "tc_id = ?", tc)
	if err != nil || !ok || len(tcRow.VersionIDs) == 0 {
		t.Fatalf("读回 ToolCall 失败：ok=%v err=%v row=%+v", ok, err, tcRow)
	}
	var vids []string
	if err := json.Unmarshal(tcRow.VersionIDs, &vids); err != nil {
		t.Fatalf("VersionIDs JSON 解析失败：%v", err)
	}
	publishBatch(t, db, svc, bat, clk.Now())
}
