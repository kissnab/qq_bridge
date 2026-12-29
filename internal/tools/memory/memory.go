// Package memory 提供 07-记忆与向量的 6 个 MCP 工具：
// memory_search、memory_save、memory_grant_request、memory_grant_confirm、memory_grant_revoke、note_save（07 §5.2）。
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	mem "github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Provider 提供记忆与公开授权工具组。
type Provider struct {
	Svc   *mem.Service
	Kinds []string // 允许的唤醒类型
}

// Tools 实现 gateway.Provider（07 §5.2）。
func (p Provider) Tools() []gateway.ToolDef {
	return []gateway.ToolDef{
		{
			Name:            "memory_search",
			ForKind: func(t *gateway.ToolDef, k string) {
				if k == "reflection_main" {
					t.MaxPerAttempt = 12
					return
				}
				if k != "reflection_self" {
					return
				}
				var schema map[string]any
				_ = json.Unmarshal(t.InputSchema, &schema)
				delete(schema["properties"].(map[string]any), "include_private_for_relay")
				t.InputSchema, _ = json.Marshal(schema)
				t.Description = "只读检索全局公开长期记忆（若当前无公开候选，不要反复检索）。"
				t.MaxPerAttempt = 1
			},
			Description:     "检索关于人、事、偏好与经历的长期记忆。返回已经过隐私可见性过滤的记忆条目。",
			InputSchema:     json.RawMessage(schemaSearch),
			Kinds: append(append([]string{}, p.Kinds...), "reflection_main", "reflection_self", "free_time"),
			Timeout: 10 * time.Second, MaxPerAttempt: 5, MaxResultTokens: 2000,
			Handler:         p.runSearch,
		},
		{
			Name:            "memory_save",
			ForKind: func(t *gateway.ToolDef, k string) {
				if k == "reflection_main" {
					t.MaxPerAttempt = 20
				}
			},
			Description:     "新增、更新或删除一条长期记忆。create 必须至少绑定一条当前会话可见的 source_refs（如 m1234）。",
			InputSchema:     json.RawMessage(schemaSave),
			Kinds: append(append([]string{}, p.Kinds...), "reflection_main"),
			Timeout: 10 * time.Second, MaxPerAttempt: 5,
			MaxResultTokens: 600,
			Handler:         p.runSave,
		},
		{
			Name:            "memory_grant_request",
			Description:     "在目标记忆已对提供者可见的原会话中登记公开授权待确认单，返回 6 位确认码（G-XXXXXX）；私聊记忆只能在与提供者的私聊中发起。",
			InputSchema:     json.RawMessage(schemaGrantReq),
			Kinds:           p.Kinds,
			Timeout:         10 * time.Second,
			MaxPerAttempt:   3,
			MaxResultTokens: 600,
			Handler:         p.runGrantRequest,
		},
		{
			Name:            "memory_grant_confirm",
			Description:     "在原确认会话中，凭提供者发出的明确同意指令（同意公开 G-XXXXXX）核销待确认单并写入公开授权。",
			InputSchema:     json.RawMessage(schemaGrantConfirm),
			Kinds:           p.Kinds,
			Timeout:         10 * time.Second,
			MaxPerAttempt:   3,
			MaxResultTokens: 600,
			Handler:         p.runGrantConfirm,
		},
		{
			Name:            "memory_grant_revoke",
			Description:     "凭记忆提供者本人当次明确表态的消息，立即撤回该记忆的公开授权。",
			InputSchema:     json.RawMessage(schemaGrantRevoke),
			Kinds:           p.Kinds,
			Timeout:         10 * time.Second,
			MaxPerAttempt:   3,
			MaxResultTokens: 600,
			Handler:         p.runGrantRevoke,
		},
		{
			Name:            "note_save",
			Description:     "随手记下一条自己的想法便签（不超过 400 字），供每晚复盘整理。",
			InputSchema:     json.RawMessage(schemaNoteSave),
			Kinds:           append(append([]string{}, p.Kinds...), "free_time"),
			Timeout:         10 * time.Second,
			MaxPerAttempt:   3,
			MaxResultTokens: 400,
			Handler:         p.runNoteSave,
		},
	}
}

const schemaSearch = `{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "搜索关键词或短语"},
    "subjects": {"type": "array", "items": {"type": "string"}, "description": "可选：按涉及者人员键过滤，如 qq:123456"},
    "categories": {"type": "array", "items": {"type": "string"}, "description": "可选：fact|preference|event|impression|relationship|habit"},
    "limit": {"type": "integer", "minimum": 1, "maximum": 10, "description": "最多返回条数，默认 5"},
    "include_private_for_relay": {"type": "boolean", "description": "仅维护者私聊或复盘时生效：是否包含他人私聊记忆供判断是否转述"}
  },
  "required": ["query"],
  "additionalProperties": false
}`

const schemaSave = `{
  "type": "object",
  "properties": {
    "op": {"type": "string", "enum": ["create", "update", "delete"]},
    "mem_id": {"type": "string", "description": "update/delete 时必填"},
    "tier": {"type": "string", "enum": ["permanent", "temporary", "archive"], "description": "新建默认 permanent，更新省略则保留原时效"},
    "ttl_days": {"type": "integer", "minimum": 1, "maximum": 365, "description": "temporary 有效天数，默认 14 天"},
    "disclosure_level": {"type": "string", "enum": ["chat_local", "strict_private"], "description": "可选：若涉及真实身份、住址、联系方式、财务、健康、情感秘密、背后评价他人或对方要求保密，请标为 strict_private 以硬锁在原会话"},
    "merge_from": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {"mem_id": {"type": "string"}, "ver_id": {"type": "string"}},
        "required": ["mem_id", "ver_id"]
      },
      "description": "仅复盘可用：合并多条旧记忆"
    },
    "category": {"type": "string", "enum": ["fact", "preference", "event", "impression", "relationship", "habit"], "description": "create/update 必填：记忆类别"},
    "evidence_kind": {"type": "string", "enum": ["self_report", "third_party", "impression", "event", "playful"], "description": "create/update 必填：证据来源类型"},
    "subjects": {"type": "array", "items": {"type": "string"}},
    "title": {"type": "string", "description": "简短标题（不超过 60 字）"},
    "content": {"type": "string", "description": "create/update 必填：记忆正文（不超过 500 字）"},
    "tags": {"type": "array", "items": {"type": "string"}},
    "confidence": {"type": "number", "minimum": 0, "maximum": 1},
    "source_refs": {"type": "array", "items": {"type": "string"}, "description": "单条来源消息编号数组，如 [\"m1234\"]（禁止传 m100..m150 范围；无确切单条编号请先用 history_search 查证或跳过）"}
  },
  "required": ["op"],
  "additionalProperties": false
}`

const schemaGrantReq = `{
  "type": "object",
  "properties": {
    "mem_id": {"type": "string", "description": "要申请公开授权的记忆 ID"},
    "target_scope": {"type": "string", "enum": ["chat", "all"], "description": "公开范围，默认 chat"},
    "target_chat": {"type": "string", "description": "target_scope=chat 时的目标会话键，如 qq:g:966605967"}
  },
  "required": ["mem_id"],
  "additionalProperties": false
}`

const schemaGrantConfirm = `{
  "type": "object",
  "properties": {
    "req_id": {"type": "string", "description": "待确认单 ID（greq_*）"},
    "evidence_ref": {"type": "string", "description": "提供者明确回复的消息编号，如 m1902"}
  },
  "required": ["req_id", "evidence_ref"],
  "additionalProperties": false
}`

const schemaGrantRevoke = `{
  "type": "object",
  "properties": {
    "mem_id": {"type": "string", "description": "记忆 ID"},
    "target_scope": {"type": "string", "enum": ["chat", "all"], "description": "撤回范围，默认 all"},
    "target_chat": {"type": "string", "description": "target_scope=chat 时的目标会话键"},
    "evidence_ref": {"type": "string", "description": "提供者表态撤回的消息编号，如 m1905"}
  },
  "required": ["mem_id", "evidence_ref"],
  "additionalProperties": false
}`

const schemaNoteSave = `{
  "type": "object",
  "properties": {
    "content": {"type": "string", "description": "想法便签正文（不超过 400 字）"}
  },
  "required": ["content"],
  "additionalProperties": false
}`

func (p Provider) runSearch(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		Query                  string   `json:"query"`
		Subjects               []string `json:"subjects"`
		Categories             []string `json:"categories"`
		Limit                  int      `json:"limit"`
		IncludePrivateForRelay bool     `json:"include_private_for_relay"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	if strings.TrimSpace(a.Query) == "" {
		return gateway.Result{}, gateway.ArgError{Msg: "query 不能为空"}
	}
	aud := c.Audience
	if aud.Chat == "" {
		aud.Chat = c.Chat
	}
	if aud.SessionID == "" {
		aud.SessionID = c.Ses
	}
	if aud.Kind == "" {
		if typ, _, err := core.ParseChat(c.Chat); err == nil {
			aud.Kind = string(typ)
		}
	}
	if c.Kind == "reflection_self" {
		if a.IncludePrivateForRelay || aud.Kind != "self" {
			return gateway.Result{}, gateway.ArgError{Msg: "仅可读取公开记忆"}
		}
		if len(aud.PublicVersions) == 0 {
			return gateway.Result{
				Items: []gateway.Item{{Text: "当前公开记忆候选为空，没有可检索的公开记忆，请不要继续检索，直接结束即可。"}},
				Meta:  map[string]any{"hits": 0, "public_empty": true},
			}, nil
		}
		c.BatID = ""
	}
	if a.IncludePrivateForRelay && (aud.Kind == "maintainer" || aud.Kind == "reflection") {
		aud.IncludePrivateForRelay = true
	}
	res, err := p.Svc.Search(ctx, mem.SearchRequest{
		AttID:      c.Att,
		TcID:       c.ID,
		BatchID:    c.BatID,
		Audience:   aud,
		Query:      a.Query,
		Subjects:   a.Subjects,
		Categories: a.Categories,
		Limit:      a.Limit,
	})
	if err != nil {
		return gateway.Result{}, err
	}
	out := gateway.Result{Meta: map[string]any{"returned": len(res.Hits), "more": res.More}}
	if len(res.Hits) == 0 {
		out.Items = []gateway.Item{{Control: gateway.CtlNotFound}}
		return out, nil
	}
	for _, h := range res.Hits {
		out.Items = append(out.Items, searchItem(h))
	}
	if res.More {
		out.Items = append(out.Items, gateway.Item{Control: gateway.CtlMore})
	}
	return out, nil
}

func searchItem(h mem.SearchHit) gateway.Item {
	var line strings.Builder
	fmt.Fprintf(&line, "[%s] (%s/%s)", h.Memory.MemID, h.Memory.Category, h.Memory.EvidenceKind)
	tier := h.EffectiveTier
	if tier == "" {
		tier = mem.EffectiveTier(h.Memory.Tier, h.Memory.ExpiresAt, time.Now())
	}
	switch tier {
	case mem.TierArchive:
		line.WriteString(" [已归档]")
	case mem.TierTemporary:
		if h.Memory.ExpiresAt > 0 {
			fmt.Fprintf(&line, " [阶段性，至 %s]", time.UnixMilli(h.Memory.ExpiresAt).In(time.Local).Format("2006-01-02"))
		}
	}
	sources := h.Sources
	if h.HideSourceChat {
		line.WriteString(" " + h.DisclosedContent + " 来源=跨会话共同记忆(已脱敏)")
		sources = []string{"mem:" + h.Memory.MemID}
	} else {
		if h.Memory.Title != "" {
			fmt.Fprintf(&line, " %s：", h.Memory.Title)
		} else {
			line.WriteString(" ")
		}
		line.WriteString(h.Memory.Content)
		if h.Memory.EvidenceKind == "playful" {
			line.WriteString("（玩笑/设定）")
		}
		if h.Annotation != "" {
			fmt.Fprintf(&line, " [%s]", h.Annotation)
		}
	}
	return gateway.Item{
		Text:    line.String(),
		Sources: sources,
		Memory: &gateway.DeliveredMemory{
			FullContent:        !h.HideSourceChat,
			MemID:              h.Memory.MemID,
			VerID:              h.Memory.VerID,
			IsPrivateInjection: h.IsPrivateInjection,
		},
	}
}

func (p Provider) runSave(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	if !c.CanWriteBatch {
		return gateway.Result{
			Items:   []gateway.Item{{Control: gateway.CtlWriteNotAllowed}},
			IsError: true,
			Reason:  "TOOL_WRITE_FENCED",
		}, nil
	}
	var a struct {
		Op                 string            `json:"op"`
		MemID              string            `json:"mem_id"`
		Tier               string            `json:"tier"`
		TTLDays            int               `json:"ttl_days"`
		DisclosureLevel    string            `json:"disclosure_level"`
		ApprovedByProvider json.RawMessage   `json:"approved_by_provider"`
		SharedContent      json.RawMessage   `json:"shared_content"`
		MergeFrom          []store.MergedRef `json:"merge_from"`
		Category           string            `json:"category"`
		EvidenceKind       string            `json:"evidence_kind"`
		Subjects           []string          `json:"subjects"`
		Title              string            `json:"title"`
		Content            string            `json:"content"`
		Tags               []string          `json:"tags"`
		Confidence         float64           `json:"confidence"`
		SourceRefs         []string          `json:"source_refs"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	aud := c.Audience
	if aud.Chat == "" {
		aud.Chat = c.Chat
	}
	if a.ApprovedByProvider != nil || a.SharedContent != nil {
		return gateway.Result{}, gateway.ArgError{Msg: "memory_save 不允许设置跨群文案或提供者确认"}
	}
	res, err := p.Svc.SaveMemory(ctx, mem.SaveMemoryRequest{
		BatID:           c.BatID,
		TcID:            c.ID,
		Audience:        aud,
		Fence:           c.WriteFence,
		Op:              a.Op,
		MemID:           a.MemID,
		MergeFrom:       a.MergeFrom,
		Tier:            a.Tier,
		TTLDays:         a.TTLDays,
		DisclosureLevel: a.DisclosureLevel,
		Category:        a.Category,
		EvidenceKind:    a.EvidenceKind,
		Subjects:        a.Subjects,
		Title:           a.Title,
		Content:         a.Content,
		Tags:            a.Tags,
		Confidence:      a.Confidence,
		SourceRefs:      a.SourceRefs,
	})
	if err != nil {
		switch {
		case errors.Is(err, mem.ErrWriteFenced):
			return gateway.Result{
				Items:   []gateway.Item{{Control: gateway.CtlWriteNotAllowed}},
				IsError: true,
				Reason:  "TOOL_WRITE_FENCED",
			}, nil
		case errors.Is(err, mem.ErrTargetForbidden):
			return gateway.Result{
				Items:   []gateway.Item{{Control: gateway.CtlMemTargetForbidden}},
				IsError: true,
				Reason:  "MEM_TARGET_FORBIDDEN",
			}, nil
		default:
			return gateway.Result{}, gateway.ArgError{Msg: err.Error()}
		}
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text:    fmt.Sprintf("已暂存记忆变更：%s（%s，版本 %s），本轮结束后生效。", res.MemID, res.Op, res.VerID),
			Sources: []string{"mem:" + res.MemID},
		}},
		Meta: map[string]any{"mem_id": res.MemID, "ver_id": res.VerID, "op": res.Op},
	}, nil
}

func (p Provider) runGrantRequest(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		MemID       string `json:"mem_id"`
		TargetScope string `json:"target_scope"`
		TargetChat  string `json:"target_chat"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	res, err := p.Svc.RequestGrant(ctx, mem.GrantRequestInput{
		AttID:       c.Att,
		BatchID:     c.BatID,
		ConfirmChat: c.Chat,
		MemID:       a.MemID,
		TargetScope: a.TargetScope,
		TargetChat:  core.ChatKey(strings.TrimSpace(a.TargetChat)),
	})
	if err != nil {
		if errors.Is(err, mem.ErrConfirmChatForbidden) {
			return gateway.Result{
				Items:   []gateway.Item{{Control: gateway.CtlGrantChatForbidden}},
				IsError: true,
				Reason:  "GRANT_CONFIRM_CHAT_FORBIDDEN",
			}, nil
		}
		return gateway.Result{}, gateway.ArgError{Msg: err.Error()}
	}
	scopeDesc := "所有会话"
	if res.TargetScope == "chat" {
		scopeDesc = string(res.TargetChat)
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text: fmt.Sprintf("已登记待确认单 %s（确认码：%s）。请在本会话向提供者明确复述该记忆（%s：%s）与公开范围（%s），并请对方回复“同意公开 %s”确认。",
				res.ReqID, res.ConfirmCode, res.MemTitle, res.MemContent, scopeDesc, res.ConfirmCode),
			Sources: []string{"mem:" + res.MemID},
		}},
		Meta: map[string]any{"req_id": res.ReqID, "confirm_code": res.ConfirmCode, "mem_id": res.MemID},
	}, nil
}

func (p Provider) runGrantConfirm(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		ReqID       string `json:"req_id"`
		EvidenceRef string `json:"evidence_ref"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	res, err := p.Svc.ConfirmGrant(ctx, mem.GrantConfirmInput{
		AttID:               c.Att,
		Chat:                c.Chat,
		ReqID:               a.ReqID,
		EvidenceRef:         a.EvidenceRef,
		AllowedEvidenceSeqs: c.Audience.VisibleNewMsgSeqs,
	})
	if err != nil {
		switch {
		case errors.Is(err, mem.ErrConfirmChatForbidden):
			return gateway.Result{Items: []gateway.Item{{Control: gateway.CtlGrantChatForbidden}}, IsError: true, Reason: "GRANT_CONFIRM_CHAT_FORBIDDEN"}, nil
		case errors.Is(err, mem.ErrGrantInvalidEvidence):
			return gateway.Result{Items: []gateway.Item{{Control: gateway.CtlGrantInvalidEvidence}}, IsError: true, Reason: "GRANT_INVALID_EVIDENCE"}, nil
		case errors.Is(err, mem.ErrGrantNotConfirmed):
			return gateway.Result{Items: []gateway.Item{{Control: gateway.CtlGrantNotConfirmed}}, IsError: true, Reason: "GRANT_NOT_CONFIRMED"}, nil
		default:
			return gateway.Result{}, gateway.ArgError{Msg: err.Error()}
		}
	}
	if res.Cancelled {
		return gateway.Result{
			Items:  []gateway.Item{{Control: gateway.CtlGrantCancelled}},
			Reason: "GRANT_CANCELLED",
			Meta:   map[string]any{"mem_id": res.MemID, "cancelled": true},
		}, nil
	}
	if res.AlreadyConfirmed {
		return gateway.Result{
			Items: []gateway.Item{{Control: gateway.CtlGrantAlreadyConfirmed}},
			Meta:  map[string]any{"grant_id": res.GrantID, "mem_id": res.MemID, "already_confirmed": true},
		}, nil
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text:    fmt.Sprintf("公开授权已生效（%s），记忆 %s 现可在授权范围内使用。", res.GrantID, res.MemID),
			Sources: []string{"mem:" + res.MemID},
		}},
		Reason: "GRANT_CONFIRMED",
		Meta:   map[string]any{"grant_id": res.GrantID, "mem_id": res.MemID},
	}, nil
}

func (p Provider) runGrantRevoke(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		MemID       string `json:"mem_id"`
		TargetScope string `json:"target_scope"`
		TargetChat  string `json:"target_chat"`
		EvidenceRef string `json:"evidence_ref"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	res, err := p.Svc.RevokeGrant(ctx, mem.GrantRevokeInput{
		AttID:               c.Att,
		Chat:                c.Chat,
		MemID:               a.MemID,
		TargetScope:         a.TargetScope,
		TargetChat:          core.ChatKey(strings.TrimSpace(a.TargetChat)),
		EvidenceRef:         a.EvidenceRef,
		AllowedEvidenceSeqs: c.Audience.VisibleNewMsgSeqs,
	})
	if err != nil {
		if errors.Is(err, mem.ErrGrantInvalidEvidence) {
			return gateway.Result{Items: []gateway.Item{{Control: gateway.CtlGrantInvalidEvidence}}, IsError: true, Reason: "GRANT_INVALID_EVIDENCE"}, nil
		}
		return gateway.Result{}, gateway.ArgError{Msg: err.Error()}
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text:    fmt.Sprintf("已撤回记忆 %s 的公开授权（%s），立即生效。", res.MemID, res.GrantID),
			Sources: []string{"mem:" + res.MemID},
		}},
		Reason: "GRANT_REVOKED",
		Meta:   map[string]any{"grant_id": res.GrantID, "mem_id": res.MemID},
	}, nil
}

func (p Provider) runNoteSave(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	if !c.CanWriteBatch {
		return gateway.Result{
			Items:   []gateway.Item{{Control: gateway.CtlWriteNotAllowed}},
			IsError: true,
			Reason:  "TOOL_WRITE_FENCED",
		}, nil
	}
	var a struct {
		Content string `json:"content"`
	}
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	res, err := p.Svc.SaveNote(ctx, mem.SaveNoteRequest{
		BatID:      c.BatID,
		TcID:       c.ID,
		SourceChat: c.Chat,
		Content:    a.Content,
		Fence:      c.WriteFence,
	})
	if err != nil {
		if errors.Is(err, mem.ErrWriteFenced) {
			return gateway.Result{Items: []gateway.Item{{Control: gateway.CtlWriteNotAllowed}}, IsError: true, Reason: "TOOL_WRITE_FENCED"}, nil
		}
		return gateway.Result{}, gateway.ArgError{Msg: err.Error()}
	}
	return gateway.Result{
		Items: []gateway.Item{{
			Text:    fmt.Sprintf("已记下这条想法便签（%s），本轮结束后生效。", res.NoteID),
			Sources: []string{"note:" + res.NoteID},
		}},
		Meta: map[string]any{"note_id": res.NoteID, "ver_id": res.VerID},
	}, nil
}
