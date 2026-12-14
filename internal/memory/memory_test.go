package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type fixedClock struct{ t time.Time }

func (c *fixedClock) Now() time.Time { return c.t }

func openTestEnv(t *testing.T) (*store.DB, *memory.Service, *fixedClock) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clk := &fixedClock{t: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)}
	svc := memory.New(db, memory.DefaultConfig(), nil, clk, nil)
	return db, svc, clk
}

func seedMsg(t *testing.T, db *store.DB, chat core.ChatKey, sender core.PersonKey, text string, at time.Time) int64 {
	t.Helper()
	ctx := context.Background()
	var seq int64
	err := db.Write(ctx, func(tx *store.Tx) error {
		m := store.Message{
			Chat:         chat,
			PlatformID:   core.NewID("pmsg"),
			Sender:       sender,
			Kind:         core.KindChat,
			Text:         text,
			Flags:        []string{},
			Segments:     []core.Segment{{Type: "text", Data: map[string]any{"text": text}}},
			PlatformTime: at,
			ReceivedAt:   at,
		}
		if err := store.Insert(ctx, tx, &m); err != nil {
			return err
		}
		seq = m.Seq
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func openBatchAndTool(t *testing.T, db *store.DB, chat core.ChatKey, now time.Time) (batID, attID, tcID string) {
	t.Helper()
	ctx := context.Background()
	attID = core.NewID("att")
	batID = core.NewID("bat")
	tcID = core.NewID("tc")
	err := db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.Batch{ID: batID, AttID: attID, State: "open", CreatedAt: now}); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.ToolCall{
			ID: tcID, AttID: attID, WakID: "wak_test", Chat: chat, Tool: "memory_save",
			Args: "{}", Status: "running", Meta: map[string]any{}, VersionIDs: json.RawMessage(`[]`), StartedAt: now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return batID, attID, tcID
}

func publishBatch(t *testing.T, db *store.DB, svc *memory.Service, batID string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	err := db.Write(ctx, func(tx *store.Tx) error {
		// 模拟网关在调用结束后把已完成的 tool_calls 标为 ok，再进入批次发布
		if bat, ok, err := store.Get[store.Batch](ctx, tx, "bat_id = ?", batID); err == nil && ok && bat.AttID != "" {
			if _, err := store.Update[store.ToolCall](ctx, tx, map[string]any{"status": "ok", "ended_at": store.Ms(now)}, "att_id = ? AND status = ?", bat.AttID, "running"); err != nil {
				return err
			}
		}
		if _, err := svc.PublishBatchTx(ctx, tx, batID, now); err != nil {
			return err
		}
		_, err := store.Update[store.Batch](ctx, tx, map[string]any{
			"state": "published", "committed_at": store.Ms(now), "published_at": store.Ms(now),
		}, "bat_id = ?", batID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func seedSession(t *testing.T, db *store.DB, chat core.ChatKey, now time.Time) string {
	t.Helper()
	ctx := context.Background()
	sesID := core.NewID("ses")
	err := db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Session{
			ID: sesID, Chat: chat, Provider: "antigravity", Model: "test", SystemHash: "h1",
			SystemParts: json.RawMessage(`{}`), State: "active", OpenedAt: now, ModelUsage: json.RawMessage(`{}`),
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return sesID
}

// AC-1（MR-01）：群聊话题绑定三场景
func TestAC1_SpeakerTopicBinding(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	personB := core.QQPerson(10002)
	chatA := core.PrivateChat(10001)
	groupG := core.GroupChat(90001)

	msgA := seedMsg(t, db, chatA, personA, "我下周要考高数了", clk.Now())
	batID, _, tcID := openBatchAndTool(t, db, chatA, clk.Now())
	saved, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batID, TcID: tcID,
		Audience:     visibility.Audience{Chat: chatA, Kind: "private"},
		Op:           "create",
		Category:     "event",
		EvidenceKind: "self_report",
		Subjects:     []string{string(personA)},
		Title:        "下周考高数",
		Content:      "A 下周要考高数",
		Tags:         []string{"高数", "考试"},
		SourceRefs:   []string{fmt.Sprintf("m%d", msgA)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, batID, clk.Now())
	sesID := seedSession(t, db, groupG, clk.Now())

	// (a) 群里仅 B 问“A 考试准备咋样” → 拒（VIS_PRIVATE_OTHER）
	resA, err := svc.Search(ctx, memory.SearchRequest{
		AttID: "att_a",
		Audience: visibility.Audience{
			Chat: groupG, Kind: "group", SessionID: sesID,
			SpeakerTexts: map[core.PersonKey]string{personB: "A 高数考试准备咋样"},
		},
		Query: "高数 考试",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resA.Hits) != 0 {
		t.Fatalf("场景(a) 仅 B 问考试不应返回 A 的私聊记忆，got %d", len(resA.Hits))
	}

	// (b) 群里 B 问考试且同批 A 只发“早” → 拒（A 发言未触及考试主题）
	resB, err := svc.Search(ctx, memory.SearchRequest{
		AttID: "att_b",
		Audience: visibility.Audience{
			Chat: groupG, Kind: "group", SessionID: sesID,
			SpeakerTexts: map[core.PersonKey]string{
				personB: "A 高数考试准备咋样",
				personA: "早",
			},
		},
		Query: "高数 考试",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resB.Hits) != 0 {
		t.Fatalf("场景(b) A 只发“早”不应触发私聊记忆放行，got %d", len(resB.Hits))
	}

	// (c) 群里 A 自己发“高数复习不完了” → 放行、标注私聊来源、写 session_injections 与 first_private_injection_at
	resC, err := svc.Search(ctx, memory.SearchRequest{
		AttID: "att_c",
		Audience: visibility.Audience{
			Chat: groupG, Kind: "group", SessionID: sesID,
			SpeakerTexts: map[core.PersonKey]string{personA: "高数复习不完了"},
		},
		Query: "高数",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resC.Hits) != 1 || resC.Hits[0].Memory.MemID != saved.MemID {
		t.Fatalf("场景(c) 应放行 A 的私聊记忆，got %+v", resC.Hits)
	}
	if resC.Hits[0].Reason != "VIS_PRIVATE_BY_SPEAKER" || !resC.Hits[0].IsPrivateInjection {
		t.Fatalf("场景(c) 期望 VIS_PRIVATE_BY_SPEAKER + IsPrivateInjection=true，got %+v", resC.Hits[0])
	}
	// M-C03：仅 Search 命中但尚未最终交付前，不应提前写 session_injections 与 first_private_injection_at
	injsBefore, err := store.List[store.Injection](ctx, db, "", 0, "ses_id = ? AND kind = ? AND item_key = ?", sesID, "private_memory", saved.MemID)
	if err != nil || len(injsBefore) != 0 {
		t.Fatalf("未最终交付前不应写 private_memory 注入，got %d err=%v", len(injsBefore), err)
	}
	// 最终交付边界登记后，再验证 session_injections 与 sessions.first_private_injection_at
	audC := visibility.Audience{
		Chat: groupG, Kind: "group", SessionID: sesID,
		SpeakerTexts: map[core.PersonKey]string{personA: "高数复习不完了"},
	}
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return svc.CommitDeliveredMemoriesTx(ctx, tx, sesID, "att_c", audC, "", []memory.DeliveredMemory{{
			MemID: resC.Hits[0].Memory.MemID, VerID: resC.Hits[0].Memory.VerID, IsPrivateInjection: true,
		}}, clk.Now())
	}); err != nil {
		t.Fatalf("CommitDeliveredMemoriesTx 失败：%v", err)
	}
	injs, err := store.List[store.Injection](ctx, db, "", 0, "ses_id = ? AND kind = ? AND item_key = ?", sesID, "private_memory", saved.MemID)
	if err != nil || len(injs) != 1 {
		t.Fatalf("应登记 1 条 private_memory 注入，got %d err=%v", len(injs), err)
	}
	ses, ok, err := store.Get[store.Session](ctx, db, "ses_id = ?", sesID)
	if err != nil || !ok || ses.FirstPrivateInjectionAt.IsZero() {
		t.Fatalf("应设置 sessions.first_private_injection_at，got %+v", ses)
	}
}

// AC-2（MR-02）：私聊确认隔离、明确同意指令、单事务防重、v2 新来源不继承、他人越权、回放历史截止点
func TestAC2_GrantIsolationAndStrictConfirmation(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	personB := core.QQPerson(10002)
	chatA := core.PrivateChat(10001)
	groupG := core.GroupChat(90001)
	groupG2 := core.GroupChat(90002)

	m1Seq := seedMsg(t, db, chatA, personA, "下周三考高数", clk.Now())
	m2Seq := seedMsg(t, db, chatA, personA, "因身体不适申请高数缓考", clk.Now())
	bat1, _, tc1 := openBatchAndTool(t, db, chatA, clk.Now())
	m1, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "高数考试时间", Content: "下周三考高数",
		SourceRefs: []string{fmt.Sprintf("m%d", m1Seq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "高数缓考", Content: "因身体不适申请高数缓考",
		SourceRefs: []string{fmt.Sprintf("m%d", m2Seq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat1, clk.Now())

	// (a) 尝试在群 G 直接调用 RequestGrant(M1) → 硬拒 GRANT_CONFIRM_CHAT_FORBIDDEN
	if _, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_g", ConfirmChat: groupG, MemID: m1.MemID, TargetScope: "chat", TargetChat: groupG,
	}); !errors.Is(err, memory.ErrConfirmChatForbidden) {
		t.Fatalf("(a) 在群内发起私聊记忆确认应报 ErrConfirmChatForbidden，got %v", err)
	}

	// (b) 私聊发起 req1，回声绑定 confirm_msg_seq；回复“不要告诉任何人”/“早”均硬拒；回复“拒绝公开 G-XXXXXX”取消后不可再核销
	req1, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_req1", ConfirmChat: chatA, MemID: m1.MemID, TargetScope: "chat", TargetChat: groupG,
	})
	if err != nil {
		t.Fatal(err)
	}
	askText1 := "可以告诉群里吗？请回复 同意公开 " + req1.ConfirmCode
	askSeq1 := seedMsg(t, db, chatA, core.QQPerson(99999), askText1, clk.Now())
	if err := db.Write(ctx, func(tx *store.Tx) error {
		return memory.BindConfirmMessageSeqTx(ctx, tx, "att_req1", chatA, askSeq1, askText1)
	}); err != nil {
		t.Fatal(err)
	}
	noSeq := seedMsg(t, db, chatA, personA, "不要告诉任何人", clk.Now())
	if _, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c1", Chat: chatA, ReqID: req1.ReqID, EvidenceRef: fmt.Sprintf("m%d", noSeq), AllowedEvidenceSeqs: []int64{noSeq}}); !errors.Is(err, memory.ErrGrantNotConfirmed) {
		t.Fatalf("回复“不要告诉任何人”应硬拒，got %v", err)
	}
	earlySeq := seedMsg(t, db, chatA, personA, "早", clk.Now())
	if _, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c2", Chat: chatA, ReqID: req1.ReqID, EvidenceRef: fmt.Sprintf("m%d", earlySeq), AllowedEvidenceSeqs: []int64{earlySeq}}); !errors.Is(err, memory.ErrGrantNotConfirmed) {
		t.Fatalf("回复“早”应硬拒，got %v", err)
	}
	rejectSeq := seedMsg(t, db, chatA, personA, "拒绝公开 "+req1.ConfirmCode, clk.Now())
	cres, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c3", Chat: chatA, ReqID: req1.ReqID, EvidenceRef: fmt.Sprintf("m%d", rejectSeq), AllowedEvidenceSeqs: []int64{rejectSeq}})
	if err != nil || !cres.Cancelled {
		t.Fatalf("回复拒绝公开应置为 cancelled，got %+v err=%v", cres, err)
	}
	lateApproveSeq := seedMsg(t, db, chatA, personA, "同意公开 "+req1.ConfirmCode, clk.Now())
	if _, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c4", Chat: chatA, ReqID: req1.ReqID, EvidenceRef: fmt.Sprintf("m%d", lateApproveSeq), AllowedEvidenceSeqs: []int64{lateApproveSeq}}); !errors.Is(err, memory.ErrGrantNotConfirmed) {
		t.Fatalf("已取消的 req1 后续收到同意指令仍必须拒绝，got %v", err)
	}

	// (c) 发起 req2，A 回复“同意公开 G-YYYYYY” → 仅 M1 对群 G 可见，M2 与群 G2 仍不可见；重复核销幂等不写第二条
	req2, err := svc.RequestGrant(ctx, memory.GrantRequestInput{
		AttID: "att_req2", ConfirmChat: chatA, MemID: m1.MemID, TargetScope: "chat", TargetChat: groupG,
	})
	if err != nil {
		t.Fatal(err)
	}
	askText2 := "请回复 同意公开 " + req2.ConfirmCode
	askSeq2 := seedMsg(t, db, chatA, core.QQPerson(99999), askText2, clk.Now())
	_ = db.Write(ctx, func(tx *store.Tx) error { return memory.BindConfirmMessageSeqTx(ctx, tx, "att_req2", chatA, askSeq2, askText2) })
	okSeq := seedMsg(t, db, chatA, personA, "同意公开 "+req2.ConfirmCode, clk.Now())
	gRes, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c5", Chat: chatA, ReqID: req2.ReqID, EvidenceRef: fmt.Sprintf("m%d", okSeq), AllowedEvidenceSeqs: []int64{okSeq}})
	if err != nil || gRes.GrantID == "" || gRes.AlreadyConfirmed {
		t.Fatalf("确认 req2 应成功，got %+v err=%v", gRes, err)
	}
	// 重复确认应幂等
	gResDup, err := svc.ConfirmGrant(ctx, memory.GrantConfirmInput{AttID: "att_c6", Chat: chatA, ReqID: req2.ReqID, EvidenceRef: fmt.Sprintf("m%d", okSeq), AllowedEvidenceSeqs: []int64{okSeq}})
	if err != nil || !gResDup.AlreadyConfirmed {
		t.Fatalf("重复确认 req2 应返回 AlreadyConfirmed=true，got %+v err=%v", gResDup, err)
	}
	cnt, _ := store.Count[store.Grant](ctx, db, "req_id = ?", req2.ReqID)
	if cnt != 1 {
		t.Fatalf("grants 表中同一 req_id 只能有 1 条记录，got %d", cnt)
	}
	// 仅 M1 对群 G 可见，M2 与群 G2 均不可见
	hitsG, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group"}, Query: "高数"})
	if len(hitsG.Hits) != 1 || hitsG.Hits[0].Memory.MemID != m1.MemID {
		t.Fatalf("群 G 应只看到 M1，got %+v", hitsG.Hits)
	}
	hitsG2, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG2, Kind: "group"}, Query: "高数"})
	if len(hitsG2.Hits) != 0 {
		t.Fatalf("群 G2 不应看到 M1，got %+v", hitsG2.Hits)
	}

	// (d) 群会话已注入 M2@v1 后，M2 更新为 v2 并加入一条新私聊来源 → 同会话重查 v2 不得继承 v1 可见性（VIS_PRIVATE_NEW_SOURCE）
	sesG := seedSession(t, db, groupG, clk.Now())
	_ = db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Injection{SesID: sesG, Kind: "private_memory", Key: m2.MemID, Ref: m2.VerID, Outcome: "included", At: clk.Now()})
	})
	m2ExtraSeq := seedMsg(t, db, chatA, personA, "医生建议静养两周", clk.Now())
	batUpd, _, tcUpd := openBatchAndTool(t, db, chatA, clk.Now())
	m2v2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batUpd, TcID: tcUpd, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m2.MemID, Category: "event", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "高数缓考", Content: "因身体不适申请高数缓考，医生建议静养两周",
		SourceRefs: []string{fmt.Sprintf("m%d", m2ExtraSeq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, batUpd, clk.Now())
	m2Row, _, _ := store.Get[store.Memory](ctx, db, "mem_id = ?", m2.MemID)
	m2Links, _ := store.List[store.SourceLink](ctx, db, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", m2v2.VerID)
	vres, err := svc.Checker().Check(ctx, db, visibility.MemoryViewFromPublished(m2Row), m2Links, visibility.Audience{
		Chat: groupG, Kind: "group", SessionID: sesG,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vres.Allowed || vres.Reason != "VIS_PRIVATE_NEW_SOURCE" {
		t.Fatalf("(d) v2 新增私聊来源应报 VIS_PRIVATE_NEW_SOURCE，got %+v", vres)
	}

	// (e) B 试图替 A 撤回 M1 授权 → 硬拒 GRANT_INVALID_EVIDENCE
	bRevSeq := seedMsg(t, db, chatA, personB, "别告诉群里了", clk.Now())
	if _, err := svc.RevokeGrant(ctx, memory.GrantRevokeInput{
		AttID: "att_rev_b", Chat: chatA, MemID: m1.MemID, TargetScope: "all", EvidenceRef: fmt.Sprintf("m%d", bRevSeq), AllowedEvidenceSeqs: []int64{bRevSeq},
	}); !errors.Is(err, memory.ErrGrantInvalidEvidence) {
		t.Fatalf("(e) B 替 A 撤回应报 ErrGrantInvalidEvidence，got %v", err)
	}

	// (f) A 在 T 之后撤回 M1 授权，但按历史截止点 T=okSeq 读取时 M1 仍对群 G 可见
	aRevSeq := seedMsg(t, db, chatA, personA, "算了别在群里说高数了", clk.Now())
	if _, err := svc.RevokeGrant(ctx, memory.GrantRevokeInput{
		AttID: "att_rev_a", Chat: chatA, MemID: m1.MemID, TargetScope: "all", EvidenceRef: fmt.Sprintf("m%d", aRevSeq), AllowedEvidenceSeqs: []int64{aRevSeq},
	}); err != nil {
		t.Fatal(err)
	}
	// 当前（cutoff=0）已不可见
	hitsNow, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group"}, Query: "高数"})
	if len(hitsNow.Hits) != 0 {
		t.Fatalf("撤回后当前群 G 不应再看到 M1")
	}
	// 历史截止点 T=okSeq 仍可见
	hitsHist, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: groupG, Kind: "group", Cutoff: okSeq}, Query: "高数"})
	if len(hitsHist.Hits) != 1 || hitsHist.Hits[0].Memory.MemID != m1.MemID {
		t.Fatalf("(f) 截止点 T 之后的 revoke 不应遮蔽 T 时刻有效授权，got %+v", hitsHist.Hits)
	}
}

// AC-3（MR-03）：写入许可、越权与调用级精确回滚、合并后底层来源撤回失效
func TestAC3_WriteFenceRollbackAndDerivedRevoke(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	chatA := core.PrivateChat(10001)
	groupG := core.GroupChat(90001)

	msg1 := seedMsg(t, db, chatA, personA, "喜欢喝拿铁", clk.Now())
	bat0, _, tc0 := openBatchAndTool(t, db, chatA, clk.Now())
	m, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat0, TcID: tc0, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Subjects: []string{string(personA)}, Title: "咖啡偏好", Content: "喜欢喝拿铁",
		SourceRefs: []string{fmt.Sprintf("m%d", msg1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat0, clk.Now())

	// (a) 群聊越权修改他人私聊记忆 → MEM_TARGET_FORBIDDEN
	batG, _, tcG := openBatchAndTool(t, db, groupG, clk.Now())
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batG, TcID: tcG, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "update", MemID: m.MemID, Category: "preference", EvidenceKind: "self_report",
		Title: "篡改", Content: "喜欢喝美式",
	}); !errors.Is(err, memory.ErrTargetForbidden) {
		t.Fatalf("(a) 群聊修改私聊记忆应报 ErrTargetForbidden，got %v", err)
	}

	// (b) 同一尝试内连续两次更新 M，第二次回滚恢复到第一次暂存态；第二次迟到写入被 WriteFence 拦下
	bat1, att1, tc1 := openBatchAndTool(t, db, chatA, clk.Now())
	v1, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m.MemID, Category: "preference", EvidenceKind: "self_report",
		Title: "咖啡偏好", Content: "喜欢喝燕麦拿铁",
	})
	if err != nil {
		t.Fatal(err)
	}
	tc2 := core.NewID("tc")
	_ = db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.ToolCall{
			ID: tc2, AttID: att1, WakID: "wak_test", Chat: chatA, Tool: "memory_save",
			Args: "{}", Status: "running", Meta: map[string]any{}, VersionIDs: json.RawMessage(`[]`), StartedAt: clk.Now(),
		})
	})
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc2, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m.MemID, Category: "preference", EvidenceKind: "self_report",
		Title: "咖啡偏好", Content: "超时的错误修改",
	}); err != nil {
		t.Fatal(err)
	}
	// 模拟 tc2 超时：标记 timeout 并在同事务回滚 tc2
	if err := db.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.ToolCall](ctx, tx, map[string]any{"status": "timeout"}, "tc_id = ?", tc2); err != nil {
			return err
		}
		return memory.RollbackToolCallTx(ctx, tx, bat1, tc2)
	}); err != nil {
		t.Fatal(err)
	}
	be, ok, err := store.Get[store.BatchEntity](ctx, db, "bat_id = ? AND entity_type = ? AND entity_id = ?", bat1, "memory", m.MemID)
	if err != nil || !ok || be.StagedVerID != v1.VerID {
		t.Fatalf("(b) 回滚 tc2 应恢复为 tc1 的暂存头 %s，got %+v", v1.VerID, be)
	}
	// 模拟 tc2 迟到写入 → 被 WriteFence 拦下
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat1, TcID: tc2, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m.MemID, Category: "preference", EvidenceKind: "self_report",
		Title: "迟到写入", Content: "不应落库",
	}); !errors.Is(err, memory.ErrWriteFenced) {
		t.Fatalf("(b) tc2 已超时，迟到写入必须被 WriteFence 拦截，got %v", err)
	}

	// (c) 复盘合并两条记忆后，撤回其中一个底层消息 → 派生记忆被过滤（VIS_SOURCE_REVOKED）
	msg2 := seedMsg(t, db, chatA, personA, "不加糖", clk.Now())
	bat2, _, tc3 := openBatchAndTool(t, db, chatA, clk.Now())
	m2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat2, TcID: tc3, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Title: "饮品甜度", Content: "喝咖啡不加糖", SourceRefs: []string{fmt.Sprintf("m%d", msg2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, bat2, clk.Now())

	batRef, _, tcRef := openBatchAndTool(t, db, "self", clk.Now())
	merged, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: batRef, TcID: tcRef, Audience: visibility.Audience{Chat: "self", Kind: "reflection"},
		Op: "create", Category: "preference", EvidenceKind: "self_report",
		Title: "咖啡习惯合并", Content: "喜欢喝拿铁且不加糖",
		MergeFrom: []store.MergedRef{{MemID: m.MemID, VerID: m.VerID}, {MemID: m2.MemID, VerID: m2.VerID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, batRef, clk.Now())
	// 撤回 msg2
	_ = db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(clk.Now())}, "msg_seq = ?", msg2)
		return err
	})
	mergedRow, _, _ := store.Get[store.Memory](ctx, db, "mem_id = ?", merged.MemID)
	mergedLinks, _ := store.List[store.SourceLink](ctx, db, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", merged.VerID)
	vres, err := svc.Checker().Check(ctx, db, visibility.MemoryViewFromPublished(mergedRow), mergedLinks, visibility.Audience{Chat: "self", Kind: "reflection"})
	if err != nil {
		t.Fatal(err)
	}
	if vres.Allowed || vres.Reason != "VIS_SOURCE_REVOKED" {
		t.Fatalf("(c) 合并记忆底层来源撤回后应报 VIS_SOURCE_REVOKED，got %+v", vres)
	}
}

// AC-4（MR-05）：批次撤销不抹除后续有效修改
func TestAC4_BatchRevokeConflictProtection(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	chatA := core.PrivateChat(10001)
	msgSeq := seedMsg(t, db, chatA, personA, "测试内容", clk.Now())

	// B0 创建 v0
	b0, _, tc0 := openBatchAndTool(t, db, chatA, clk.Now())
	m0, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b0, TcID: tc0, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Title: "城市", Content: "住在杭州", SourceRefs: []string{fmt.Sprintf("m%d", msgSeq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, b0, clk.Now())

	// B1 更新为 v1
	b1, _, tc1 := openBatchAndTool(t, db, chatA, clk.Now())
	_, err = svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m0.MemID, Category: "fact", EvidenceKind: "self_report",
		Title: "城市", Content: "搬到苏州",
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, b1, clk.Now())

	// B2 更新为 v2
	b2, _, tc2 := openBatchAndTool(t, db, chatA, clk.Now())
	v2, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b2, TcID: tc2, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: m0.MemID, Category: "fact", EvidenceKind: "self_report",
		Title: "城市", Content: "定居深圳",
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, b2, clk.Now())

	// 撤销 B1 默认必须报冲突，v2 完好无损
	_, err = svc.RevokeBatch(ctx, b1, false, "误操作")
	var ce *memory.ConflictError
	if !errors.As(err, &ce) || len(ce.Items) != 1 || ce.Items[0].Actual != v2.VerID {
		t.Fatalf("撤销已被前移的 B1 应报 ConflictError，got %v", err)
	}
	cur, _, _ := store.Get[store.Memory](ctx, db, "mem_id = ?", m0.MemID)
	if cur.Content != "定居深圳" {
		t.Fatalf("冲突中止后 v2 内容应完好，got %q", cur.Content)
	}

	// 撤销无后续修改的 B2 → 生成补偿版本还原回 v1（搬到苏州），并同步更新 FTS5
	res, err := svc.RevokeBatch(ctx, b2, false, "撤销 B2")
	if err != nil || len(res.Revoked) != 1 {
		t.Fatalf("撤销 B2 应成功，got %+v err=%v", res, err)
	}
	cur, _, _ = store.Get[store.Memory](ctx, db, "mem_id = ?", m0.MemID)
	if cur.Content != "搬到苏州" || cur.Deleted {
		t.Fatalf("撤销 B2 后应还原为“搬到苏州”，got %+v", cur)
	}
	hits, _ := svc.Search(ctx, memory.SearchRequest{Audience: visibility.Audience{Chat: chatA, Kind: "private"}, Query: "苏州"})
	if len(hits.Hits) != 1 {
		t.Fatalf("补偿还原后 FTS5 应能检索到“苏州”，got %d", len(hits.Hits))
	}
}

// AC-5（MR-11）：同批版本覆盖早于匹配
func TestAC5_BatchOverrideBeforeMatch(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	personA := core.QQPerson(10001)
	chatA := core.PrivateChat(10001)
	msg1 := seedMsg(t, db, chatA, personA, "在北京工作，养了一只橘猫", clk.Now())

	b0, _, tc0 := openBatchAndTool(t, db, chatA, clk.Now())
	mCity, _ := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b0, TcID: tc0, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Title: "工作城市", Content: "目前在北京工作", SourceRefs: []string{fmt.Sprintf("m%d", msg1)},
	})
	mCat, _ := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b0, TcID: tc0, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "fact", EvidenceKind: "self_report",
		Title: "宠物", Content: "家里养了一只橘猫", SourceRefs: []string{fmt.Sprintf("m%d", msg1)},
	})
	publishBatch(t, db, svc, b0, clk.Now())

	// 同批将“北京”改为“上海”，删除“橘猫”
	b1, _, tc1 := openBatchAndTool(t, db, chatA, clk.Now())
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "update", MemID: mCity.MemID, Category: "fact", EvidenceKind: "self_report",
		Title: "工作城市", Content: "已经调去上海工作",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b1, TcID: tc1, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "delete", MemID: mCat.MemID,
	}); err != nil {
		t.Fatal(err)
	}

	aud := visibility.Audience{Chat: chatA, Kind: "private"}
	// 本批次搜“北京”不再命中
	if res, _ := svc.Search(ctx, memory.SearchRequest{BatchID: b1, Audience: aud, Query: "北京"}); len(res.Hits) != 0 {
		t.Fatalf("同批已改为上海，搜北京不应命中，got %+v", res.Hits)
	}
	// 本批次搜“上海”准确命中
	if res, _ := svc.Search(ctx, memory.SearchRequest{BatchID: b1, Audience: aud, Query: "上海"}); len(res.Hits) != 1 || res.Hits[0].Memory.MemID != mCity.MemID {
		t.Fatalf("同批搜上海应命中，got %+v", res.Hits)
	}
	// 本批次搜“橘猫”被墓碑屏蔽
	if res, _ := svc.Search(ctx, memory.SearchRequest{BatchID: b1, Audience: aud, Query: "橘猫"}); len(res.Hits) != 0 {
		t.Fatalf("同批已删橘猫，应被屏蔽，got %+v", res.Hits)
	}
	// 并发另一尝试（BatchID=""）仍只看到已发布的“北京”
	if res, _ := svc.Search(ctx, memory.SearchRequest{BatchID: "", Audience: aud, Query: "北京"}); len(res.Hits) != 1 {
		t.Fatalf("未发布前其他尝试应仍看到北京，got %+v", res.Hits)
	}
}

// AC-6（MR-10）：纯 FTS5 降级与补取候选（前 25 条高分命中均为他人私聊被过滤时，自动扩窗仍返回第 26 条可见记忆）
func TestAC6_PureFTS5CandidateBackfill(t *testing.T) {
	ctx := context.Background()
	db, svc, clk := openTestEnv(t)
	groupG := core.GroupChat(90001)

	// 写入 26 条高相关“摄影”记忆：前 25 条为不同他人的私聊记忆，第 26 条为群 G 可见记忆
	b0, _, tc0 := openBatchAndTool(t, db, groupG, clk.Now())
	for i := 1; i <= 25; i++ {
		p := core.QQPerson(int64(20000 + i))
		c := core.PrivateChat(int64(20000 + i))
		seq := seedMsg(t, db, c, p, "周末去拍风景摄影", clk.Now())
		if _, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
			BatID: b0, TcID: tc0, Audience: visibility.Audience{Chat: c, Kind: "private"},
			Op: "create", Category: "preference", EvidenceKind: "self_report",
			Title: "摄影爱好", Content: "非常喜欢风光摄影和胶片摄影",
			SourceRefs: []string{fmt.Sprintf("m%d", seq)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	gSeq := seedMsg(t, db, groupG, core.QQPerson(30001), "群里大家约摄影活动", clk.Now())
	visMem, err := svc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: b0, TcID: tc0, Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Op: "create", Category: "event", EvidenceKind: "event",
		Title: "群摄影", Content: "群里周六有外拍摄影活动",
		SourceRefs: []string{fmt.Sprintf("m%d", gSeq)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, db, svc, b0, clk.Now())

	res, err := svc.Search(ctx, memory.SearchRequest{
		Audience: visibility.Audience{Chat: groupG, Kind: "group"},
		Query:    "摄影",
		Limit:    5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Memory.MemID != visMem.MemID {
		t.Fatalf("应通过补取候选返回群可见记忆 %s，got %+v", visMem.MemID, res.Hits)
	}
}

// AC-7：回放隔离（独立库零污染 + Cutoff 时间边界）
func TestAC7_ReplayIsolationAndCutoff(t *testing.T) {
	ctx := context.Background()
	formalDB, formalSvc, clk := openTestEnv(t)
	replayDB, replaySvc, _ := openTestEnv(t)

	personA := core.QQPerson(10001)
	chatA := core.PrivateChat(10001)

	seqT1 := seedMsg(t, replayDB, chatA, personA, "今天买了新键盘", clk.Now())
	seqT2 := seedMsg(t, replayDB, chatA, personA, "明天去买新耳机", clk.Now())
	bat, _, tc := openBatchAndTool(t, replayDB, chatA, clk.Now())
	_, err := replaySvc.SaveMemory(ctx, memory.SaveMemoryRequest{
		BatID: bat, TcID: tc, Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Op: "create", Category: "event", EvidenceKind: "self_report",
		Title: "买耳机", Content: "明天去买新耳机", SourceRefs: []string{fmt.Sprintf("m%d", seqT2)},
	})
	if err != nil {
		t.Fatal(err)
	}
	publishBatch(t, replayDB, replaySvc, bat, clk.Now())

	// 正式库零变更
	cntFormal, _ := store.Count[store.Memory](ctx, formalDB, "")
	if cntFormal != 0 {
		t.Fatalf("回放库写入不得污染正式库，正式库记录数=%d", cntFormal)
	}
	// 在判断点 T1 检索 T2 产生的记忆返回为空
	res, err := replaySvc.Search(ctx, memory.SearchRequest{
		Audience: visibility.Audience{Chat: chatA, Kind: "private", Cutoff: seqT1},
		Query:    "耳机",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("在判断点 T1 不应检索到 T2 产生的记忆，got %+v", res.Hits)
	}
	// 正式服务查询也为空
	resFormal, _ := formalSvc.Search(ctx, memory.SearchRequest{
		Audience: visibility.Audience{Chat: chatA, Kind: "private"},
		Query:    "耳机",
	})
	if len(resFormal.Hits) != 0 {
		t.Fatalf("正式库不应命中回放记忆")
	}
}
