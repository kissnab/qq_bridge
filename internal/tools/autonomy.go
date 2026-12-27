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
	if p.Service == nil {
		return nil
	}
	const guide = "间隔单位为分钟，受配置的最小和最大间隔限制（默认 15–360 分钟）。热门或感兴趣的话题可缩短到 15–30 分钟，冷清或话题结束可延长到 60–180 分钟。无变化时无需重复调用。备注仅供内部使用。"
	return []gateway.ToolDef{
		{Name: "attention_set", Enabled: p.Service.Enabled, Description: "根据本群近期活跃度和话题兴趣调整查看间隔。" + guide,
			Kinds: []string{"chat_mention", "chat_follow_up", "chat_check", "chat_plan", "reflection_main", "free_time"},
			MaxPerAttempt: 1, Timeout: 10*time.Second, MaxResultTokens: 100,
			InputSchema: json.RawMessage(`{"type":"object","properties":{"interval_minutes":{"type":"integer"},"note":{"type":"string"}},"required":["interval_minutes"],"additionalProperties":false}`),
			ForKind: func(t *gateway.ToolDef, k string) {
				if autonomy.Internal(k) {
					t.MaxPerAttempt = 0
					t.Description = "结合各活跃群近期活跃度和话题兴趣，按 target_chat 调整该群查看间隔。" + guide
					t.InputSchema = json.RawMessage(`{"type":"object","properties":{"target_chat":{"type":"string"},"interval_minutes":{"type":"integer"},"note":{"type":"string"}},"required":["target_chat","interval_minutes"],"additionalProperties":false}`)
				}
			}, Handler: p.set},
		{Name: "attention_list", Enabled: p.Service.Enabled, Description: "列出活跃群的查看间隔和内部备注。", Kinds: []string{"reflection_main","free_time"},
			Timeout: 10*time.Second, MaxResultTokens: 3000, Handler: p.list,
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)},
	}
}

func denied() (gateway.Result, error) {
	return gateway.Result{IsError: true, Reason: "ATTENTION_NOT_ALLOWED", Items: []gateway.Item{{Control: gateway.CtlWriteNotAllowed}}}, nil
}

func (p Autonomy) set(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	if !p.Service.Enabled() {
		return denied()
	}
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
	if !p.Service.Enabled() {
		return denied()
	}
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
