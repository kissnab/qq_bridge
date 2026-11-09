package replay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kissnab/claude_bridge/internal/store"
)

// actual 是盲评中“她当时实际的回复”的候选名（11 §4.1）。
const actual = "actual"

// 盲评的标签 [初始值]（11 §6.1）。
var reviewTags = []string{"很好", "都可以", "不该开口", "该开口而没开口", "接错话", "像助手", "暴露 AI", "不懂装懂"}

type reviewAnswer struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

type reviewPoint struct {
	Sample  string         `json:"sample"`
	Seq     int            `json:"seq"`
	Kind    string         `json:"kind"`
	Context []string       `json:"context"`
	Answers []reviewAnswer `json:"answers"`
}

// Export 生成盲评页面 data/replay/<rpl>/review.html（11 §6.1）：每个判断点的回答随机打乱，只标 A、B、C，不显示候选名。
// 打乱后的标签记在 replay_items.label 中，导入评分时按它对应回候选。
func (s *Service) Export(ctx context.Context, rpl string) (string, error) {
	its, err := store.List[store.ReplayItem](ctx, s.db, "", 0, "rpl_id = ? AND state = ?", rpl, "done")
	if err != nil {
		return "", err
	}
	if len(its) == 0 {
		return "", errors.New("这次回放还没有完成的结果")
	}
	sortItems(its)
	type key struct {
		smp string
		seq int
	}
	groups := map[key][]*store.ReplayItem{}
	var order []key
	for i := range its {
		k := key{its[i].SmpID, its[i].Seq}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], &its[i])
	}
	var pts []reviewPoint
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		for _, k := range order {
			g := groups[k]
			// 第 3.5 节的样例：她当时实际的回复作为一个匿名回答（not_woken 等不放入）。已经加过就不再加（评审 C-11）
			hasActual := false
			for _, it := range g {
				hasActual = hasActual || it.Candidate == actual
			}
			if b, ok, err := store.Get[store.SampleBaseline](ctx, tx, "smp_id = ? AND seq = ?", k.smp, k.seq); err != nil {
				return err
			} else if ok && !hasActual && (b.Outcome == "silent" || b.Outcome == "replied_sent" || b.Outcome == "replied_unsent") {
				a := store.ReplayItem{RplID: rpl, SmpID: k.smp, Seq: k.seq, Candidate: actual, State: "done", Silent: b.Outcome == "silent", Reply: b.Reply}
				if err := store.Insert(ctx, tx, &a); err != nil {
					return err
				}
				g = append(g, &a)
			}
			// 标签第一次分配后固定：重复导出用同一套标签，旧页面的评分仍对应原来的候选（评审 C-11）。
			// 之后才完成的回答只补用没用过的字母
			if err := assignLabels(ctx, tx, g); err != nil {
				return err
			}
			p := reviewPoint{Sample: k.smp, Seq: k.seq}
			if sp, ok, _ := store.Get[store.SamplePoint](ctx, tx, "smp_id = ? AND seq = ?", k.smp, k.seq); ok {
				p.Kind = sp.Kind
			}
			msgs, err := store.List[store.SampleMessage](ctx, tx, "seq DESC", s.cfg.ReviewWindow, "smp_id = ? AND seq <= ?", k.smp, k.seq)
			if err != nil {
				return err
			}
			for i := len(msgs) - 1; i >= 0; i-- {
				m := msgs[i]
				p.Context = append(p.Context, fmt.Sprintf("#%d %s %s：%s", m.Seq, m.At.Format("15:04"), speakerLabel(m), plain(m.Segments)))
			}
			for _, it := range g {
				text := it.Reply
				if it.Silent {
					text = "（不说话）"
				}
				p.Answers = append(p.Answers, reviewAnswer{Label: it.Label, Text: text})
			}
			sort.Slice(p.Answers, func(i, j int) bool { return p.Answers[i].Label < p.Answers[j].Label })
			pts = append(pts, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(map[string]any{"rpl": rpl, "points": pts, "tags": reviewTags})
	path := filepath.Join(s.dir, "replay", rpl, "review.html")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := reviewPage.Execute(f, map[string]any{"Data": template.JS(data), "Rpl": rpl}); err != nil {
		return "", err
	}
	return fmt.Sprintf("已生成 %s（%d 个判断点）。在 Windows 中用 \\\\wsl$ 路径打开，评完导出 JSON，再用 replay import-scores 导入", path, len(pts)), nil
}

// assignLabels 给还没有标签的回答随机分配没用过的字母，并写回 replay_items。
func assignLabels(ctx context.Context, tx *store.Tx, g []*store.ReplayItem) error {
	used := map[string]bool{}
	var todo []*store.ReplayItem
	for _, it := range g {
		if it.Label != "" {
			used[it.Label] = true
		} else {
			todo = append(todo, it)
		}
	}
	var free []string
	for c := 'A'; len(free) < len(todo); c++ {
		if !used[string(c)] {
			free = append(free, string(c))
		}
	}
	for i, idx := range shuffle(len(todo)) {
		it := todo[idx]
		it.Label = free[i]
		if _, err := store.Update[store.ReplayItem](ctx, tx, map[string]any{"label": it.Label}, "rpl_id = ? AND smp_id = ? AND seq = ? AND candidate = ?",
			it.RplID, it.SmpID, it.Seq, it.Candidate); err != nil {
			return err
		}
	}
	return nil
}

// shuffle 返回 0..n-1 的随机排列。
func shuffle(n int) []int {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	for i := n - 1; i > 0; i-- {
		j, _ := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		p[i], p[j.Int64()] = p[j.Int64()], p[i]
	}
	return p
}

type scoreFile struct {
	Rpl    string `json:"rpl"`
	Scores []struct {
		Sample string   `json:"sample"`
		Seq    int      `json:"seq"`
		Label  string   `json:"label"`
		Score  int      `json:"score"`
		Tags   []string `json:"tags"`
	} `json:"scores"`
}

// ImportScores 导入盲评页面导出的 JSON（11 §6.1），按标签对应回候选。
func (s *Service) ImportScores(ctx context.Context, rpl, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var sf scoreFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return "", fmt.Errorf("不是盲评页面导出的文件：%w", err)
	}
	if sf.Rpl != rpl {
		return "", fmt.Errorf("文件是回放 %s 的评分，不是 %s", sf.Rpl, rpl)
	}
	n := 0
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		for _, x := range sf.Scores {
			if x.Score < 1 || x.Score > 5 {
				continue
			}
			it, ok, err := store.Get[store.ReplayItem](ctx, tx, "rpl_id = ? AND smp_id = ? AND seq = ? AND label = ?", rpl, x.Sample, x.Seq, x.Label)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("找不到 %s #%d 的回答 %s", x.Sample, x.Seq, x.Label)
			}
			if _, err := store.Delete[store.ReplayScore](ctx, tx, "rpl_id = ? AND smp_id = ? AND seq = ? AND label = ?", rpl, x.Sample, x.Seq, x.Label); err != nil {
				return err
			}
			if err := store.Insert(ctx, tx, &store.ReplayScore{RplID: rpl, SmpID: x.Sample, Seq: x.Seq, Label: x.Label, Candidate: it.Candidate, Score: x.Score,
				Tags: strings.Join(x.Tags, ",")}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return fmt.Sprintf("导入了 %d 个评分", n), err
}

// Report 汇总（11 §6.2）：只有统计数字和样例的局限说明，所以 QQ 中也可以看。
func (s *Service) Report(ctx context.Context, rpl string) (string, error) {
	run, ok, err := store.Get[store.ReplayRun](ctx, s.db, "rpl_id = ?", rpl)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("没有回放 %s", rpl)
	}
	its, err := store.List[store.ReplayItem](ctx, s.db, "", 0, "rpl_id = ?", rpl)
	if err != nil {
		return "", err
	}
	scores, err := store.List[store.ReplayScore](ctx, s.db, "", 0, "rpl_id = ?", rpl)
	if err != nil {
		return "", err
	}
	type agg struct {
		points, done, failed, pending, spoke, msgs, quotes, invalid, fixed, long int
		in, out                                                                  int64
		scoreSum, scoreN                                                         int
		tags                                                                     map[string]int
	}
	by := map[string]*agg{}
	var names []string
	get := func(c string) *agg {
		if a, ok := by[c]; ok {
			return a
		}
		a := &agg{tags: map[string]int{}}
		by[c] = a
		names = append(names, c)
		return a
	}
	for _, it := range its {
		a := get(it.Candidate)
		a.points++
		switch it.State {
		case "done":
			a.done++
		case "pending":
			a.pending++
		default:
			a.failed++
		}
		if it.State == "done" && !it.Silent {
			a.spoke++
		}
		a.msgs += it.Messages
		a.quotes += it.Quotes
		if it.MainInvalid {
			a.invalid++
		}
		if it.Fixed {
			a.fixed++
		}
		if it.LongForm {
			a.long++
		}
		a.in += it.InputTokens
		a.out += it.OutputTokens
	}
	for _, sc := range scores {
		a := get(sc.Candidate)
		a.scoreSum += sc.Score
		a.scoreN++
		for _, t := range strings.Split(sc.Tags, ",") {
			if t != "" {
				a.tags[t]++
			}
		}
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "回放 %s（%s）\n", rpl, run.State)
	for _, n := range names {
		a := by[n]
		fmt.Fprintf(&b, "\n%s：判断点 %d（完成 %d，失败 %d，未完成 %d）；开口 %d 次，消息 %d 条，引用 %d 次，长文 %d 次；主运行无效 %d 次（其中校正后有效 %d）；输入 %d、输出 %d token",
			n, a.points, a.done, a.failed, a.pending, a.spoke, a.msgs, a.quotes, a.long, a.invalid, a.fixed, a.in, a.out)
		if a.scoreN > 0 {
			fmt.Fprintf(&b, "；平均分 %.2f（%d 个）", float64(a.scoreSum)/float64(a.scoreN), a.scoreN)
			var ts []string
			for _, t := range reviewTags {
				if a.tags[t] > 0 {
					ts = append(ts, fmt.Sprintf("%s %d", t, a.tags[t]))
				}
			}
			if len(ts) > 0 {
				b.WriteString("；标签：" + strings.Join(ts, "、"))
			}
		}
	}
	b.WriteString("\n\n局限：转发样例中她不在那些群里，没有人对她说话，主要测“该不该插话、插什么话”；“被 @ 时怎么回”看取自她所在群的样例。“actual”是她当时实际的回复（只在取自群记录的样例中）。")
	return b.String(), nil
}

var reviewPage = template.Must(template.New("review").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>回放盲评 {{.Rpl}}</title>
<style>
body{font-family:system-ui,"Noto Sans CJK SC",sans-serif;max-width:860px;margin:0 auto;padding:16px;background:#faf8f5;color:#222}
.pt{background:#fff;border:1px solid #ddd;border-radius:8px;padding:12px 16px;margin:16px 0}
.ctx{font-size:13px;color:#555;max-height:260px;overflow:auto;white-space:pre-wrap;border-left:3px solid #ddd;padding-left:8px}
.ans{border-top:1px dashed #ccc;padding:8px 0}.ans b{display:inline-block;width:1.5em}
.txt{white-space:pre-wrap;margin:4px 0 6px}
label{font-size:13px;margin-right:8px;white-space:nowrap}
button{font-size:15px;padding:8px 16px}
</style></head><body>
<h1>回放盲评</h1>
<p>每个判断点下面是截止前的聊天，然后是几个打乱顺序的回答（A、B、C……）。给每个回答打 1–5 分，勾选标签。评完点最下面的按钮保存 JSON 文件。</p>
<div id="pts"></div>
<button id="save">导出评分（JSON）</button>
<script>
const D = {{.Data}};
const root = document.getElementById("pts");
D.points.forEach((p, i) => {
  const el = document.createElement("div"); el.className = "pt";
  const h = document.createElement("h3"); h.textContent = "判断点 " + (i + 1) + "（" + p.kind + "）"; el.appendChild(h);
  const c = document.createElement("div"); c.className = "ctx"; c.textContent = p.context.join("\n"); el.appendChild(c);
  p.answers.forEach(a => {
    const d = document.createElement("div"); d.className = "ans";
    const t = document.createElement("div"); t.className = "txt";
    const b = document.createElement("b"); b.textContent = a.label; t.appendChild(b); t.appendChild(document.createTextNode(a.text)); d.appendChild(t);
    const sel = document.createElement("select"); sel.dataset.k = p.sample + "|" + p.seq + "|" + a.label;
    ["", "1", "2", "3", "4", "5"].forEach(v => { const o = document.createElement("option"); o.value = v; o.textContent = v || "分数"; sel.appendChild(o); });
    d.appendChild(sel);
    D.tags.forEach(tag => {
      const l = document.createElement("label"); const cb = document.createElement("input"); cb.type = "checkbox"; cb.value = tag; cb.dataset.k = sel.dataset.k;
      l.appendChild(cb); l.appendChild(document.createTextNode(tag)); d.appendChild(l);
    });
    el.appendChild(d);
  });
  root.appendChild(el);
});
document.getElementById("save").onclick = () => {
  const scores = [];
  document.querySelectorAll("select[data-k]").forEach(s => {
    if (!s.value) return;
    const [sample, seq, label] = s.dataset.k.split("|");
    const tags = [...document.querySelectorAll('input[data-k="' + s.dataset.k + '"]:checked')].map(x => x.value);
    scores.push({sample, seq: +seq, label, score: +s.value, tags});
  });
  const blob = new Blob([JSON.stringify({rpl: D.rpl, scores}, null, 1)], {type: "application/json"});
  const a = document.createElement("a"); a.href = URL.createObjectURL(blob); a.download = "scores-" + D.rpl + ".json"; a.click();
};
</script></body></html>
`))

// Runs 列出回放运行。
func (s *Service) Runs(ctx context.Context) (string, error) {
	rs, err := store.List[store.ReplayRun](ctx, s.db, "started_at", 0, "")
	if err != nil {
		return "", err
	}
	if len(rs) == 0 {
		return "没有回放", nil
	}
	var b strings.Builder
	for _, r := range rs {
		done, _ := store.Count[store.ReplayItem](ctx, s.db, "rpl_id = ? AND state <> ? AND candidate <> ?", r.ID, "pending", actual)
		all, _ := store.Count[store.ReplayItem](ctx, s.db, "rpl_id = ? AND candidate <> ?", r.ID, actual)
		fmt.Fprintf(&b, "%s  %s  %d/%d  候选 %s  %s\n", r.ID, r.State, done, all, r.Candidates, r.Reason)
	}
	return strings.TrimSpace(b.String()), nil
}
