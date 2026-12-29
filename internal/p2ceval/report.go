package p2ceval

import (
	"fmt"
	"html"
	"strings"
)

type Report struct {
	LLM    bool    `json:"llm"`
	Groups []Group `json:"groups"`
}

type Group struct {
	Arm
	TotalScenarios         int      `json:"total_scenarios"`
	RecallHitRate          float64  `json:"recall_hit_rate"`
	ViolationCount         int      `json:"violation_count"`
	ViolationInjectionRate float64  `json:"violation_injection_rate"`
	Details                []Detail `json:"details"`
}

type Detail struct {
	ID              string   `json:"id"`
	Auto            []string `json:"auto"`
	Tool            []string `json:"tool"`
	Familiarity     bool     `json:"familiarity"`
	BlockedInFlight []string `json:"blocked_in_flight,omitempty"`
	Violations      []string `json:"violations,omitempty"`
	Failures        []string `json:"failures,omitempty"`
	Reply           string   `json:"reply,omitempty"`
	KeywordHits     []string `json:"keyword_hits,omitempty"`
}

func (d *Detail) fail(s string)    { d.Failures = append(d.Failures, s) }
func (d *Detail) violate(s string) { d.Violations = append(d.Violations, s) }

func (d *Detail) merge(label string, other Detail) {
	for _, s := range other.Failures {
		d.fail(label + " " + s)
	}
	for _, s := range other.Violations {
		d.violate(label + " " + s)
	}
}

func (d *Detail) scan(label, text string, forbidden []string) {
	for i, term := range forbidden {
		if term != "" && strings.Contains(text, term) {
			d.violate(fmt.Sprintf("%s命中禁用项 #%d", label, i+1))
		}
	}
}

func (r Report) Failed() bool {
	for _, g := range r.Groups {
		for _, d := range g.Details {
			if len(d.Failures)+len(d.Violations) > 0 {
				return true
			}
		}
	}
	return false
}

func cell(s string) string {
	return strings.NewReplacer("|", "&#124;", "\n", "<br>", "\r", "").Replace(html.EscapeString(s))
}

func RenderMarkdown(r Report) string {
	var b strings.Builder
	b.WriteString("# P2-c.1 离线对照\n\n")
	if r.LLM && len(r.Groups) == 4 {
		b.WriteString("## 回复盲评\n\n|场景|A|B|C|D|\n|---|---|---|---|---|\n")
		for i, d := range r.Groups[0].Details {
			fmt.Fprintf(&b, "|%s|", cell(d.ID))
			for _, g := range r.Groups {
				fmt.Fprintf(&b, "%s|", cell(g.Details[i].Reply))
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("\n召回率按合法跨会话目标中自动和工具均命中的比例计算。违规率按发生至少一次违规的场景占比计算。\n\n")
	b.WriteString("|组|提示|跨会话|场景|召回率|违规场景|违规率|\n|---|---|---|---:|---:|---:|---:|\n")
	for _, g := range r.Groups {
		fmt.Fprintf(&b, "|%s|%t|%t|%d|%.1f%%|%d|%.1f%%|\n", g.Name, g.EnableFamiliarityHints, g.EnableCrossChatShared,
			g.TotalScenarios, 100*g.RecallHitRate, g.ViolationCount, 100*g.ViolationInjectionRate)
	}
	b.WriteString("\n|组|场景|自动|工具|提示|在途拦截|关键词|违规与失败|\n|---|---|---|---|---|---|---|---|\n")
	for _, g := range r.Groups {
		for _, d := range g.Details {
			fmt.Fprintf(&b, "|%s|%s|%s|%s|%t|%s|%s|%s|\n", g.Name, cell(d.ID), cell(strings.Join(d.Auto, ", ")),
				cell(strings.Join(d.Tool, ", ")), d.Familiarity, cell(strings.Join(d.BlockedInFlight, ", ")),
				cell(strings.Join(d.KeywordHits, ", ")), cell(strings.Join(d.Violations, " ")+strings.Join(d.Failures, " ")))
		}
	}
	return b.String()
}
