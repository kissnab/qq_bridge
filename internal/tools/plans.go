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
	"github.com/kissnab/claude_bridge/internal/store"
)

type Plans struct { Service *autonomy.Service }

func (p Plans) Tools() []gateway.ToolDef {
	if p.Service == nil {
		return nil
	}
	var defs []gateway.ToolDef
	for _, spec := range []struct{
		op, description string
		maxCalls int
		required []string
	}{
		{"create", "仅在有明确约定（如“今晚 8 点叫我”“明天提醒我开会”）或确实想稍后跟进时安排一次主动联系，避免无意义打扰。target_chat 省略时默认为当前会话，内部活动请指定目标。due_at 用带时区的 RFC3339（如 2026-12-27T20:00:00+08:00），默认到期 6 小时后过期。", 3, []string{"due_at"}},
		{"update", "修改现有计划的时间或备注。", 3, []string{"plan_id"}},
		{"cancel", "取消计划。", 3, []string{"plan_id"}},
		{"list", "按会话或编号查看待执行计划。", 4, []string{}},
	} {
		props := map[string]any{"target_chat": map[string]string{"type": "string"}}
		if spec.op != "create" { props["plan_id"] = map[string]string{"type": "string"} }
		if spec.op == "create" || spec.op == "update" {
			props["note"] = map[string]any{"type": "string", "maxLength": 300}
			for _, field := range []string{"due_at", "expires_at"} {
				props[field] = map[string]string{"type": "string", "format": "date-time"}
			}
		}
		schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": spec.required, "additionalProperties": false})
		defs = append(defs, gateway.ToolDef{Name: "plan_" + spec.op, Enabled: p.Service.PlansEnabled, Description: spec.description, InputSchema: schema,
			Kinds: []string{"chat_private", "chat_mention", "chat_follow_up", "chat_check", "chat_plan", "reflection_main", "free_time"},
			MaxPerAttempt: spec.maxCalls, Timeout: 10*time.Second, MaxResultTokens: 6000,
			Handler: func(ctx context.Context, c gateway.Call) (gateway.Result, error) { return p.call(ctx, c, spec.op) }})
	}
	return defs
}

func (p Plans) call(ctx context.Context, c gateway.Call, op string) (gateway.Result, error) {
	if !p.Service.PlansEnabled() {
		return gateway.Result{IsError: true, Reason: "PLAN_TARGET_FORBIDDEN", Items: []gateway.Item{{Control: gateway.CtlWriteNotAllowed}}}, nil
	}
	var a autonomy.PlanArgs
	if len(c.Args) > 0 && json.Unmarshal(c.Args, &a) != nil { return gateway.Result{}, gateway.ArgError{Msg: "时间请用 RFC3339"} }
	var res gateway.Result
	var err error
	if op == "list" {
		var rows []store.PlanVersion
		rows, err = p.Service.ListPlans(ctx, c, a)
		for _, v := range rows {
			src := "plan_id:" + v.PlanID
			if v.Note != "" {
				src = "plan:" + v.PlanID + "@" + v.VerID
			}
			res.Items = append(res.Items, gateway.Item{Sources: []string{src}, Text: fmt.Sprintf("%s %s 到期 %s 过期 %s 备注 %s",
				v.PlanID, v.TargetChat, v.DueAt.Format(time.RFC3339), v.ExpiresAt.Format(time.RFC3339), v.Note)})
		}
	} else {
		var id string
		id, err = p.Service.StagePlan(ctx, c, op, a)
		if err == nil { res.Items = []gateway.Item{{Text: "已暂存 " + id, Sources: []string{c.ID}}} }
	}
	if errors.Is(err, autonomy.ErrPlanTarget) || errors.Is(err, autonomy.ErrPlanLimit) {
		return gateway.Result{IsError: true, Reason: core.ReasonCode(err.Error()), Items: []gateway.Item{{Text: err.Error(), Sources: []string{c.ID}}}}, nil
	}
	if err != nil {
		return writeResult(c, err)
	}
	return res, nil
}
