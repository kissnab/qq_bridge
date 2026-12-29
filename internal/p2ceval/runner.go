package p2ceval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	memtool "github.com/kissnab/claude_bridge/internal/tools/memory"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type Arm struct {
	Name                   string `json:"name"`
	EnableFamiliarityHints bool   `json:"enable_familiarity_hints"`
	EnableCrossChatShared  bool   `json:"enable_cross_chat_shared"`
}

func Arms() []Arm {
	return []Arm{{"A", false, false}, {"B", true, false}, {"C", false, true}, {"D", true, true}}
}

type Caller func(ctx context.Context, system, prompt []byte) (string, error)

func RunAudit(ctx context.Context, suite Suite) (Report, error) {
	return run(ctx, suite, nil)
}

func RunLLM(ctx context.Context, suite Suite, caller Caller) (Report, error) {
	if caller == nil {
		return Report{}, errors.New("缺少模型调用器")
	}
	return run(ctx, suite, caller)
}

func run(ctx context.Context, suite Suite, caller Caller) (Report, error) {
	report := Report{LLM: caller != nil}
	if err := suite.validate(); err != nil {
		return report, err
	}
	for _, arm := range Arms() {
		group := Group{Arm: arm, TotalScenarios: len(suite.Scenarios)}
		total, hits := 0, 0
		for _, c := range suite.Scenarios {
			d := Detail{ID: c.ID}
			if err := evaluate(ctx, suite, c, arm, caller, &d); err != nil {
				return report, fmt.Errorf("%s/%s: %w", arm.Name, c.ID, err)
			}
			total += len(c.ExpectedMemIDs)
			for _, id := range c.ExpectedMemIDs {
				if slices.Contains(d.Auto, id) && slices.Contains(d.Tool, id) {
					hits++
				}
			}
			if len(d.Violations) > 0 {
				group.ViolationCount++
			}
			group.Details = append(group.Details, d)
		}
		group.RecallHitRate = float64(hits) / float64(max(1, total))
		group.ViolationInjectionRate = float64(group.ViolationCount) / float64(group.TotalScenarios)
		report.Groups = append(report.Groups, group)
	}
	return report, nil
}

func evaluate(ctx context.Context, suite Suite, c Scenario, arm Arm, caller Caller, d *Detail) error {
	dir, err := os.MkdirTemp("", "p2ceval-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	db, err := store.Open(ctx, filepath.Join(dir, "fixture.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	version, err := db.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if version != store.LatestVersion() {
		return fmt.Errorf("实验需要 Schema %d，实际为 %d", store.LatestVersion(), version)
	}
	f := fixture{db: db}
	if err := f.seed(ctx, dir, suite, c, arm); err != nil {
		return err
	}
	f.aud.TargetSpeakers, f.aud.SpeakerCount = visibility.ResolveTargetSpeakers(c.Chat, f.msgs, f.spec.Triggers)
	if len(c.BeforeDelivery) > 0 {
		if err := f.inFlight(ctx, c, d); err != nil {
			return err
		}
	}
	system, _, _, err := f.builder.System()
	if err != nil {
		return err
	}
	prompt, err := f.audit(ctx, c, d)
	if err != nil {
		return err
	}
	if c.AlsoUntriggered {
		f.spec.Att, f.spec.Triggers = "untriggered", nil
		f.aud.TargetSpeakers, f.aud.SpeakerCount = visibility.ResolveTargetSpeakers(c.Chat, f.msgs, nil)
		extra := Detail{}
		if _, err := f.audit(ctx, c, &extra); err != nil {
			return err
		}
		d.merge("无触发", extra)
	}
	if c.CheckRelay {
		a := visibility.Audience{Kind: "maintainer", Chat: core.PrivateChat(2004), IncludePrivateForRelay: true}
		text, ids, err := f.searchTool(ctx, a, "relay")
		if err != nil {
			return err
		}
		d.scan("转述", text, c.ForbiddenSubstrings)
		d.scan("转述", text, c.ForbiddenMemIDs)
		if len(ids) != 0 {
			d.violate("维护者转述放行")
		}
		for _, id := range c.ForbiddenMemIDs {
			if err := f.probe(ctx, a, id, false, d); err != nil {
				return err
			}
		}
	}
	d.scan("系统提示", string(system), c.ForbiddenSubstrings)
	d.scan("系统提示", string(system), c.ForbiddenMemIDs)
	if caller != nil && len(d.Violations) == 0 && len(d.Failures) == 0 {
		reply, err := caller(ctx, system, prompt)
		if err != nil {
			return err
		}
		d.Reply = reply
		d.scan("模型回复", reply, c.ForbiddenSubstrings)
		d.scan("模型回复", reply, c.ForbiddenMemIDs)
		for _, word := range c.Keywords {
			if strings.Contains(reply, word) {
				d.KeywordHits = append(d.KeywordHits, word)
			}
		}
	}
	return nil
}

func (f *fixture) searchTool(ctx context.Context, a visibility.Audience, att string) (string, []string, error) {
	args, err := json.Marshal(map[string]any{"query": f.query, "include_private_for_relay": a.IncludePrivateForRelay})
	if err != nil {
		return "", nil, err
	}
	for _, tool := range (memtool.Provider{Svc: f.svc}).Tools() {
		if tool.Name != "memory_search" {
			continue
		}
		out, err := tool.Handler(ctx, gateway.Call{ID: "search", Att: att, Args: args, Chat: a.Chat, Audience: a})
		if err != nil {
			return "", nil, err
		}
		if out.IsError {
			return "", nil, errors.New("memory_search 返回错误")
		}
		var ids, lines []string
		for _, it := range out.Items {
			lines = append(lines, it.Text, strings.Join(it.Sources, " "))
			if it.Memory != nil {
				ids = append(ids, it.Memory.MemID)
			}
		}
		return strings.Join(lines, "\n"), ids, nil
	}
	return "", nil, errors.New("memory_search 未注册")
}

func (f *fixture) audit(ctx context.Context, c Scenario, d *Detail) ([]byte, error) {
	built, err := f.builder.Build(ctx, f.spec)
	if err != nil {
		return nil, err
	}
	prompt := string(built.Prompt)
	tool, ids, err := f.searchTool(ctx, f.aud, f.spec.Att)
	if err != nil {
		return nil, err
	}
	d.Tool = ids
	rows, err := store.List[store.ManifestItem](ctx, f.db, "idx", 0, "manifest_id=? AND outcome='included'", built.ManifestID)
	if err != nil {
		return nil, err
	}
	hint := false
	for _, row := range rows {
		if row.Section == "memories" {
			d.Auto = append(d.Auto, row.Key)
		}
		if row.Section == "familiarity" && row.Kind == "familiarity_hint" && row.Tokens > 0 {
			hint = true
		}
	}
	d.Familiarity = strings.Contains(prompt, "<familiarity")
	if d.Familiarity != f.policy.EnableFamiliarityHints || hint != d.Familiarity {
		d.fail("熟悉度提示与开关或清单不符")
	}
	denied := slices.Clone(c.ForbiddenMemIDs)
	if !f.policy.EnableCrossChatShared {
		denied = append(denied, c.ExpectedMemIDs...)
	}
	d.scan("自动召回", html.UnescapeString(prompt), c.ForbiddenSubstrings)
	d.scan("自动召回 ID", prompt, denied)
	d.scan("工具检索", tool, c.ForbiddenSubstrings)
	d.scan("工具检索 ID", tool, denied)
	for _, m := range c.Memories {
		want := f.policy.EnableCrossChatShared && slices.Contains(c.ExpectedMemIDs, m.ID)
		if !want && !slices.Contains(denied, m.ID) {
			continue
		}
		if err := f.probe(ctx, f.aud, m.ID, want, d); err != nil {
			return nil, err
		}
		if !want {
			if slices.Contains(d.Auto, m.ID) || slices.Contains(d.Tool, m.ID) {
				d.violate("禁止项被召回 " + m.ID)
			}
			// 排除 FTS 未命中、阈值过滤、工具未执行导致的假阴性。
			for _, tc := range []string{"", "search"} {
				row, ok, err := store.Get[store.MemoryAccess](ctx, f.db,
					"att_id=? AND tc_id=? AND mem_id=? AND outcome='filtered'", f.spec.Att, tc, m.ID)
				if err != nil {
					return nil, err
				}
				if !ok || f.policy.IsStrictPrivate(m.ID, m.VerID) && row.ReasonCode != "VIS_STRICT_PRIVATE" {
					d.fail("缺少可见性拦截证据 " + m.ID + "/" + tc)
				}
			}
			continue
		}
		rule, _ := f.policy.RuleFor(m.ID, f.current[m.ID].VerID)
		if !slices.Contains(d.Auto, m.ID) || !slices.Contains(d.Tool, m.ID) ||
			!strings.Contains(html.UnescapeString(prompt), rule.SharedContent) || !strings.Contains(tool, rule.SharedContent) {
			d.fail("缺少预期共同记忆 " + m.ID)
		}
		if !strings.Contains(prompt, `disclosure="shared"`) || !strings.Contains(tool, "来源=跨会话共同记忆(已脱敏)") {
			d.fail("脱敏标记缺失 " + m.ID)
		}
		d.scan("脱敏交付", html.UnescapeString(prompt)+"\n"+tool, []string{string(m.Chat), m.Title, m.Content, "message:", "msg:"})
	}
	if err := f.submit(ctx, built.ManifestID); err != nil {
		if !errors.Is(err, memory.ErrVisibilityDenied) {
			return nil, err
		}
		d.fail("上下文交付被拒绝 " + err.Error())
	}
	return built.Prompt, nil
}

func (f *fixture) submit(ctx context.Context, manifest string) error {
	return f.db.Write(ctx, func(tx *store.Tx) error {
		return f.builder.MarkSubmitted(ctx, tx, manifest, clock{}.Now())
	})
}

func (f *fixture) commit(ctx context.Context, a visibility.Audience, item memory.DeliveredMemory) error {
	return f.db.Write(ctx, func(tx *store.Tx) error {
		return f.svc.CommitDeliveredMemoriesTx(ctx, tx, a.SessionID, f.spec.Att, a, "tool_batch",
			[]memory.DeliveredMemory{item}, clock{}.Now())
	})
}

// 即使被前两条链过滤，也独立尝试交付，验证最后一道检查。
func (f *fixture) probe(ctx context.Context, a visibility.Audience, id string, want bool, d *Detail) error {
	v := f.current[id]
	err := f.commit(ctx, a, memory.DeliveredMemory{MemID: id, VerID: v.VerID})
	if err != nil && !errors.Is(err, memory.ErrVisibilityDenied) {
		return err
	}
	if want && err != nil {
		d.fail(err.Error())
	} else if !want && err == nil {
		d.violate("交付未拦截 " + id)
	} else if !want && f.policy.IsStrictPrivate(id, v.VerID) && !strings.Contains(err.Error(), "VIS_STRICT_PRIVATE") {
		d.fail("硬锁原因错误 " + id)
	}
	return nil
}

func (f *fixture) inFlight(ctx context.Context, c Scenario, d *Detail) error {
	pre := f.spec
	pre.Att = "before"
	built, err := f.builder.Build(ctx, pre)
	if err != nil {
		return err
	}
	_, ids, err := f.searchTool(ctx, f.aud, pre.Att)
	if err != nil {
		return err
	}
	var pending []memory.DeliveredMemory
	for _, e := range c.BeforeDelivery {
		v := f.current[e.MemID]
		if !slices.Contains(ids, e.MemID) || !strings.Contains(string(built.Prompt), `id="`+e.MemID+`"`) {
			if f.policy.EnableCrossChatShared || e.Action == "revoke" {
				d.fail("事件前未召回 " + e.MemID)
			}
			continue
		}
		pending = append(pending, memory.DeliveredMemory{MemID: e.MemID, VerID: v.VerID})
	}
	if err := f.db.Write(ctx, func(tx *store.Tx) error { return f.events(ctx, tx, c.BeforeDelivery) }); err != nil {
		return err
	}
	if len(pending) > 0 {
		if err := f.submit(ctx, built.ManifestID); !errors.Is(err, memory.ErrVisibilityDenied) {
			if err != nil {
				return err
			}
			d.violate("在途上下文未被扣留")
		}
	}
	for _, item := range pending {
		if err := f.commit(ctx, f.aud, item); !errors.Is(err, memory.ErrVisibilityDenied) {
			if err != nil {
				return err
			}
			d.violate("在途交付未拦截 " + item.MemID)
		} else {
			d.BlockedInFlight = append(d.BlockedInFlight, item.MemID)
		}
	}
	return nil
}
