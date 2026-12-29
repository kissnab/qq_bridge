package memory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

var (
	reGrantApprove = regexp.MustCompile(`^(同意公开|确认公开)\s+(G-\d{6})$`)
	reGrantReject  = regexp.MustCompile(`^(拒绝公开|不同意公开)\s+(G-\d{6})$`)
)

// GrantRequestInput 是 memory_grant_request 的输入参数（07 §5.2 / MR-02）。
type GrantRequestInput struct {
	AttID       string
	BatchID     string
	ConfirmChat core.ChatKey // 当前发起确认的会话
	MemID       string
	TargetScope string       // "chat" | "all"（缺省按 "chat"）
	TargetChat  core.ChatKey // target_scope == "chat" 时的目标公开会话
}

// GrantRequestResult 是待确认公开授权单的返回信息。
type GrantRequestResult struct {
	ReqID       string
	ConfirmCode string
	MemID       string
	MemTitle    string
	MemContent  string
	TargetScope string
	TargetChat  core.ChatKey
}

// RequestGrant 在原可见会话中登记一张待确认公开授权单（MR-02）。
func (s *Service) RequestGrant(ctx context.Context, in GrantRequestInput) (GrantRequestResult, error) {
	if strings.TrimSpace(in.MemID) == "" {
		return GrantRequestResult{}, errors.New("缺少 mem_id")
	}
	scope := strings.TrimSpace(in.TargetScope)
	if scope == "" {
		scope = "chat"
	}
	if scope != "chat" && scope != "all" {
		return GrantRequestResult{}, errors.New("target_scope 必须是 chat 或 all")
	}
	if scope == "chat" && in.TargetChat == "" {
		return GrantRequestResult{}, errors.New("target_scope=chat 时必须提供 target_chat")
	}
	if scope == "all" {
		in.TargetChat = ""
	}

	var out GrantRequestResult
	now := s.clock.Now()
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		mv, lks, _, ok, err := s.loadEffectiveMemoryTx(ctx, tx, in.BatchID, in.MemID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 目标记忆不存在或已删除", ErrConfirmChatForbidden)
		}

		if s.vis.IsStrictPrivate(ctx, tx, mv) {
			return fmt.Errorf("%w: VIS_STRICT_PRIVATE", ErrConfirmChatForbidden)
		}
		// MR-02 / M-C02 确认会话与全来源硬校验：
		// 1. 仅支持 private / group 记忆，且必须存在底层来源
		if mv.Visibility != "private" && mv.Visibility != "group" {
			return fmt.Errorf("%w: 该记忆类型不支持公开授权", ErrConfirmChatForbidden)
		}
		if len(lks) == 0 {
			return fmt.Errorf("%w: 记忆缺少底层来源，无法发起公开授权", ErrConfirmChatForbidden)
		}
		if mv.Provider == "" {
			return fmt.Errorf("%w: 记忆缺少提供者，无法发起公开授权", ErrConfirmChatForbidden)
		}
		// 2. 当前授权单只支持单提供者：核验全部底层来源均为同一提供者（拒绝混合提供者）
		for _, lk := range lks {
			if lk.Provider == "" || lk.Provider != mv.Provider {
				return fmt.Errorf("%w: 混合提供者的多来源记忆不支持单提供者公开授权", ErrConfirmChatForbidden)
			}
		}
		// 3. 确定确认会话类型（不赋予 maintainer/reflection 旁路特权）
		chatTyp, _, err := core.ParseChat(in.ConfirmChat)
		if err != nil {
			return fmt.Errorf("%w: 确认会话键无效", ErrConfirmChatForbidden)
		}
		confirmKind := string(chatTyp) // "private" | "group"
		if mv.Visibility == "private" {
			qq, err := core.ParsePerson(mv.Provider)
			if err != nil || in.ConfirmChat != core.PrivateChat(qq) {
				return fmt.Errorf("%w: 私聊记忆只能在与提供者的私聊中发起公开确认", ErrConfirmChatForbidden)
			}
		}
		// 4. 在返回完整正文前，按确认会话通过统一可见性引擎逐条复查所有底层来源的可见性与撤回状态
		confirmAud := visibility.Audience{
			Chat: in.ConfirmChat,
			Kind: confirmKind,
		}
		vr, err := s.vis.Check(ctx, tx, mv, lks, confirmAud)
		if err != nil {
			return err
		}
		if !vr.Allowed || vr.HideSourceChat {
			return fmt.Errorf("%w: 当前会话对部分底层来源不可见或来源已撤回（%s）", ErrConfirmChatForbidden, vr.Reason)
		}

		covered := make([]string, 0, len(lks))
		for _, lk := range lks {
			covered = append(covered, lk.SourceRef)
		}
		code, err := generateConfirmCode(ctx, tx)
		if err != nil {
			return err
		}
		reqID := core.NewID("greq")
		row := store.GrantRequest{
			ReqID:          reqID,
			ConfirmCode:    code,
			ConfirmChat:    in.ConfirmChat,
			Provider:       mv.Provider,
			MemID:          mv.MemID,
			MemVerID:       mv.VerID,
			CoveredSources: covered,
			TargetScope:    scope,
			TargetChat:     in.TargetChat,
			ConfirmAttID:   in.AttID,
			ConfirmMsgSeq:  0,
			State:          "pending",
			ExpiresAt:      now.Add(s.cfg.GrantRequestTTL),
			CreatedAt:      now,
		}
		if err := store.Insert(ctx, tx, &row); err != nil {
			return err
		}
		_ = tx.InsertDecision(ctx, store.Decision{
			At: now, Module: "07", SubjectType: "grant_request", SubjectID: reqID,
			Outcome: "requested", Reason: "GRANT_REQUESTED",
			Detail: map[string]any{"mem_id": mv.MemID, "target_scope": scope, "target_chat": string(in.TargetChat)},
		})
		out = GrantRequestResult{
			ReqID:       reqID,
			ConfirmCode: code,
			MemID:       mv.MemID,
			MemTitle:    mv.Title,
			MemContent:  mv.Content,
			TargetScope: scope,
			TargetChat:  in.TargetChat,
		}
		return nil
	})
	return out, err
}

// BindConfirmMessageSeqTx 在她的回复回声入库关联到 outbox 时，按包含匹配确认码的具体已发送问句逐单绑定 confirm_msg_seq（07 §5.2 / M-C01）。
func BindConfirmMessageSeqTx(ctx context.Context, tx *store.Tx, attID string, chat core.ChatKey, msgSeq int64, msgText string) error {
	if attID == "" || msgSeq <= 0 || strings.TrimSpace(msgText) == "" {
		return nil
	}
	reqs, err := store.List[store.GrantRequest](ctx, tx, "created_at ASC", 0,
		"confirm_att_id = ? AND confirm_chat = ? AND state = ? AND confirm_msg_seq = 0",
		attID, string(chat), "pending")
	if err != nil {
		return err
	}
	for _, req := range reqs {
		if req.ConfirmCode == "" || !strings.Contains(msgText, req.ConfirmCode) {
			continue
		}
		if _, err := store.Update[store.GrantRequest](ctx, tx,
			map[string]any{"confirm_msg_seq": msgSeq},
			"req_id = ? AND state = ? AND confirm_msg_seq = 0",
			req.ReqID, "pending"); err != nil {
			return err
		}
	}
	return nil
}

// GrantConfirmInput 是 memory_grant_confirm 的输入参数（07 §5.2 / MR-02）。
type GrantConfirmInput struct {
	AttID               string
	Chat                core.ChatKey
	ReqID               string
	EvidenceRef         string  // 如 "m1902"
	AllowedEvidenceSeqs []int64 // 本次尝试可见的新消息集合（由网关传入，限制证据必须来自本次新消息）
}

// GrantConfirmResult 是核销结果。
type GrantConfirmResult struct {
	GrantID          string
	MemID            string
	Cancelled        bool
	AlreadyConfirmed bool
}

// ConfirmGrant 执行程序侧明确同意指令硬校验与单事务原子核销（MR-02）。
func (s *Service) ConfirmGrant(ctx context.Context, in GrantConfirmInput) (GrantConfirmResult, error) {
	if strings.TrimSpace(in.ReqID) == "" {
		return GrantConfirmResult{}, errors.New("缺少 req_id")
	}
	evSeq, err := parseMsgRef(in.EvidenceRef)
	if err != nil {
		return GrantConfirmResult{}, fmt.Errorf("%w: evidence_ref 无效", ErrGrantInvalidEvidence)
	}

	var out GrantConfirmResult
	now := s.clock.Now()
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		req, ok, err := store.Get[store.GrantRequest](ctx, tx, "req_id = ?", in.ReqID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 确认单不存在", ErrGrantNotConfirmed)
		}
		if req.ConfirmChat != in.Chat {
			return fmt.Errorf("%w: 只能在原确认会话核销", ErrConfirmChatForbidden)
		}
		v, found, err := store.Get[store.MemoryVersion](ctx, tx, "mem_id=? AND ver_id=?", req.MemID, req.MemVerID)
		if err != nil {
			return err
		}
		if !found || s.vis.IsStrictPrivate(ctx, tx, visibility.MemoryViewFromVersion(v)) {
			return fmt.Errorf("%w: 版本不存在或 VIS_STRICT_PRIVATE", ErrConfirmChatForbidden)
		}
		// 幂等处理：若已核销过，直接返回已生效而不重复写入 grants
		if req.State == "confirmed" {
			existing, ok, err := store.Get[store.Grant](ctx, tx, "req_id = ?", req.ReqID)
			if err != nil {
				return err
			}
			gid := ""
			if ok {
				gid = existing.GrantID
			}
			out = GrantConfirmResult{GrantID: gid, MemID: req.MemID, AlreadyConfirmed: true}
			return nil
		}
		if req.State != "pending" {
			return fmt.Errorf("%w: 确认单状态为 %s，无法核销", ErrGrantNotConfirmed, req.State)
		}
		if now.After(req.ExpiresAt) {
			_, _ = store.Update[store.GrantRequest](ctx, tx, map[string]any{"state": "expired"}, "req_id = ? AND state = ?", req.ReqID, "pending")
			return fmt.Errorf("%w: 确认单已过期", ErrGrantNotConfirmed)
		}
		if req.ConfirmMsgSeq <= 0 {
			return fmt.Errorf("%w: 确认问句尚未发出入库", ErrGrantNotConfirmed)
		}

		// M-C01：核销证据必须属于网关传入的本次可见新消息集合，拒绝复用历史消息
		if !slices.Contains(in.AllowedEvidenceSeqs, evSeq) {
			_ = tx.InsertDecision(ctx, store.Decision{
				At: now, Module: "07", SubjectType: "grant_request", SubjectID: req.ReqID,
				Outcome: "rejected", Reason: "GRANT_INVALID_EVIDENCE",
				Detail: map[string]any{"evidence_seq": evSeq, "not_in_visible_new_msgs": true},
			})
			return fmt.Errorf("%w: 证据消息不属于本次可见的新消息", ErrGrantInvalidEvidence)
		}
		// 校验证据消息：必须属于 confirm_chat、未撤回、由 provider 本人发出、且在确认问句之后
		m, ok, err := store.Get[store.Message](ctx, tx, "msg_seq = ?", evSeq)
		if err != nil {
			return err
		}
		if !ok || m.Kind != core.KindChat || m.Chat != req.ConfirmChat || !m.RecalledAt.IsZero() || m.Sender != req.Provider || m.Seq <= req.ConfirmMsgSeq {
			_ = tx.InsertDecision(ctx, store.Decision{
				At: now, Module: "07", SubjectType: "grant_request", SubjectID: req.ReqID,
				Outcome: "rejected", Reason: "GRANT_INVALID_EVIDENCE",
				Detail: map[string]any{"evidence_seq": evSeq},
			})
			return fmt.Errorf("%w: 证据消息不符合要求或非提供者本人", ErrGrantInvalidEvidence)
		}

		// MR-02 明确同意/拒绝指令硬解析（绝不凭自然语言猜测）
		text := strings.TrimSpace(m.Text)
		if match := reGrantReject.FindStringSubmatch(text); len(match) == 3 && match[2] == req.ConfirmCode {
			n, err := store.Update[store.GrantRequest](ctx, tx,
				map[string]any{"state": "cancelled"},
				"req_id = ? AND state = ?", req.ReqID, "pending")
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: 确认单状态已变更", ErrGrantNotConfirmed)
			}
			_ = tx.InsertDecision(ctx, store.Decision{
				At: now, Module: "07", SubjectType: "grant_request", SubjectID: req.ReqID,
				Outcome: "cancelled", Reason: "GRANT_CANCELLED",
				Detail: map[string]any{"evidence_seq": evSeq},
			})
			out = GrantConfirmResult{MemID: req.MemID, Cancelled: true}
			return nil
		}

		match := reGrantApprove.FindStringSubmatch(text)
		if len(match) != 3 || match[2] != req.ConfirmCode {
			return fmt.Errorf("%w: 未收到匹配的明确同意指令（需为“同意公开 %s”）", ErrGrantNotConfirmed, req.ConfirmCode)
		}

		// 单事务原子核销并写入唯一 grants(action='allow')
		n, err := store.Update[store.GrantRequest](ctx, tx,
			map[string]any{"state": "confirmed"},
			"req_id = ? AND state = ? AND expires_at >= ?", req.ReqID, "pending", store.Ms(now))
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%w: 确认单已核销或已过期", ErrGrantNotConfirmed)
		}
		sum := sha256.Sum256([]byte(m.Text))
		gid := core.NewID("grt")
		g := store.Grant{
			GrantID:          gid,
			ReqID:            req.ReqID,
			MemID:            req.MemID,
			MemVerID:         req.MemVerID,
			CoveredSources:   nonNilStrings(req.CoveredSources),
			Provider:         req.Provider,
			Action:           "allow",
			TargetScope:      req.TargetScope,
			TargetChat:       req.TargetChat,
			EvidenceSeq:      m.Seq,
			EvidenceChat:     m.Chat,
			EvidenceTextHash: hex.EncodeToString(sum[:]),
			CreatedAt:        now,
			AttID:            in.AttID,
		}
		if err := store.Insert(ctx, tx, &g); err != nil {
			return err
		}
		_ = tx.InsertDecision(ctx, store.Decision{
			At: now, Module: "07", SubjectType: "grant", SubjectID: gid,
			Outcome: "confirmed", Reason: "GRANT_CONFIRMED",
			Detail: map[string]any{"req_id": req.ReqID, "mem_id": req.MemID, "target_scope": req.TargetScope, "target_chat": string(req.TargetChat)},
		})
		out = GrantConfirmResult{GrantID: gid, MemID: req.MemID}
		return nil
	})
	return out, err
}

// GrantRevokeInput 是 memory_grant_revoke 的输入参数（07 §5.2）。
type GrantRevokeInput struct {
	AttID               string
	Chat                core.ChatKey
	MemID               string
	TargetScope         string       // "chat" | "all"（默认 "all"）
	TargetChat          core.ChatKey // target_scope == "chat" 时
	EvidenceRef         string
	AllowedEvidenceSeqs []int64 // 本次尝试可见的新消息集合（由网关传入，限制撤回证据必须来自本次新消息）
}

// GrantRevokeResult 是撤回授权结果。
type GrantRevokeResult struct {
	GrantID string
	MemID   string
}

// RevokeGrant 凭提供者当次消息直接写入 grants(action='revoke') 即时生效（收紧权限无需预先登记确认单）。
func (s *Service) RevokeGrant(ctx context.Context, in GrantRevokeInput) (GrantRevokeResult, error) {
	if strings.TrimSpace(in.MemID) == "" {
		return GrantRevokeResult{}, errors.New("缺少 mem_id")
	}
	scope := strings.TrimSpace(in.TargetScope)
	if scope == "" {
		scope = "all"
	}
	if scope != "chat" && scope != "all" {
		return GrantRevokeResult{}, errors.New("target_scope 必须是 chat 或 all")
	}
	if scope == "chat" && in.TargetChat == "" {
		in.TargetChat = in.Chat
	}
	if scope == "all" {
		in.TargetChat = ""
	}
	evSeq, err := parseMsgRef(in.EvidenceRef)
	if err != nil {
		return GrantRevokeResult{}, fmt.Errorf("%w: evidence_ref 无效", ErrGrantInvalidEvidence)
	}

	var out GrantRevokeResult
	now := s.clock.Now()
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		mv, _, _, ok, err := s.loadEffectiveMemoryTx(ctx, tx, "", in.MemID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: 目标记忆不存在", ErrGrantInvalidEvidence)
		}
		if !slices.Contains(in.AllowedEvidenceSeqs, evSeq) {
			_ = tx.InsertDecision(ctx, store.Decision{
				At: now, Module: "07", SubjectType: "memory", SubjectID: mv.MemID,
				Outcome: "revoke_rejected", Reason: "GRANT_INVALID_EVIDENCE",
				Detail: map[string]any{"evidence_seq": evSeq, "not_in_visible_new_msgs": true},
			})
			return fmt.Errorf("%w: 证据消息不属于本次可见的新消息", ErrGrantInvalidEvidence)
		}
		m, ok, err := store.Get[store.Message](ctx, tx, "msg_seq = ?", evSeq)
		if err != nil {
			return err
		}
		if !ok || m.Kind != core.KindChat || m.Chat != in.Chat || !m.RecalledAt.IsZero() || m.Sender != mv.Provider {
			_ = tx.InsertDecision(ctx, store.Decision{
				At: now, Module: "07", SubjectType: "memory", SubjectID: mv.MemID,
				Outcome: "revoke_rejected", Reason: "GRANT_INVALID_EVIDENCE",
				Detail: map[string]any{"evidence_seq": evSeq},
			})
			return fmt.Errorf("%w: 证据消息无效或非记忆提供者本人", ErrGrantInvalidEvidence)
		}
		sum := sha256.Sum256([]byte(m.Text))
		gid := core.NewID("grt")
		g := store.Grant{
			GrantID:          gid,
			ReqID:            "",
			MemID:            mv.MemID,
			MemVerID:         mv.VerID,
			CoveredSources:   []string{},
			Provider:         mv.Provider,
			Action:           "revoke",
			TargetScope:      scope,
			TargetChat:       in.TargetChat,
			EvidenceSeq:      m.Seq,
			EvidenceChat:     m.Chat,
			EvidenceTextHash: hex.EncodeToString(sum[:]),
			CreatedAt:        now,
			AttID:            in.AttID,
		}
		if err := store.Insert(ctx, tx, &g); err != nil {
			return err
		}
		_ = tx.InsertDecision(ctx, store.Decision{
			At: now, Module: "07", SubjectType: "grant", SubjectID: gid,
			Outcome: "revoked", Reason: "GRANT_REVOKED",
			Detail: map[string]any{"mem_id": mv.MemID, "target_scope": scope, "target_chat": string(in.TargetChat)},
		})
		out = GrantRevokeResult{GrantID: gid, MemID: mv.MemID}
		return nil
	})
	return out, err
}

func generateConfirmCode(ctx context.Context, tx *store.Tx) (string, error) {
	for range 8 {
		n, err := rand.Int(rand.Reader, big.NewInt(1000000))
		if err != nil {
			return "", err
		}
		code := fmt.Sprintf("G-%06d", n.Int64())
		cnt, err := store.Count[store.GrantRequest](ctx, tx, "confirm_code = ?", code)
		if err != nil {
			return "", err
		}
		if cnt == 0 {
			return code, nil
		}
	}
	return "", errors.New("生成确认码冲突，请重试")
}
