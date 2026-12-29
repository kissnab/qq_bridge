package ctxbuild

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// SetDisclosurePolicy 控制提示渲染。检索与交付始终由记忆服务的 Checker 实时裁决。
func (b *Builder) SetDisclosurePolicy(p *visibility.Policy) { b.policy.Store(p.Clone()) }

func (b *Builder) familiarity(spec BuildSpec, r *renderer, shown []store.Message, budget int) string {
	p := b.policy.Load()
	if p == nil || !p.EnableFamiliarityHints || budget <= 0 {
		return ""
	}
	targets, count := visibility.ResolveTargetSpeakers(spec.Chat, shown, spec.Triggers)
	people := slices.Clone(targets)
	names := map[core.PersonKey]string{}
	typ, _, err := core.ParseChat(spec.Chat)
	if err != nil {
		return ""
	}
	for _, m := range shown {
		if m.FromSelf || !m.RecalledAt.IsZero() || m.Sender == "" {
			continue
		}
		names[m.Sender] = r.from(m)
		if typ == core.ChatGroup && !slices.Contains(people, m.Sender) {
			people = append(people, m.Sender)
		}
	}
	var body strings.Builder
	cap := p.ChatCap(spec.Chat)
	if typ == core.ChatPrivate {
		body.WriteString("<familiarity>\n当前私聊对象的熟悉度：\n")
	} else {
		guide := "普通群：可自然聊公开或群际非敏感共同话题，不透露私聊细节或私交背景"
		switch cap {
		case visibility.FamiliarityL3:
			guide = "熟人群：对 L3 常聊熟人可自然接续已确认的非敏感共同话题，但仍严守隐私边界，不提敏感信息或未确认私事"
		case visibility.FamiliarityL1:
			guide = "仅按当前对话交流，不提跨群话题或私事"
		}
		fmt.Fprintf(&body, "<familiarity chat_cap=\"%s\">\n当前群披露尺度上限：%s（%s）。\n", cap, cap, guide)
	}
	body.WriteString("只回应当前明确对你说话的对象，不要因为下面出现熟人就顺带接无关发言。\n")
	body.WriteString("若引用了已脱敏的跨会话共同记忆，只使用已给出的信息，不要脑补未提及的经过、时间或出处。\n")
	const end = "</familiarity>\n"
	included := false
	for _, person := range people {
		level := p.PersonLevel(person)
		label := "初识，仅按当前对话自然交流，不主动提跨群老梗"
		switch level {
		case visibility.FamiliarityL2:
			label = "认识"
		case visibility.FamiliarityL3:
			label = "常聊熟人"
		}
		if level != p.EffectiveLevel(person, spec.Chat) {
			label += "，在当前群仍受群上限 " + string(cap) + " 约束"
		}
		role := ""
		if typ == core.ChatGroup && count > 1 && len(spec.Triggers) > 0 {
			role = "（非当前回应对象）"
			if slices.Contains(targets, person) {
				role = "（当前回应对象）"
			}
		}
		line := fmt.Sprintf("- %s（%s）：%s（%s）%s\n", escAttr(names[person], b.cfg.AttrMax), esc(string(person)), level, label, role)
		if Tokens(body.String()+line+end) > budget {
			break
		}
		body.WriteString(line)
		included = true
	}
	if !included {
		return ""
	}
	return body.String() + end
}
