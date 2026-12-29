package sticker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/sticker"
)

type Provider struct {
	Library *sticker.Service
	Kinds   []string
}

func (p Provider) Tools() []gateway.ToolDef {
	return []gateway.ToolDef{
		{Name: "sticker_search", Description: "按情绪或关键词查收藏的通用表情包。留空查最近使用或收藏的图片。",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","maxLength":120}},"additionalProperties":false}`),
			Kinds:       p.Kinds, Enabled: p.Library.Enabled, MaxPerAttempt: 3, MaxResultTokens: 800, Handler: p.search},
		{Name: "sticker_save", Description: "仅收藏用 view_image 或内联原图看清的通用表情包，可跨群发送。严禁收藏真人照片、聊天截图或群内隐私图。含义和标签不要提来源。",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"ref":{"type":"string","description":"m1234#0、m1234 或 med_xxx"},"meaning":{"type":"string","maxLength":80},"tags":{"type":"string","description":"逗号分隔"},"ocr_text":{"type":"string","maxLength":120}},"required":["ref","meaning"],"additionalProperties":false}`),
			Kinds:       p.Kinds, Enabled: p.Library.Enabled, MaxPerAttempt: 3, MaxResultTokens: 400, Handler: p.save},
		{Name: "sticker_delete", Description: "从自己的收藏夹删除指定表情包。",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"stk_id":{"type":"string"}},"required":["stk_id"],"additionalProperties":false}`),
			Kinds:       p.Kinds, Enabled: p.Library.Enabled, MaxPerAttempt: 2, MaxResultTokens: 200, Handler: p.remove},
	}
}

func (p Provider) search(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct{ Query string }
	if !p.Library.Enabled() || len(c.Args) > 0 && json.Unmarshal(c.Args, &a) != nil || len([]rune(a.Query)) > 120 {
		return gateway.Result{}, gateway.ArgError{Msg: "收藏夹未启用或查询参数无效"}
	}
	rows, err := p.Library.Search(ctx, a.Query, 12)
	var out gateway.Result
	for _, row := range rows {
		out.Items = append(out.Items, gateway.Item{Text: fmt.Sprintf("%s | %s | 标签：%s", row.ID, row.Meaning, row.Tags), Sources: []string{row.ID}})
	}
	return out, err
}

func (p Provider) save(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		Ref, Meaning, Tags string
		OCRText            string `json:"ocr_text"`
	}
	if !p.Library.Enabled() || json.Unmarshal(c.Args, &a) != nil || strings.TrimSpace(a.Ref) == "" {
		return gateway.Result{}, gateway.ArgError{Msg: "请启用收藏夹并提供 ref 和 meaning"}
	}
	row, err := p.Library.SaveFromChat(ctx, sticker.SaveChatSpec{Chat: c.Chat, SesID: c.Ses, Ref: a.Ref, Meaning: a.Meaning, Tags: a.Tags, OCRText: a.OCRText})
	if err != nil {
		for _, known := range []error{sticker.ErrInvalid, sticker.ErrNotFound, sticker.ErrNotViewed, sticker.ErrLibraryFull} {
			if errors.Is(err, known) {
				return gateway.Result{}, gateway.ArgError{Msg: known.Error()}
			}
		}
		return gateway.Result{}, err
	}
	return gateway.Result{Reason: "STICKER_SAVED", Items: []gateway.Item{{Text: "已收藏 " + row.ID, Sources: []string{row.ID}}}}, nil
}

func (p Provider) remove(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a struct {
		ID string `json:"stk_id"`
	}
	if !p.Library.Enabled() || json.Unmarshal(c.Args, &a) != nil || !strings.HasPrefix(a.ID, "stk_") {
		return gateway.Result{}, gateway.ArgError{Msg: "请启用收藏夹并提供 stk_id"}
	}
	if err := p.Library.Delete(ctx, a.ID); err != nil {
		if errors.Is(err, sticker.ErrNotFound) {
			return gateway.Result{Reason: "STICKER_NOT_FOUND", IsError: true, Items: []gateway.Item{{Control: gateway.CtlNotFound}}}, nil
		}
		return gateway.Result{}, err
	}
	return gateway.Result{Reason: "STICKER_DELETED", Items: []gateway.Item{{Text: "已删除", Sources: []string{a.ID}}}}, nil
}
