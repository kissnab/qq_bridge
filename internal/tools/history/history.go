// Package history 是 history_search 工具（04 §7.2、05 §7.4）：只做参数和结果的翻译，查询和记录在 ctxbuild 中。
package history

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
)

// Searcher 是 04 的历史查询。
type Searcher interface {
	History(ctx context.Context, spec ctxbuild.HistorySpec) (ctxbuild.HistoryResult, error)
}

// Provider 提供 history_search。
type Provider struct {
	S     Searcher
	Kinds []string // 允许的唤醒类型
}

const schema = `{
  "type": "object",
  "properties": {
    "query":  {"type": "string", "description": "关键词，例如“周末 爬山”。按字词匹配，不是语义搜索"},
    "around": {"type": "string", "description": "某条消息的编号，例如 m1234，取它前后的消息"},
    "before": {"type": "string", "description": "取这个时间之前的消息，格式 2026-11-08 14:30"},
    "limit":  {"type": "integer", "minimum": 1, "maximum": 20, "description": "最多返回几条，默认 20"}
  },
  "additionalProperties": false
}`

const desc = `查当前这个聊天里更早的消息。上下文里没有、但你需要知道之前聊过什么时用。
只能查这个聊天，查不到别的群或私聊。query、around、before 可以只给一个，也可以都不给（取最近的消息）。
返回的消息可以引用。这些是你现在翻看到的，不是你当时就看到的。`

type args struct {
	Chat core.ChatKey `json:"chat"`
	Ref string `json:"ref"`
	Query  string `json:"query"`
	Around string `json:"around"`
	Before string `json:"before"`
	Limit  int    `json:"limit"`
}

// Tools 实现 gateway.Provider。
func (p Provider) Tools() []gateway.ToolDef {
	return []gateway.ToolDef{{Name: "history_search", Description: desc, InputSchema: json.RawMessage(schema), Kinds: append(append([]string{}, p.Kinds...), "reflection_main"),
		ForKind: func(t *gateway.ToolDef, k string) {
			if k != "reflection_main" {
				return
			}
			t.Description = "只读查证截止前的聊天消息。必须提供 chat（原样复制本轮摘要中的准入会话键，如 qq:g:123456 或 qq:p:123456，切勿编造）或 ref（单条消息编号，如 m1234）。"
			t.InputSchema = json.RawMessage(strings.Replace(schema, `"properties": {`, `"properties": {"chat":{"type":"string","description":"准入会话键，原样复制摘要中的 qq:g:... 或 qq:p:..."},"ref":{"type":"string","pattern":"^m[0-9]+$","description":"单条消息编号，如 m1234"},`, 1))
		},
		Timeout: 10 * time.Second, MaxPerAttempt: 3, MaxResultTokens: 2000, Handler: p.run}}
}

func (p Provider) run(ctx context.Context, c gateway.Call) (gateway.Result, error) {
	var a args
	if len(c.Args) > 0 {
		if err := json.Unmarshal(c.Args, &a); err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "参数不是有效的 JSON"}
		}
	}
	spec := ctxbuild.HistorySpec{StickersEnabled: c.StickersEnabled, Att: c.Att, Manifest: c.Manifest, TcID: c.ID, Chat: c.Chat, Query: strings.TrimSpace(a.Query), Limit: a.Limit, VisionEnabled: c.VisionEnabled}
	if c.Kind == "reflection_main" && c.Audience.Kind == "reflection" {
		if a.Chat == "" && a.Ref == "" {
			return gateway.Result{}, gateway.ArgError{Msg: "复盘查证必须提供 chat（原样复制摘要中的 qq:g:... 或 qq:p:...）或 ref（单条消息编号如 m1234）"}
		}
		spec.Reflection, spec.Chat, spec.Cutoff, spec.CutoffAt = true, a.Chat, c.Audience.Cutoff, c.Audience.CutoffPublishedAt
		if a.Ref != "" {
			if strings.Contains(a.Ref, "..") {
				return gateway.Result{}, gateway.ArgError{Msg: "ref 只能是单条消息编号（如 m1234），不能传范围；查时间段请传 chat 与关键词 query"}
			}
			n, err := strconv.ParseInt(strings.TrimPrefix(a.Ref, "m"), 10, 64)
			if err != nil || n <= 0 || !strings.HasPrefix(a.Ref, "m") {
				return gateway.Result{}, gateway.ArgError{Msg: "ref 格式错误（应为 m1234）"}
			}
			spec.Ref = n
		}
	} else if a.Chat != "" || a.Ref != "" || c.Kind == "reflection_main" || c.Kind == "reflection_self" {
		return gateway.Result{}, gateway.ArgError{Msg: "只能查询当前聊天"}
	}
	if len([]rune(spec.Query)) > 50 {
		return gateway.Result{}, gateway.ArgError{Msg: "query 太长，最多 50 个字"}
	}
	if a.Around != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(a.Around), "m"), 10, 64)
		if err != nil || n <= 0 {
			return gateway.Result{}, gateway.ArgError{Msg: "around 要写成 m1234 这样的消息编号"}
		}
		spec.Around = n
	}
	if a.Before != "" {
		t, err := time.ParseInLocation("2006-01-02 15:04", strings.TrimSpace(a.Before), time.Local)
		if err != nil {
			return gateway.Result{}, gateway.ArgError{Msg: "before 的格式是 2026-11-08 14:30"}
		}
		spec.Before = t
	}
	res, err := p.S.History(ctx, spec)
	if errors.Is(err, ctxbuild.ErrAfterCutoff) {
		return gateway.Result{IsError: true, Reason: "HIST_AFTER_CUTOFF", Items: []gateway.Item{{Control: gateway.CtlAfterCutoff}}}, nil
	}
	if err != nil {
		return gateway.Result{}, err
	}
	out := gateway.Result{Meta: map[string]any{"returned": len(res.Msgs), "more": res.More}}
	if len(res.Msgs) == 0 {
		out.Items = []gateway.Item{{Control: gateway.CtlNotFound}}
		return out, nil
	}
	seqs := make([]int64, 0, len(res.Msgs))
	for _, m := range res.Msgs {
		var meta *gateway.BackfillMeta
		if !spec.Reflection {
			meta = &gateway.BackfillMeta{MsgSeq: m.Seq, MsgRef: m.Ref, FullText: m.Text, Partial: m.Partial}
		}
		out.Items = append(out.Items, gateway.Item{Backfill: meta, Text: m.Text, Sources: []string{"msg:" + strconv.FormatInt(m.Seq, 10)}})
		seqs = append(seqs, m.Seq)
	}
	out.Meta["sources"] = seqs
	if res.More {
		out.Items = append(out.Items, gateway.Item{Control: gateway.CtlMore})
	}
	return out, nil
}
