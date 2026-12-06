package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

const (
	self  = 10001
	maint = 10002
)

// fakeCh 只回答 get_forward_msg，记下所有动作（回放不能有任何发送动作）。
type fakeCh struct {
	mu       sync.Mutex
	forwards map[string][]map[string]any
	actions  []string
}

func (f *fakeCh) Do(_ context.Context, action string, params any) (onebot.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions = append(f.actions, action)
	id := params.(map[string]any)["message_id"].(string)
	b, _ := json.Marshal(map[string]any{"messages": f.forwards[id]})
	return onebot.Response{Status: "ok", Data: b}, nil
}

type fakeBrain struct {
	mu      sync.Mutex
	specs   []brain.RunSpec
	cfgDirs []string
	raw     int
	rawText string
	results []brain.Result
}

func (f *fakeBrain) Run(ctx context.Context, spec brain.RunSpec) brain.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	if spec.Raw { // 积压概要的运行
		f.raw++
		r := brain.Result{OK: true, Text: f.rawText, Runs: []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: true, ResultJSON: []byte(`{}`)}}}
		if spec.Usage != nil {
			_ = spec.Usage.MarkDelivering(ctx, 0)
			_ = spec.Usage.RunEnd(ctx, 0, brain.Tokens{}, nil, true)
		}
		return r
	}
	f.specs = append(f.specs, spec)
	r := brain.Result{OK: true, Reply: brain.ChatReply{Messages: []brain.ReplyMessage{{Text: "我也觉得"}}}}
	if len(f.results) > 0 {
		r, f.results = f.results[0], f.results[1:]
	}
	if len(r.Runs) == 0 {
		r.Runs = []brain.RunRecord{{Provider: spec.Provider, Delivered: true, UsageKnown: r.OK, ResultJSON: []byte(`{}`), Usage: brain.Tokens{Input: 100, Output: 10}}}
	}
	if spec.Usage != nil {
		for _, run := range r.Runs {
			if run.Delivered {
				_ = spec.Usage.MarkDelivering(ctx, run.RunNo)
			}
			_ = spec.Usage.RunEnd(ctx, run.RunNo, run.Usage, run.ModelEnd, run.UsageKnown || r.OK)
		}
	}
	return r
}

type fx struct {
	t   *testing.T
	ctx context.Context
	db  *store.DB
	s   *Service
	ch  *fakeCh
	br  *fakeBrain
	dir string
}

func setup(t *testing.T) *fx { return setupLimit(t, 0) }

// setupLimit 可以指定“回放”额度范围的上限；0 表示用初始值。
func setupLimit(t *testing.T, replayLimit int64) *fx {
	ctx := context.Background()
	ucfg := usage.DefaultConfig()
	if replayLimit > 0 {
		ucfg.Limits[usage.ScopeReplay] = replayLimit
	}
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	os.MkdirAll(filepath.Join(dir, "identity"), 0o700)
	os.WriteFile(filepath.Join(dir, "identity", "base.md"), []byte("你是 c小姐。"), 0o600)
	os.WriteFile(filepath.Join(dir, "identity", "base-v2.md"), []byte("你是 c小姐。v2"), 0o600)
	f := &fx{t: t, ctx: ctx, db: db, ch: &fakeCh{forwards: map[string][]map[string]any{}}, br: &fakeBrain{}, dir: dir}
	f.s = New(db, f.ch, dir, DefaultConfig(), nil, nil)
	f.s.SetRuntime(Runtime{Identity: core.Identity{SelfQQ: self, MaintainerQQ: maint}, IdentityPath: filepath.Join(dir, "identity", "base.md"),
		Ledger: usage.New(db, ucfg, nil, nil), Ctx: ctxbuild.DefaultConfig(), GateEvery: time.Millisecond,
		Runner: func(configDir, _, _, _ string, _ time.Duration) Brain {
			f.br.mu.Lock()
			if !strings.HasSuffix(configDir, "_digest") {
				f.br.cfgDirs = append(f.br.cfgDirs, configDir)
			}
			f.br.mu.Unlock()
			return f.br
		}})
	return f
}

func node(name string, at int64, text string) map[string]any {
	return map[string]any{"time": at, "sender": map[string]any{"user_id": 1, "nickname": name}, "message": []any{map[string]any{"type": "text", "data": map[string]any{"text": text}}}}
}

// importForward 导入若干段转发，返回样例编号。
func (f *fx) importForward(parts ...[]map[string]any) string {
	f.t.Helper()
	id, err := f.s.Start(f.ctx, "测试")
	if err != nil {
		f.t.Fatal(err)
	}
	for i, p := range parts {
		k := fmt.Sprint("fw", i)
		f.ch.forwards[k] = p
		f.s.Forward(f.ctx, k)
	}
	if _, err := f.s.End(f.ctx); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fx) msgs(id string) []store.SampleMessage {
	ms, _ := store.List[store.SampleMessage](f.ctx, f.db, "seq", 0, "smp_id = ?", id)
	return ms
}

// AC-11-01：两段各 100 条、有重叠：拼接成一个样例，重叠的只有一份
func TestStitch(t *testing.T) {
	f := setup(t)
	var a, b []map[string]any
	for i := 0; i < 100; i++ {
		a = append(a, node(fmt.Sprint("人", i%3), int64(1000+i), fmt.Sprint("消息", i)))
	}
	for i := 90; i < 190; i++ {
		b = append(b, node(fmt.Sprint("人", i%3), int64(1000+i), fmt.Sprint("消息", i)))
	}
	c := []map[string]any{node("人0", 5000, "第三段")}
	id := f.importForward(a, b, c)
	ms := f.msgs(id)
	if len(ms) != 191 {
		t.Fatalf("%d", len(ms))
	}
	smp, _ := f.s.sample(f.ctx, id)
	if smp.State != StateDraft || smp.Flags != "" {
		t.Fatalf("%+v", smp)
	}
	// 重叠不唯一：连续相同的“哈哈”
	id = f.importForward([]map[string]any{node("甲", 1, "哈哈"), node("甲", 1, "哈哈")}, []map[string]any{node("甲", 1, "哈哈"), node("甲", 1, "哈哈"), node("乙", 2, "嗯")})
	if smp, _ := f.s.sample(f.ctx, id); smp.Flags != "SAMPLE_STITCH_AMBIGUOUS" {
		t.Fatalf("%+v", smp)
	}
}

// AC-11-04：昵称、“@昵称”、QQ 号样式的数字、手机号、邮箱都被替换；对照表只在本机
func TestAnonymize(t *testing.T) {
	f := setup(t)
	id := f.importForward([]map[string]any{
		node("小林子", 1, "@阿杰 我的 QQ 是 123456789，手机 13812345678，邮箱 a.b@example.com，看 https://example.com/x?y=1"),
		node("阿杰", 2, "小林子说得对"),
	})
	ms := f.msgs(id)
	all := plain(ms[0].Segments) + plain(ms[1].Segments)
	for _, bad := range []string{"小林子", "阿杰", "123456789", "13812345678", "a.b@example.com", "/x?y=1"} {
		if strings.Contains(all, bad) {
			t.Fatalf("%q left in %s", bad, all)
		}
	}
	for _, want := range []string{"@群友 02", "[号码]", "[手机号]", "[邮箱]", "[链接 example.com]", "群友 01说得对"} {
		if !strings.Contains(all, want) {
			t.Fatalf("%q missing in %s", want, all)
		}
	}
	if ms[0].Alias != "群友 01" || ms[1].Alias != "群友 02" {
		t.Fatalf("%+v", ms)
	}
	// 补充替换外号
	f.importForward() // 空导入不影响
	out, err := f.s.Alias(f.ctx, id, "说得对", "[外号]")
	if err != nil || !strings.Contains(out, "1 条") {
		t.Fatalf("%s %v", out, err)
	}
	// QQ 中的列表只有编号、来源、条数、状态（AC-11-06）
	l, _ := f.s.List(f.ctx)
	if strings.Contains(l, "测试") || strings.Contains(l, "群友") || !strings.Contains(l, id) {
		t.Fatal(l)
	}
}

// AC-11-05、AC-11-25：draft 不能回放；确认之后被改动过也不能
func TestRunRefused(t *testing.T) {
	f := setup(t)
	id := f.importForward([]map[string]any{node("甲", 1, "在吗？"), node("乙", 2, "在")})
	if _, err := f.s.StartRun(f.ctx, []string{id}, []string{"opus"}, nil, RunOptions{}); err == nil || !strings.Contains(err.Error(), "还没有确认") {
		t.Fatal(err)
	}
	if n, _ := store.Count[store.Decision](f.ctx, f.db, "reason_code = ?", "REPLAY_NOT_APPROVED"); n != 1 {
		t.Fatal("decision")
	}
	f.s.Approve(f.ctx, id)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.SampleMessage](f.ctx, tx, map[string]any{"segments_json": `[{"type":"text","data":{"text":"改过"}}]`}, "smp_id = ? AND seq = 1", id)
		return err
	})
	if _, err := f.s.StartRun(f.ctx, []string{id}, []string{"opus"}, nil, RunOptions{}); err == nil || !strings.Contains(err.Error(), "REPLAY_STATE_MISMATCH") {
		t.Fatal(err)
	}
}

func (f *fx) approved(n int) string {
	f.t.Helper()
	var nodes []map[string]any
	for i := 1; i <= n; i++ {
		text := fmt.Sprint("普通消息", i)
		if i == 15 {
			text = "有人知道这个怎么弄吗？"
		}
		nodes = append(nodes, node(fmt.Sprint("人", i%4), int64(1000+i*60), text))
	}
	id := f.importForward(nodes)
	if _, err := f.s.Approve(f.ctx, id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// AC-11-07、09、10、21、24：两个候选（只是身份版本不同）回放同一判断点：基线哈希相同、配置哈希不同、配置目录独立；
// 输入中没有截止之后的消息；没有任何发送动作；正式空间只多了回放范围的用量记录
func TestRun(t *testing.T) {
	f := setup(t)
	id := f.approved(40)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.SamplePoint](f.ctx, tx, "smp_id = ?", id)
		return err
	})
	f.s.Point(f.ctx, id, 15, false)
	beforeMsgs, _ := store.Count[store.Message](f.ctx, f.db, "")
	actionsBefore := len(f.ch.actions)
	out, err := f.s.StartRun(f.ctx, []string{id}, []string{"opus", "opus@base-v2.md"}, nil, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	rpl := out[len("回放 "):strings.Index(out, "：")]
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "candidate", 0, "rpl_id = ?", rpl)
	if len(its) != 2 || its[0].State != "done" || its[1].State != "done" {
		t.Fatalf("%+v", its)
	}
	if its[0].BaseHash != its[1].BaseHash || its[0].CandHash == its[1].CandHash || its[0].Reply != "我也觉得" {
		t.Fatalf("%+v", its)
	}
	if len(f.br.cfgDirs) != 2 || f.br.cfgDirs[0] == f.br.cfgDirs[1] {
		t.Fatalf("%v", f.br.cfgDirs)
	}
	p := string(f.br.specs[0].Prompt)
	if !strings.Contains(p, "有人知道这个怎么弄吗") || strings.Contains(p, "普通消息16") || strings.Contains(p, `role="maintainer"`) {
		t.Fatalf("prompt:\n%s", p)
	}
	if !strings.Contains(p, "群友") || !strings.Contains(p, "这是一个你加入不久") {
		t.Fatalf("prompt:\n%s", p)
	}
	if string(f.br.specs[1].SystemPrompt) == string(f.br.specs[0].SystemPrompt) || !strings.Contains(string(f.br.specs[1].SystemPrompt), "v2") {
		t.Fatal("identity version not applied")
	}
	// 隔离（第 7 节）
	if len(f.ch.actions) != actionsBefore {
		t.Fatalf("actions %v", f.ch.actions[actionsBefore:])
	}
	if n, _ := store.Count[store.Message](f.ctx, f.db, ""); n != beforeMsgs {
		t.Fatal("official messages changed")
	}
	if n, _ := store.Count[store.Outbox](f.ctx, f.db, ""); n != 0 {
		t.Fatal("official outbox written")
	}
	if n, _ := store.Count[store.Reservation](f.ctx, f.db, "scope <> ?", "replay"); n != 0 {
		t.Fatal("non-replay reservation")
	}
	if n, _ := store.Count[store.Reservation](f.ctx, f.db, "scope = ?", "replay"); n != 2 {
		t.Fatal("replay reservations")
	}
}

// AC-11-14、26、27：超时记下失败、继续下一个；主运行无效校正后有效记下两者；认证失败不算候选失败，恢复后重跑
func TestRunFailures(t *testing.T) {
	f := setup(t)
	id := f.approved(40)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.SamplePoint](f.ctx, tx, "smp_id = ?", id)
		return err
	})
	f.s.Point(f.ctx, id, 10, false)
	f.s.Point(f.ctx, id, 25, false)
	f.s.Point(f.ctx, id, 38, false)
	fixed := brain.Result{OK: true, Reply: brain.ChatReply{Silent: true}, Runs: []brain.RunRecord{{InvalidRule: "R1", Delivered: true, ResultJSON: []byte(`{}`)}, {Delivered: true, ResultJSON: []byte(`{}`)}}}
	f.br.results = []brain.Result{{ErrorClass: brain.ErrTimeout}, fixed, {ErrorClass: brain.ErrAuth}, {OK: true}}
	out, err := f.s.StartRun(f.ctx, []string{id}, []string{"sonnet"}, nil, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	rpl := out[len("回放 "):strings.Index(out, "：")]
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "seq", 0, "rpl_id = ?", rpl)
	if len(its) != 3 || its[0].State != "failed" || its[0].ErrorClass != "timeout" || !its[1].MainInvalid || !its[1].Fixed || !its[1].Silent || its[2].State != "done" {
		t.Fatalf("%+v", its)
	}
	if len(f.br.specs) != 4 {
		t.Fatalf("runs %d", len(f.br.specs))
	}
	run, _, _ := store.Get[store.ReplayRun](f.ctx, f.db, "rpl_id = ?", rpl)
	if run.State != "done" {
		t.Fatalf("%+v", run)
	}
}

// AC-11-12、13：盲评页面打乱、不显示候选名；导入评分后对应回候选；汇总只有统计数字
func TestBlindReview(t *testing.T) {
	f := setup(t)
	id := f.approved(30)
	out, err := f.s.StartRun(f.ctx, []string{id}, []string{"opus", "sonnet"}, nil, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	rpl := out[len("回放 "):strings.Index(out, "：")]
	if _, err := f.s.Export(f.ctx, rpl); err != nil {
		t.Fatal(err)
	}
	page, _ := os.ReadFile(filepath.Join(f.dir, "replay", rpl, "review.html"))
	if strings.Contains(string(page), "sonnet") || strings.Contains(string(page), "opus") || !strings.Contains(string(page), `"label":"A"`) {
		t.Fatal("candidate names in page")
	}
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "", 0, "rpl_id = ?", rpl)
	var scores []map[string]any
	want := map[string]int{}
	for _, it := range its {
		sc := 5
		if it.Candidate == "sonnet" {
			sc = 3
		}
		want[it.Candidate] = sc
		scores = append(scores, map[string]any{"sample": it.SmpID, "seq": it.Seq, "label": it.Label, "score": sc, "tags": []string{"很好"}})
	}
	b, _ := json.Marshal(map[string]any{"rpl": rpl, "scores": scores})
	sf := filepath.Join(f.dir, "scores.json")
	os.WriteFile(sf, b, 0o600)
	if _, err := f.s.ImportScores(f.ctx, rpl, sf); err != nil {
		t.Fatal(err)
	}
	rep, _ := f.s.Report(f.ctx, rpl)
	if !strings.Contains(rep, "opus：") || !strings.Contains(rep, "平均分 5.00") || !strings.Contains(rep, "平均分 3.00") || !strings.Contains(rep, "局限") || strings.Contains(rep, "我也觉得") {
		t.Fatal(rep)
	}
}

// AC-11-15：删除样例：消息、对照表、样例自己的媒体目录都删除；回放结果保留
func TestDelete(t *testing.T) {
	f := setup(t)
	id := f.importForward([]map[string]any{node("甲", 1, "x")})
	os.MkdirAll(filepath.Join(f.dir, "samples", id, "media"), 0o700)
	os.MkdirAll(filepath.Join(f.dir, "samples", "smp_other"), 0o700)
	if _, err := f.s.Delete(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.Count[store.SampleMessage](f.ctx, f.db, "smp_id = ?", id); n != 0 {
		t.Fatal("messages")
	}
	if n, _ := store.Count[store.SampleAlias](f.ctx, f.db, "smp_id = ?", id); n != 0 {
		t.Fatal("aliases")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "samples", id)); !os.IsNotExist(err) {
		t.Fatal("dir")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "samples", "smp_other")); err != nil {
		t.Fatal("other sample dir removed")
	}
}

// AC-04-59、04 §4.7.8：--backlog 让截止前的消息都算本次范围，积压超过门槛；--digest both 时每个候选各跑两次。
// 概要只生成一次，带概要的候选用同一份；不带的没有；用量都在回放范围
func TestRunDigest(t *testing.T) {
	f := setupLimit(t, 2_000_000)
	rpl, its := runBacklog(t, f)
	_ = rpl
	if len(its) != 4 || f.br.raw != 1 {
		t.Fatalf("items %d, digest runs %d", len(its), f.br.raw)
	}
	hashes := map[string]string{}
	for _, it := range its {
		if it.State != "done" {
			t.Fatalf("%+v", it)
		}
		hashes[it.Candidate] = it.DigestHash
	}
	if hashes["opus"] == "" || hashes["opus"] != hashes["sonnet"] || hashes["opus-nodigest"] != "" || hashes["sonnet-nodigest"] != "" {
		t.Fatalf("%v", hashes)
	}
	with, without := 0, 0
	for _, sp := range f.br.specs {
		if strings.Contains(string(sp.Prompt), "<digest ") && strings.Contains(string(sp.Prompt), "没有结论") {
			with++
		} else if strings.Contains(string(sp.Prompt), "省略了") {
			without++
		}
	}
	if with != 2 || without != 2 {
		t.Fatalf("with %d without %d", with, without)
	}
	if n, _ := store.Count[store.Reservation](f.ctx, f.db, "scope <> ? OR state = ?", "replay", "open"); n != 0 {
		t.Fatal("non-replay or open reservation")
	}
}

// runBacklog 导入 120 条的样例，在最后一条设判断点，用 --digest both --backlog 跑两个候选。
func runBacklog(t *testing.T, f *fx) (string, []store.ReplayItem) {
	t.Helper()
	f.br.rawText = "大家在聊普通消息，人1提了几个问题，没有结论。"
	var nodes []map[string]any
	for i := 1; i <= 120; i++ {
		nodes = append(nodes, node(fmt.Sprint("人", i%4), int64(1000+i*60), fmt.Sprint("这是第", i, "条比较长的普通消息，用来把新消息的预算占满，让较早的被省略掉。", strings.Repeat("内容", 40))))
	}
	id := f.importForward(nodes)
	f.s.Approve(f.ctx, id)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error {
		_, err := store.Delete[store.SamplePoint](f.ctx, tx, "smp_id = ?", id)
		return err
	})
	f.s.Point(f.ctx, id, 120, false)
	out, err := f.s.StartRun(f.ctx, []string{id}, []string{"opus", "sonnet"}, nil, RunOptions{Digest: "both", Backlog: true})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	rpl := out[len("回放 "):strings.Index(out, "：")]
	its, _ := store.List[store.ReplayItem](f.ctx, f.db, "candidate", 0, "rpl_id = ?", rpl)
	return rpl, its
}

// AC-04-56 的回放分支（04 §4.7.8）：回放额度够所有候选的主运行、不够再加概要：
// 候选都运行，统一不带概要，不出现一个有一个没有
func TestRunDigestBudgetProtectsCandidates(t *testing.T) {
	f := setup(t) // 初始的回放额度正好只够四个候选的主运行预留
	_, its := runBacklog(t, f)
	if len(its) != 4 || f.br.raw != 0 {
		t.Fatalf("items %d, digest runs %d", len(its), f.br.raw)
	}
	for _, it := range its {
		if it.State != "done" || it.DigestHash != "" {
			t.Fatalf("%+v", it)
		}
	}
	for _, sp := range f.br.specs {
		if strings.Contains(string(sp.Prompt), "<digest ") {
			t.Fatal("digest present")
		}
	}
}

func TestParseCandidateMultiProviderAndGate(t *testing.T) {
	f := setup(t)
	c1, err := f.s.ParseCandidate("sonnet")
	if err != nil || c1.Provider != "claude" || c1.Model != "claude-sonnet-5-5" {
		t.Fatalf("c1=%+v err=%v", c1, err)
	}
	c2, err := f.s.ParseCandidate("agy:gemini-2.5-pro@base-v2.md")
	if err != nil || c2.Provider != "antigravity" || c2.Model != "gemini-2.5-pro" || !strings.HasSuffix(c2.Identity, "base-v2.md") {
		t.Fatalf("c2=%+v err=%v", c2, err)
	}
	if _, err := f.s.ParseCandidate("unknown:foo"); err == nil {
		t.Fatal("expected unsupported provider error")
	}

	// 验证候选级闸门触发中断/暂停保护
	smp := f.importForward([]map[string]any{
		node("A", 1000, "你们觉得呢"),
		node("her", 2000, "我觉得不错"),
	})
	f.s.Approve(f.ctx, smp)
	if _, err := f.s.Point(f.ctx, smp, 2, false); err != nil {
		t.Fatal(err)
	}
	r := f.s.run
	r.CandidateGate = func(_ context.Context, provider string) string {
		if provider == "antigravity" {
			return "驱动 antigravity 状态 auth_failed"
		}
		return ""
	}
	f.s.SetRuntime(r)
	if _, err := f.s.StartRun(f.ctx, []string{smp}, []string{"sonnet", "antigravity:gemini-2.5-pro"}, nil, RunOptions{Digest: "off"}); err != nil {
		t.Fatal(err)
	}
	f.s.Wait()
	runs, _ := store.List[store.ReplayRun](f.ctx, f.db, "", 0, "")
	if len(runs) != 1 || runs[0].State != "interrupted" || !strings.Contains(runs[0].Reason, "antigravity") {
		t.Fatalf("expected interrupted due to antigravity candidate gate, got %+v", runs)
	}
}
