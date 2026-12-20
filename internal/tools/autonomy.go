package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kissnab/claude_bridge/internal/autonomy"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
)

type Autonomy struct { Service *autonomy.Service }

func (p Autonomy) Tools() []gateway.ToolDef {
	if p.Service == nil || !p.Service.Enabled() {
		return nil
	}
	return []gateway.ToolDef{
		{Name: "attention_set", Description: "调整本群查看间隔，无需重复设置。备注仅供内部使用。",
			Kinds: []string{"chat_mention", "chat_follow_up", "chat_check", "chat_plan", "reflection_main", "free_time"},
			MaxPerAttempt: 1, Timeout: 10*time.Second, MaxResultTokens: 100,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"interval_minutes":{"type":"integer"},"note":{"type":"string"}},"required":["interval_minutes"],"additionalProperties":false}`),
			ForKind: func(t *gateway.ToolDef, k string) {
				if autonomy.Internal(k) {
					t.MaxPerAttempt = 0
					t.Description = "调整指定活跃群的查看间隔。"
					t.InputSchema = json.RawMessage(`{"type":"object","properties":{"target_chat":{"type":"string"},"interval_minutes":{"type":"integer"},"note":{"type":"string"}},"required":["target_chat","interval_minutes"],"additionalProperties":false}`)
				}
			}, Handler: p.set},
		{Name: "attention_list", Description: "列出活跃群的查看间隔和内部备注。", Kinds: []string{"reflection_main","free_time"},
			Timeout: 10*time.Second, MaxResultTokens: 3000, Handler: p.list,
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
	}
}

func denied() (gateway.Result, error) {
	return gateway.Result{IsError: true, Reason: "ATTENTION_NOT_ALLOWED", Items: []gateway.Item{{Control: gateway.CtlWriteNotAllowed}}}, nil
}

func (p Autonomy) set(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var args struct {
		Chat core.ChatKey `json:"target_chat"`
		Minutes *int64 `json:"interval_minutes"`
		Note string `json:"note"`
	}
	if !autonomy.Internal(c.Kind) {
		typ, _, _ := core.ParseChat(c.Chat)
		if typ != core.ChatGroup || c.Kind == "reflection_self" || c.Kind == "chat_private" {
			return denied()
		}
	}
	if err := json.Unmarshal(c.Args, &args); err != nil || args.Minutes == nil {
		return gateway.Result{}, gateway.ArgError{Msg: "需要整数 interval_minutes"}
	}
	if !autonomy.Internal(c.Kind) {
		if args.Chat != "" {
			return denied()
		}
		args.Chat = c.Chat
	}
	err := p.Service.StageAttention(ctx, c, args.Chat, *args.Minutes, args.Note)
	if errors.Is(err, autonomy.ErrDenied) {
		return denied()
	}
	return writeResult(c, err)
}

func (p Autonomy) list(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	rows, err := p.Service.ListForCall(ctx, c)
	if errors.Is(err, autonomy.ErrDenied) {
		return denied()
	}
	if err != nil { return gateway.Result{}, err }
	var result gateway.Result
	for _, st := range rows {
		result.Items = append(result.Items, gateway.Item{Text: fmt.Sprintf("%s 每 %d 分钟，备注 %s", st.Chat, st.IntervalMin, st.Note),
			Sources: []string{"attention:"+string(st.Chat)+"@"+st.VerID}})
	}
	return result, nil
}
