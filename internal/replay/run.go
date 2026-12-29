package replay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/digest"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/tools/history"
	toolmedia "github.com/kissnab/claude_bridge/internal/tools/media"
	toolmemory "github.com/kissnab/claude_bridge/internal/tools/memory"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// Brain 是 05 的运行器。
type Brain interface {
	Run(ctx context.Context, spec brain.RunSpec) brain.Result
}

type RunnerFactory func(configDir, attemptRoot, workDir, gatewayURL string, toolTimeout time.Duration) Brain

// Binding freezes connection settings, credentials and vision policy at admission.
type Binding struct {
	Runner RunnerFactory
	SupportsVision func(provider, model string) bool
	WindowFence func(string) func(context.Context, *store.Tx) bool
}

// Runtime 是回放需要的正式空间的接口：都是只读的，或者只能在“回放”额度范围内写（00 §9.1）。
type Runtime struct {
	Bind func() Binding
	Identity       core.Identity // 正式的身份：只用于 from-chat 判断哪个是她
	IdentityPath   string        // 基础身份；候选没指定版本时用它在运行开始时的快照
	Ledger         *usage.Ledger
	Reg            *brain.Registry
	ActiveProvider func() string
	DigestTarget func() (string, string)
	DigestProvider string
	DigestModel    string
	// Runner 为一个候选创建运行器：独立的配置目录（T-35）、尝试目录和网关地址。
	Runner func(configDir, attemptRoot, workDir, gatewayURL string, toolTimeout time.Duration) Brain
	// Gate 是闸门（03 §4.2）：读取正式空间的大脑状态和 Pro 窗口，只读。不能运行时返回原因。
	Gate          func(ctx context.Context) string
	CandidateGate func(ctx context.Context, provider string) string // 按候选驱动检查状态与限额窗口
	GateEvery     time.Duration                                    // 闸门不通过时多久再看一次
	// FixGate / FixGateFor 是格式校正之前的检查（03 §5.1）：全局暂停或大脑不健康时不校正，这一次按基础设施阻断处理。
	FixGate          func(ctx context.Context) error
	FixGateFor       func(ctx context.Context, provider string) error
	SupportsVision   func(provider, model string) bool // 按候选实际驱动和模型判定是否开放看图（IMG-02、IMG-03）
	MediaMaxEdge     int
	MediaJPEGQuality int
	Ctx              ctxbuild.Config
}

// SetRuntime 设置回放的运行环境。
func (s *Service) SetRuntime(r Runtime) {
	if r.GateEvery == 0 {
		r.GateEvery = time.Minute
	}
	s.run = r
}

// 回放空间中的身份：她是一个合成的号码，没有维护者（11 §3.6）。
var (
	spaceIdentity = core.Identity{SelfQQ: 1}
	spaceChat     = core.GroupChat(1)
)

const replayKind = "replay_chat"

// Candidate 是一组候选配置（11 §5.1）：驱动、模型和基础身份的版本。
type Candidate struct {
	Name     string
	Provider string
	Model    string
	Identity string // 基础身份文件；为空时用运行开始时的快照
	NoDigest bool   // 不带积压概要（04 §4.7.8 的有无比较）
}

// RunOptions 是一次回放的选项（04 §4.7.8）。
type RunOptions struct {
	Digest  string // on（默认）、off、both：both 时每个候选各跑两次，不带概要的候选名加 -nodigest
	Backlog bool   // 把截止位置之前的全部样例消息作为本次范围（模拟她一直没看），用来测积压
}

var modelAlias = map[string]string{"opus": "claude-opus-5-5", "sonnet": "claude-sonnet-5-5", "haiku": "claude-haiku-5-5"}

func normalizeProvider(p string) string {
	switch p {
	case "", "claude":
		return "claude"
	case "agy", "antigravity":
		return "antigravity"
	default:
		return p
	}
}

// ParseCandidate 解析 [<provider>:]<模型>[@<身份文件>]：claude 的模型可以是 opus、sonnet、haiku 或完整模型名；身份文件在基础身份所在的目录中。
// 支持命名 API 端点（如 api:deepseek:deepseek-chat、api:local:qwen2.5:14b@alt.md）以及既有 CLI 写法。
func (s *Service) ParseCandidate(spec string) (Candidate, error) {
	left, ident, _ := strings.Cut(spec, "@")
	prov, modelSpec, hasProv := s.splitProviderModel(left)
	if !hasProv {
		prov, modelSpec = "claude", left
	} else {
		prov = normalizeProvider(prov)
	}
	c := Candidate{Name: spec, Provider: prov, Model: modelSpec}
	if prov == "claude" {
		if full, ok := modelAlias[modelSpec]; ok {
			c.Model = full
		}
		if !strings.HasPrefix(c.Model, "claude-") {
			return c, fmt.Errorf("不认识的模型 %q", modelSpec)
		}
	} else {
		if prov != "antigravity" && (s.run.Reg == nil || func() bool { _, ok := s.run.Reg.Get(prov); return !ok }()) {
			return c, fmt.Errorf("不支持的驱动 %q", prov)
		}
		if c.Model == "" {
			return c, fmt.Errorf("模型不能为空 %q", spec)
		}
	}
	if s.run.Reg != nil {
		if _, ok := s.run.Reg.Get(prov); !ok {
			return c, fmt.Errorf("驱动 %s 未注册", prov)
		}
	}
	if ident != "" {
		if strings.Contains(ident, "/") || strings.Contains(ident, "..") {
			return c, errors.New("身份文件只写文件名，放在基础身份所在的目录")
		}
		c.Identity = filepath.Join(filepath.Dir(s.run.IdentityPath), ident)
		if _, err := os.Stat(c.Identity); err != nil {
			return c, fmt.Errorf("找不到身份文件 %s", ident)
		}
	}
	return c, nil
}

// splitProviderModel 优先按已注册的完整驱动名匹配 "<provider>:<model>" 前缀（按长度降序避免前缀歧义），
// 保留模型名本身包含的冒号；未命中时对 "api:<ep>:<model>" 按两段冒号识别驱动名，其余回退首个冒号。
func (s *Service) splitProviderModel(left string) (prov, model string, hasProv bool) {
	if s.run.Reg != nil {
		names := append([]string(nil), s.run.Reg.Names()...)
		sort.Slice(names, func(i, j int) bool {
			if len(names[i]) != len(names[j]) {
				return len(names[i]) > len(names[j])
			}
			return names[i] < names[j]
		})
		for _, name := range names {
			if rest, ok := strings.CutPrefix(left, name+":"); ok {
				return name, rest, true
			}
		}
	}
	if afterAPI, ok := strings.CutPrefix(left, "api:"); ok {
		if ep, rest, ok2 := strings.Cut(afterAPI, ":"); ok2 && ep != "" {
			return "api:" + ep, rest, true
		}
	}
	return strings.Cut(left, ":")
}

type point struct {
	smp  store.Sample
	seq  int
	kind string
}

// Start 开始一次回放运行（bridge ctl replay run）。样例必须已确认，内容和确认时相同；在后台按判断点依次执行，返回运行编号。
func (s *Service) StartRun(ctx context.Context, samples []string, cands []string, only []string, opt RunOptions) (string, error) {
	if (s.run.Runner == nil && s.run.Bind == nil) || s.run.Ledger == nil {
		return "", errors.New("回放的运行环境没有设置")
	}
	var cs []Candidate
	for _, c := range cands {
		cd, err := s.ParseCandidate(c)
		if err != nil {
			return "", err
		}
		switch opt.Digest {
		case "", "on":
			cs = append(cs, cd)
		case "off":
			cd.NoDigest = true
			cs = append(cs, cd)
		case "both":
			nd := cd
			nd.Name, nd.NoDigest = cd.Name+"-nodigest", true
			cs = append(cs, cd, nd)
		default:
			return "", errors.New("--digest 只能是 on、off 或 both")
		}
	}
	if len(cs) == 0 {
		return "", errors.New("至少要一个候选")
	}
	want := map[string]bool{}
	for _, p := range only {
		want[p] = true
	}
	var pts []point
	for _, id := range samples {
		smp, err := s.sample(ctx, id)
		if err != nil {
			return "", err
		}
		if smp.State != StateApproved {
			_ = s.db.Write(ctx, func(tx *store.Tx) error {
				return s.decide(ctx, tx, "sample", id, "refused", "REPLAY_NOT_APPROVED", nil)
			})
			return "", fmt.Errorf("样例 %s 还没有确认（%s），不能回放", id, smp.State) // AC-11-05
		}
		msgs, err := store.List[store.SampleMessage](ctx, s.db, "seq", 0, "smp_id = ?", id)
		if err != nil {
			return "", err
		}
		if contentHash(msgs) != smp.ContentHash {
			_ = s.db.Write(ctx, func(tx *store.Tx) error {
				return s.decide(ctx, tx, "sample", id, "refused", "REPLAY_STATE_MISMATCH", map[string]any{"why": "sample_changed"})
			})
			return "", fmt.Errorf("样例 %s 在确认之后被改动过，不能回放（REPLAY_STATE_MISMATCH）", id) // AC-11-25
		}
		ps, err := store.List[store.SamplePoint](ctx, s.db, "seq", 0, "smp_id = ?", id)
		if err != nil {
			return "", err
		}
		for _, p := range ps {
			if len(want) == 0 || want[id+":"+strconv.Itoa(p.Seq)] {
				pts = append(pts, point{smp, p.Seq, p.Kind})
			}
		}
	}
	if len(pts) == 0 {
		return "", errors.New("没有判断点")
	}
	identSnap, err := os.ReadFile(s.run.IdentityPath)
	if err != nil {
		return "", fmt.Errorf("读取基础身份：%w", err)
	}
	rpl := core.NewID("rpl")
	dir := filepath.Join(s.dir, "replay", rpl)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	snap := filepath.Join(dir, "identity.md") // 运行开始时的快照，没有指定版本的候选都用它
	if err := os.WriteFile(snap, identSnap, 0o600); err != nil {
		return "", err
	}
	for i := range cs {
		if cs[i].Identity == "" {
			cs[i].Identity = snap
		}
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if err := store.Insert(ctx, tx, &store.ReplayRun{ID: rpl, Samples: strings.Join(samples, ","), Candidates: strings.Join(names, ","), State: "running", StartedAt: s.clock.Now()}); err != nil {
			return err
		}
		for _, p := range pts {
			for _, c := range cs {
				if err := store.Insert(ctx, tx, &store.ReplayItem{RplID: rpl, SmpID: p.smp.ID, Seq: p.seq, Candidate: c.Name, State: "pending"}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	digestProv, digestModel := s.digestSpec()
	s.runs.Add(1)
	go func() {
		defer s.runs.Done()
		s.execute(ctx, rpl, dir, pts, cs, opt, digestProv, digestModel)
	}()
	return fmt.Sprintf("回放 %s：%d 个判断点 × %d 个候选，在后台依次执行。完成后用 replay export / report 查看", rpl, len(pts), len(cs)), nil
}

func (s *Service) digestSpec() (string, string) {
	if s.run.DigestTarget != nil {
		return s.run.DigestTarget()
	}
	p := s.run.DigestProvider
	if p == "" && s.run.ActiveProvider != nil {
		p = normalizeProvider(s.run.ActiveProvider())
	}
	if p == "" {
		p = "claude"
	}
	m := s.run.DigestModel
	if m == "" {
		m = "claude-haiku-5-5"
	}
	return p, m
}

// Wait 等待后台的回放结束（测试用）。
func (s *Service) Wait() { s.runs.Wait() }

func (s *Service) setRun(ctx context.Context, rpl, state, reason string) {
	set := map[string]any{"state": state, "reason": reason}
	if state == "done" || state == "failed" || state == "interrupted" {
		set["ended_at"] = store.Ms(s.clock.Now())
	}
	_ = s.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		_, err := store.Update[store.ReplayRun](ctx, tx, set, "rpl_id = ?", rpl)
		return err
	})
}

// Recover 在启动时把中断的回放标为 interrupted（它们的回放空间不再继续）。
func (s *Service) Recover(ctx context.Context) error {
	return s.db.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.ReplayRun](ctx, tx, map[string]any{"state": "interrupted", "ended_at": store.Ms(s.clock.Now())}, "state IN ?", []string{"running", "paused"})
		return err
	})
}

// 基础设施的阻断：不算候选的失败，回放暂停，恢复后重跑这个判断点（11 §5.3）。
var infraClasses = map[brain.ErrorClass]bool{brain.ErrGated: true, brain.ErrProxyUnavailable: true, brain.ErrAuth: true, brain.ErrRateLimited: true, brain.ErrConfig: true,
	brain.ErrMCPUnavailable: true, brain.ErrSpawnFailed: true, brain.ErrDeliveryRecordFailed: true}

const infraRetries = 3

func (s *Service) execute(ctx context.Context, rpl, dir string, pts []point, cs []Candidate, opt RunOptions, digestProv, digestModel string) {
	for _, p := range pts {
		items, stop := s.runPoint(ctx, rpl, dir, p, cs, opt, digestProv, digestModel)
		if stop != "" {
			// 停止或基础设施持续阻断：没完成的候选保持 pending，不算候选的失败（11 §5.3，评审 C-10）；需要时重新运行
			s.setRun(ctx, rpl, "interrupted", stop)
			return
		}
		for i, it := range items {
			s.saveItem(ctx, rpl, p, cs[i], it)
		}
		s.setRun(ctx, rpl, "running", "")
	}
	s.setRun(ctx, rpl, "done", "")
}

// pointState 是一个判断点跨重试保留的东西：已经完成的候选不重跑，概要定下来之后不再变。
type pointState struct {
	done        map[string]store.ReplayItem
	base        string
	seed        *store.ChatDigest // 这个判断点固定的概要；nil 并且 digestTried 表示统一不带
	digestTried bool
}

// runPoint 运行一个判断点上的所有候选，包括基础设施阻断后的重试。stop 不为空表示整个回放应该停下（原因写给维护者）。
func (s *Service) runPoint(ctx context.Context, rpl, dir string, p point, cs []Candidate, opt RunOptions, digestProv, digestModel string) ([]store.ReplayItem, string) {
	st := &pointState{done: map[string]store.ReplayItem{}}
	for try := 0; ; try++ {
		if !s.waitGate(ctx, rpl) {
			return nil, "shutdown"
		}
		infra := s.pointOnce(ctx, rpl, dir, p, cs, opt, digestProv, digestModel, st)
		if infra == "" {
			items := make([]store.ReplayItem, len(cs))
			for i, c := range cs {
				items[i] = st.done[c.Name]
			}
			return items, ""
		}
		if ctx.Err() != nil {
			return nil, "shutdown"
		}
		if try >= infraRetries {
			return nil, infra + "（重试 " + strconv.Itoa(infraRetries) + " 次仍不行）"
		}
		s.setRun(ctx, rpl, "paused", infra)
		select {
		case <-ctx.Done():
			return nil, "shutdown"
		case <-time.After(s.run.GateEvery * 10):
		}
	}
}

// pointOnce 走一遍判断点（04 §4.7.8）：先为所有还没完成的候选建空间、取舍并取得主运行预留，
// 再用剩余额度定下这个判断点的概要（生成一次，其他候选用同一份；生成不了就统一不带），最后逐个运行。
// 返回不为空表示基础设施阻断，稍后重试；已经完成的候选留在 st.done 中。
func (s *Service) pointOnce(ctx context.Context, rpl, dir string, p point, cs []Candidate, opt RunOptions, digestProv, digestModel string, st *pointState) string {
	var prs []*prepared
	defer func() {
		for _, pr := range prs {
			pr.release(ctx)
		}
	}()
	for _, c := range cs {
		if _, ok := st.done[c.Name]; ok {
			continue
		}
		pr, infra := s.prepare(ctx, rpl, dir, p, c, opt, digestProv, digestModel, st)
		if pr != nil {
			prs = append(prs, pr)
		}
		if infra != "" {
			return infra
		}
	}
	for _, pr := range prs {
		if pr.final || pr.c.NoDigest || !pr.plan.NeedDigest {
			continue
		}
		if st.seed != nil {
			if err := pr.b.SeedDigest(ctx, *st.seed); err != nil {
				return "回放空间写入失败"
			}
		} else if st.digestTried {
			continue // 这个判断点已经定下不带概要
		}
		_, err := pr.b.Digest(ctx, pr.plan, string(usage.ScopeReplay))
		var de *ctxbuild.DigestError
		if errors.As(err, &de) && de.Shared != "" {
			return "基础设施：" + string(de.Shared)
		}
		if ctx.Err() != nil {
			return "shutdown"
		}
		st.digestTried = true
		if st.seed == nil {
			st.seed = pr.plan.DigestRow()
		}
	}
	for _, pr := range prs {
		if pr.final {
			st.done[pr.c.Name] = pr.it
			continue
		}
		it, infra := s.finish(ctx, dir, pr)
		if infra != "" {
			return infra
		}
		st.done[pr.c.Name] = it
	}
	return ""
}

// saveItem 记下一个判断点上一个候选的结果。
func (s *Service) saveItem(ctx context.Context, rpl string, p point, c Candidate, it store.ReplayItem) {
	err := s.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		if _, err := store.Delete[store.ReplayItem](ctx, tx, "rpl_id = ? AND smp_id = ? AND seq = ? AND candidate = ?", rpl, p.smp.ID, p.seq, c.Name); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &it); err != nil {
			return err
		}
		switch it.State {
		case "failed":
			return s.decide(ctx, tx, "replay", rpl, "failed", "REPLAY_POINT_FAILED", map[string]any{"point": p.seq, "candidate": c.Name, "class": it.ErrorClass})
		case "mismatch":
			return s.decide(ctx, tx, "replay", rpl, "mismatch", "REPLAY_STATE_MISMATCH", map[string]any{"point": p.seq, "candidate": c.Name})
		}
		return nil
	})
	if err != nil {
		s.log.Error("记录回放结果失败", "rpl", rpl, "err", err)
	}
}

// waitGate 等到闸门通过（03 §4.2：Pro 0.6 起暂停回放；大脑不健康时等待）。ctx 结束时返回 false。
func (s *Service) waitGate(ctx context.Context, rpl string) bool {
	for {
		why := ""
		if s.run.Gate != nil {
			why = s.run.Gate(ctx)
		}
		if why == "" {
			return true
		}
		s.setRun(ctx, rpl, "paused", why)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(s.run.GateEvery):
		}
	}
}

// space 是一个判断点、一个候选的回放空间。
type space struct {
	dir         string
	db          *store.DB
	at          time.Time // 判断点的时间
	cut         int64     // 截止位置（回放空间中的 msg_seq）
	mediaSource *replayMediaSource
}

// build 建立回放空间（11 §5.2）：新建的空库，只装入截止位置之前的样例消息（11 §3.6），关系网快照中只有虚拟群的说明。
func (s *Service) build(ctx context.Context, dir string, p point) (*space, string, error) {
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(filepath.Join(dir, "relations", "groups"), 0o700); err != nil {
		return nil, "", err
	}
	note := s.cfg.GroupNote
	if p.smp.Source == "chat" {
		note = s.cfg.ChatNote
	}
	if err := os.WriteFile(filepath.Join(dir, "relations", "groups", "1.md"), []byte("---\n---\n"+note+"\n"), 0o600); err != nil {
		return nil, "", err
	}
	db, err := store.Open(ctx, filepath.Join(dir, "space.db"))
	if err != nil {
		return nil, "", err
	}
	msgs, err := store.List[store.SampleMessage](ctx, s.db, "seq", 0, "smp_id = ? AND seq <= ?", p.smp.ID, p.seq)
	if err != nil {
		db.Close()
		return nil, "", err
	}
	// V-C02：先从截止点以内的消息收集去重 SHA，只为截止点以内实际引用的媒体建快照，绝不复制未来消息独有的原图
	neededSHAs := make(map[string]bool)
	for _, m := range msgs {
		for _, sg := range m.Segments {
			if sg.Type == "image" {
				if sha, ok := sg.Data["sha256"].(string); ok && sha != "" {
					neededSHAs[sha] = true
				}
			}
		}
	}
	// 按复合主键 (smp_id, sha256) 预载样例媒体文件表并校验 SHA 后快照到独立空间目录（IMG-02、V-C02）
	sampleMedRows, err := store.List[store.SampleMedia](ctx, s.db, "", 0, "smp_id = ?", p.smp.ID)
	if err != nil {
		db.Close()
		return nil, "", err
	}
	sampleMediaBySHA := make(map[string]string, len(neededSHAs))
	sampleMediaDir := filepath.Join(s.dir, "samples", p.smp.ID, "media")
	spaceMediaDir := filepath.Join(dir, "media")
	for _, sm := range sampleMedRows {
		if sm.SHA256 == "" || sm.Name == "" || !neededSHAs[sm.SHA256] {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(sampleMediaDir, sm.Name))
		if rerr != nil {
			continue
		}
		sumB := sha256.Sum256(raw)
		if hex.EncodeToString(sumB[:]) != sm.SHA256 {
			continue
		}
		if err := os.MkdirAll(spaceMediaDir, 0o700); err != nil {
			db.Close()
			return nil, "", err
		}
		snapPath := filepath.Join(spaceMediaDir, sm.Name)
		if err := os.WriteFile(snapPath, raw, 0o600); err != nil {
			db.Close()
			return nil, "", err
		}
		sampleMediaBySHA[sm.SHA256] = snapPath
	}
	mediaFiles := make(map[media.RefKey]string)
	mediaDigest := make(map[media.RefKey]string) // 纳入共同基线哈希（V-C02）：sha256 或 "missing"
	sp := &space{
		dir: dir,
		db:  db,
		mediaSource: &replayMediaSource{
			db:          db,
			files:       mediaFiles,
			maxEdge:     s.run.MediaMaxEdge,
			jpegQuality: s.run.MediaJPEGQuality,
		},
	}
	seqOf := map[int]int64{}
	err = db.Write(ctx, func(tx *store.Tx) error {
		if _, err := tx.EnsureChat(ctx, spaceChat, core.ChatGroup, "", msgs[0].At); err != nil {
			return err
		}
		for _, m := range msgs {
			sm := store.Message{Chat: spaceChat, PlatformID: "s" + strconv.Itoa(m.Seq), Origin: "replay", Kind: core.KindChat, PlatformTime: m.At, ReceivedAt: m.At}
			switch m.Speaker {
			case "self", "account":
				sm.Sender, sm.FromSelf = core.QQPerson(spaceIdentity.SelfQQ), true
			default:
				sm.Sender, sm.SenderName = core.PersonKey("replay:"+m.Alias), m.Alias
				if err := tx.TouchPerson(ctx, sm.Sender, m.Alias, nil, m.At); err != nil {
					return err
				}
			}
			var text strings.Builder
			msgImgs := map[int]string{}    // segIdx -> snapshot file path ("" 表示缺失)
			msgImgSHAs := map[int]string{} // segIdx -> verified sha256 或 "missing"
			for segIdx, sg := range m.Segments {
				switch sg.Type {
				case "at":
					if sg.Data["self"] == true {
						sm.Segments = append(sm.Segments, core.Segment{Type: "at", Data: map[string]any{"person": string(core.QQPerson(spaceIdentity.SelfQQ))}})
					} else {
						al := fmt.Sprint(sg.Data["alias"])
						if err := tx.TouchPerson(ctx, core.PersonKey("replay:"+al), al, nil, m.At); err != nil {
							return err
						}
						sm.Segments = append(sm.Segments, core.Segment{Type: "at", Data: map[string]any{"person": "replay:" + al}})
					}
				case "reply":
					if q, ok := sg.Data["seq"]; ok {
						qs, _ := strconv.Atoi(fmt.Sprint(q))
						sm.ReplyToSeq = seqOf[qs]
					}
					sm.Segments = append(sm.Segments, core.Segment{Type: "reply", Data: map[string]any{}})
				case "image":
					sha := ""
					if v, ok := sg.Data["sha256"].(string); ok {
						sha = v
					}
					snapPath := sampleMediaBySHA[sha]
					msgImgs[segIdx] = snapPath
					if snapPath != "" {
						msgImgSHAs[segIdx] = sha
					} else {
						msgImgSHAs[segIdx] = "missing"
					}
					// 保留表情包 summary/emoji_id 供渲染，不放路径（IMG-02、V-C06）
					imgData := map[string]any{}
					if v, ok := sg.Data["summary"].(string); ok && v != "" {
						imgData["summary"] = v
					}
					if v, ok := sg.Data["emoji_id"]; ok && v != nil && fmt.Sprint(v) != "" {
						imgData["emoji_id"] = v
					}
					sm.Segments = append(sm.Segments, core.Segment{Type: "image", Data: imgData})
				default:
					sm.Segments = append(sm.Segments, sg)
					if t, ok := sg.Data["text"].(string); ok {
						text.WriteString(t)
					}
				}
			}
			sm.Text = text.String()
			for _, sig := range strings.Split(m.Signals, ",") {
				switch sig {
				case "at_me":
					sm.AtMe = true
				case "reply_to_me":
					sm.ReplyToMe = true
				case "name_mention":
					sm.NameMention = true
				}
			}
			if m.Speaker == "self" { // 关联到一条合成的、已发出的待发消息，04 按 role="self" 渲染
				out := store.Outbox{ID: core.NewID("out"), Source: "reply", Chat: spaceChat, Kind: "text", Text: sm.Text, State: store.OutSent,
					PublishedAt: m.At, SentAt: m.At, ExpiresAt: m.At}
				if err := store.Insert(ctx, tx, &out); err != nil {
					return err
				}
				sm.OutID = out.ID
			}
			seq, _, err := tx.InsertMessage(ctx, sm)
			if err != nil {
				return err
			}
			seqOf[m.Seq] = seq
			for segIdx, path := range msgImgs {
				k := media.RefKey{Seq: seq, SegIdx: segIdx}
				mediaFiles[k] = path
				mediaDigest[k] = msgImgSHAs[segIdx]
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, "", err
	}
	sp.at, sp.cut = msgs[len(msgs)-1].At, seqOf[p.seq]
	// M-C07：只读快照复制正式库中的记忆版本链到隔离回放库（只读 s.db，绝不写正式库），
	// 供回放按 CutoffPublishedAt 还原判断点前后版本并隔离执行写入与授权。
	if err := s.copyMemorySnapshot(ctx, db); err != nil {
		db.Close()
		return nil, "", err
	}
	// 共同基线哈希（11 §5.2）：回放空间中的消息、关系网快照（群说明）、样例的内容
	h := sha256.New()
	all, err := store.List[store.Message](ctx, db, "msg_seq", 0, "")
	if err != nil {
		db.Close()
		return nil, "", err
	}
	for _, m := range all {
		b, _ := json.Marshal([]any{m.Seq, m.Sender, m.FromSelf, m.OutID != "", m.Segments, m.ReplyToSeq, m.AtMe, m.ReplyToMe, m.NameMention, m.PlatformTime.UnixMilli()})
		h.Write(b)
	}
	// V-C02：将本次实际映射的可见图片段位、已校验 SHA 及缺失状态纳入共同基线哈希
	mKeys := make([]media.RefKey, 0, len(mediaDigest))
	for k := range mediaDigest {
		mKeys = append(mKeys, k)
	}
	sort.Slice(mKeys, func(i, j int) bool {
		if mKeys[i].Seq != mKeys[j].Seq {
			return mKeys[i].Seq < mKeys[j].Seq
		}
		return mKeys[i].SegIdx < mKeys[j].SegIdx
	})
	for _, k := range mKeys {
		b, _ := json.Marshal([]any{"media", k.Seq, k.SegIdx, mediaDigest[k]})
		h.Write(b)
	}
	h.Write([]byte(note))
	h.Write([]byte(p.smp.ContentHash))
	return sp, hex.EncodeToString(h.Sum(nil)), nil
}

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// one 运行一个判断点上的一个候选。返回结果；infra 不为空表示基础设施阻断（不算失败，稍后重跑）。
// prepared 是一个候选在一个判断点上准备好的状态：空间、取舍和主运行的预留。
type prepared struct {
	from     int64
	triggers []int64
	binding Binding
	digestRegistry *brain.Registry
	vision bool
	c       Candidate
	it      store.ReplayItem
	final   bool // 准备阶段就有了结论（空间建不起来、基线不一致、组装出错）
	cdir    string
	sp      *space
	b       *ctxbuild.Builder
	mem     *memory.Service
	plan    *ctxbuild.Plan
	sys     []byte
	tracker *usage.Tracker
	settled bool
}

// release 关闭空间；预留还没结算（主运行没有启动）时结算以释放。
func (pr *prepared) release(ctx context.Context) {
	if pr.tracker != nil && !pr.settled {
		_ = pr.tracker.Settle(context.WithoutCancel(ctx))
		pr.settled = true
	}
	if pr.digestRegistry != nil {
		_ = pr.digestRegistry.Close()
		pr.digestRegistry = nil
	}
	if pr.sp != nil {
		pr.sp.db.Close()
		pr.sp = nil
	}
}

// prepare 建回放空间、取舍、取得主运行预留。infra 不为空表示基础设施阻断。
func (s *Service) prepare(ctx context.Context, rpl, dir string, p point, c Candidate, opt RunOptions, digestProv, digestModel string, st *pointState) (*prepared, string) {
	pr := &prepared{c: c, it: store.ReplayItem{RplID: rpl, SmpID: p.smp.ID, Seq: p.seq, Candidate: c.Name, State: "failed"}}
	pr.binding = Binding{Runner: s.run.Runner, SupportsVision: s.run.SupportsVision}
	if s.run.Bind != nil {
		pr.binding = s.run.Bind()
	}
	if s.run.CandidateGate != nil {
		if why := s.run.CandidateGate(ctx, c.Provider); why != "" {
			return pr, why
		}
	}
	pr.cdir = filepath.Join(dir, fmt.Sprintf("%s-%d", p.smp.ID, p.seq), safeName(c.Name))
	sp, h, err := s.build(ctx, pr.cdir, p)
	if err != nil {
		s.log.Error("建立回放空间失败", "rpl", rpl, "err", err)
		pr.it.ErrorClass, pr.final = "space", true
		return pr, ""
	}
	pr.sp = sp
	pr.it.BaseHash = h
	if st.base == "" {
		st.base = h
	} else if st.base != h { // 同一判断点的候选初始状态必须相同（AC-11-07）
		pr.it.State, pr.final = "mismatch", true
		return pr, ""
	}
	ccfg := s.run.Ctx
	ccfg.IdentityPath = c.Identity
	spClock := fixedClock{sp.at.Add(time.Minute)}
	pr.mem = memory.New(sp.db, memory.DefaultConfig(), nil, spClock, s.log)
	pr.b = ctxbuild.New(sp.db, ccfg, spaceIdentity, spClock)
	pr.b.SetRelations(relations.New(filepath.Join(pr.cdir, "relations"), nil, nil))
	pr.b.SetMediaStatus(sp.mediaSource)
	pr.b.SetMemory(pr.mem)
	pr.vision = pr.binding.SupportsVision != nil && pr.binding.SupportsVision(c.Provider, c.Model)
	visionEnabled := pr.vision
	if !c.NoDigest {
		// 概要用冻结驱动的配置目录；运行记录写在回放空间里，用量只在“回放”范围
		dr := pr.binding.Runner(filepath.Join(dir, safeName(digestProv), "_digest"), filepath.Join(pr.cdir, "wakes"), filepath.Join(pr.cdir, "ws"), "", 0)
		if eng, ok := dr.(*brain.Engine); ok && s.run.Bind != nil {
			pr.digestRegistry = eng.Registry()
		}
		pr.b.SetDigester(digest.New(sp.db, dr, s.run.Ledger, digest.DefaultConfig(), nil, s.log))
	}
	sys, _, parts, err := pr.b.SystemFor(visionEnabled)
	if err != nil {
		pr.it.ErrorClass = "config"
		return pr, "身份文件不可用"
	}
	pr.sys = sys
	ph, _ := json.Marshal(map[string]any{"provider": c.Provider, "model": c.Model, "parts": parts})
	ch := sha256.Sum256(ph)
	pr.it.CandHash = hex.EncodeToString(ch[:])
	pr.it.AttID = core.NewID("att")
	var trig []int64
	if p.kind == "mention" {
		trig = []int64{sp.cut}
	}
	from := max(0, sp.cut-int64(s.cfg.NewMessages))
	if opt.Backlog {
		from = 0
	}
	var binding ctxbuild.DigestBinding
	if pr.binding.WindowFence != nil {
		binding.WindowFence = pr.binding.WindowFence(digestProv)
	}
	pr.from, pr.triggers = from, trig
	pr.plan, err = pr.b.Plan(ctx, ctxbuild.BuildSpec{DigestBinding: binding, Att: pr.it.AttID, Ses: "ses_replay", NewSession: true, Provider: digestProv, DigestModel: digestModel, Chat: spaceChat, Kind: replayKind,
		FromSeq: from, ToSeq: sp.cut, Triggers: trig, VisionEnabled: visionEnabled,
		Cutoff: sp.cut, CutoffTime: sp.at, CutoffPublishedAt: core.Millis(sp.at)})
	if err != nil {
		pr.it.ErrorClass, pr.final = "ctx", true
		return pr, ""
	}
	// 用量：正式账本的受限接口，只在“回放”额度范围内（00 §9.1）。在概要之前预留
	pr.tracker, err = s.run.Ledger.BeginFor(ctx, c.Provider, pr.it.AttID, usage.ScopeReplay, pr.plan.EstTokens+int64(len(sys)/2)+500, true)
	if err != nil {
		pr.tracker = nil
		return pr, "回放额度不足"
	}
	if pr.binding.WindowFence != nil {
		pr.tracker.WindowFence = pr.binding.WindowFence(c.Provider)
	}
	return pr, ""
}

// finish 成文并运行一个准备好的候选。返回结果；infra 不为空表示基础设施阻断（不算失败，稍后重跑）。
func (s *Service) finish(ctx context.Context, dir string, pr *prepared) (store.ReplayItem, string) {
	it, c, sp, b, tracker := pr.it, pr.c, pr.sp, pr.b, pr.tracker
	att, ses := it.AttID, "ses_replay"
	built, err := b.Compose(ctx, pr.plan)
	if err != nil {
		it.ErrorClass = "ctx"
		return it, ""
	}
	if row := pr.plan.DigestRow(); row != nil && strings.Contains(string(built.Prompt), "<digest ") {
		dh := sha256.Sum256([]byte(row.Text))
		it.DigestHash = hex.EncodeToString(dh[:])
		bh := sha256.Sum256([]byte(it.BaseHash + it.DigestHash)) // 概要是共同基线的一部分（11 §5.2）
		it.BaseHash = hex.EncodeToString(bh[:])
	}
	// 工具：回放空间自己的网关，查的是回放空间（截止位置之后的消息不存在）；按候选视觉能力决定是否开放 view_image（IMG-02）
	// 同时接入回放库自己的记忆服务与隔离批次（M-C07 / AC-7），所有写入与授权仅落在回放库，正式库零变更。
	visionEnabled := pr.vision
	batID := core.NewID("bat")
	_ = sp.db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Batch{ID: batID, AttID: att, State: "open", CreatedAt: sp.at})
	})
	gw := gateway.New(sp.db, fixedClock{sp.at.Add(time.Minute)}, s.log)
	gw.Register(history.Provider{S: b, Kinds: []string{replayKind}})
	allowedTools := []string{"history_search"}
	if pr.mem != nil {
		gw.Register(toolmemory.Provider{Svc: pr.mem, Kinds: []string{replayKind}})
		allowedTools = append(allowedTools, "memory_search", "memory_save", "memory_grant_request", "memory_grant_confirm", "memory_grant_revoke", "note_save")
	}
	if visionEnabled && sp.mediaSource != nil {
		gw.Register(toolmedia.Provider{V: sp.mediaSource, Kinds: []string{replayKind}})
		allowedTools = append(allowedTools, "view_image")
	}
	ln, url, err := gw.Listen("127.0.0.1:0")
	if err != nil {
		return it, "网关无法监听"
	}
	gctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() { _ = gw.Serve(gctx, ln) }()
	replayAud := buildReplayAudience(ctx, sp.db, ses, pr.from, sp.cut, sp.at, pr.triggers)
	var commitMemTx gateway.TxMemoryCommitter
	if pr.mem != nil {
		commitMemTx = func(ctx context.Context, tx *store.Tx, sesID, attID string, a visibility.Audience, bID string, delivered []gateway.DeliveredMemory, now time.Time) error {
			ms := make([]memory.DeliveredMemory, len(delivered))
			for i, d := range delivered {
				ms[i] = memory.DeliveredMemory{MemID: d.MemID, VerID: d.VerID, FullContent: d.FullContent, IsPrivateInjection: d.IsPrivateInjection}
			}
			if err := pr.mem.CommitDeliveredMemoriesTx(ctx, tx, sesID, attID, a, bID, ms, now); err != nil {
				if errors.Is(err, memory.ErrVisibilityDenied) {
					return fmt.Errorf("%w: %v", gateway.ErrMemoryVisibilityDenied, err)
				}
				return err
			}
			return nil
		}
	}
	tok, tools := gw.Open(gateway.OpenSpec{
		Att: att, Wak: "replay", Ses: ses, BatID: batID, Manifest: built.ManifestID, Chat: spaceChat, Kind: replayKind,
		Allowed: allowedTools, MaxCalls: 4, Usage: tracker, VisionEnabled: visionEnabled,
		Audience:         replayAud,
		CanWriteBatch:    true,
		WriteFence:       memory.DefaultWriteFence(batID),
		RollbackToolCall: memory.RollbackToolCallTx,
		CommitMemoriesTx: commitMemTx,
	})
	defer gw.Close(att)
	beforeFix := s.run.FixGate
	if s.run.FixGateFor != nil {
		prov := c.Provider
		beforeFix = func(ctx context.Context) error { return s.run.FixGateFor(ctx, prov) }
	}
	candConfigDir := filepath.Join(dir, safeName(c.Provider), safeName(c.Name))
	wsDir := filepath.Join(pr.cdir, "ws")
	runner := pr.binding.Runner(candConfigDir, filepath.Join(pr.cdir, "wakes"), wsDir, url, gw.MaxTimeout())
	if eng, ok := runner.(*brain.Engine); ok && s.run.Bind != nil {
		defer eng.Registry().Close()
	}
	// 不传 NoPersist：各驱动通过隔离 ConfigDir/WorkDir 与独立回放实例隔离生产目录和常驻池，
	// 同时保留尝试内跨进程续接能力（Claude/Antigravity 首段格式无效后的第二段 format_fix，C02）。
	res := runner.Run(ctx, brain.RunSpec{Provider: c.Provider, Wak: "replay", Att: att, Model: c.Model, SystemPrompt: pr.sys, Prompt: built.Prompt,
		Deadline: time.Now().Add(120 * time.Second), MaxTurns: 8, ConfigDir: candConfigDir, WorkDir: wsDir,
		Tools: tools, Token: tok, Refs: b.NewResolver(ctx, att, ses, spaceChat, built.ManifestID),
		ChineseContext: built.Chinese, Usage: tracker, BeforeFix: beforeFix})
	for _, r := range res.Runs {
		u := r.Usage
		it.InputTokens += u.Input + u.CacheWrite + u.CacheRead
		it.OutputTokens += u.Output
	}
	_ = tracker.Settle(context.WithoutCancel(ctx))
	pr.settled = true
	if len(res.Runs) > 0 && res.Runs[0].InvalidRule != "" {
		it.MainInvalid = true
	}
	if !res.OK {
		it.ErrorClass = string(res.ErrorClass)
		if infraClasses[res.ErrorClass] || errors.Is(ctx.Err(), context.Canceled) {
			return it, "基础设施：" + string(res.ErrorClass)
		}
		return it, ""
	}
	it.State, it.Fixed = "done", it.MainInvalid
	r := res.Reply
	it.Silent = r.Silent
	var lines []string
	for _, m := range r.Messages {
		lines = append(lines, m.Text)
		if m.QuoteOf != 0 {
			it.Quotes++
		}
	}
	it.Messages = len(r.Messages)
	if r.LongForm != nil {
		it.LongForm = true
		lines = append(lines, "[长文] "+strings.TrimSpace(r.LongForm.Title+"\n"+r.LongForm.Body))
	}
	it.Reply = strings.Join(lines, "\n")
	return it, ""
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '@' || r == ':' || r == ' ' {
			return '_'
		}
		return r
	}, s)
}

// Cleanup 删除超过保留期的回放目录（11 §8：30 天）；结果和评分保留。
func (s *Service) Cleanup(now time.Time) {
	dirs, _ := os.ReadDir(filepath.Join(s.dir, "replay"))
	for _, d := range dirs {
		info, err := d.Info()
		if err == nil && d.IsDir() && now.Sub(info.ModTime()) > s.cfg.Keep {
			_ = os.RemoveAll(filepath.Join(s.dir, "replay", d.Name()))
		}
	}
}

// sortItems 按样例、判断点、候选排序。
func sortItems(its []store.ReplayItem) {
	sort.Slice(its, func(i, j int) bool {
		if its[i].SmpID != its[j].SmpID {
			return its[i].SmpID < its[j].SmpID
		}
		if its[i].Seq != its[j].Seq {
			return its[i].Seq < its[j].Seq
		}
		return its[i].Candidate < its[j].Candidate
	})
}

// copyMemorySnapshot 只读复制正式库中的记忆版本链到隔离回放库（只读 s.db，绝不修改正式库，M-C07）。
func (s *Service) copyMemorySnapshot(ctx context.Context, dst *store.DB) error {
	if s.db == nil {
		return nil
	}
	pubs, err := store.List[store.EntityPublish](ctx, s.db, "pub_seq ASC", 0, "entity_type = ?", "memory")
	if err != nil || len(pubs) == 0 {
		return err
	}
	heads, err := store.List[store.EntityHead](ctx, s.db, "", 0, "entity_type = ?", "memory")
	if err != nil {
		return err
	}
	mvs, err := store.List[store.MemoryVersion](ctx, s.db, "", 0, "")
	if err != nil {
		return err
	}
	mems, err := store.List[store.Memory](ctx, s.db, "", 0, "")
	if err != nil {
		return err
	}
	lks, err := store.List[store.SourceLink](ctx, s.db, "", 0, "owner_type = ?", "memory_ver")
	if err != nil {
		return err
	}
	grants, err := store.List[store.Grant](ctx, s.db, "", 0, "")
	if err != nil {
		return err
	}
	return dst.Write(ctx, func(tx *store.Tx) error {
		for i := range heads {
			if err := store.Insert(ctx, tx, &heads[i]); err != nil {
				return err
			}
		}
		for i := range mvs {
			if err := store.Insert(ctx, tx, &mvs[i]); err != nil {
				return err
			}
		}
		for i := range mems {
			if err := store.Insert(ctx, tx, &mems[i]); err != nil {
				return err
			}
			if !mems[i].Deleted {
				doc := strings.TrimSpace(mems[i].Title + " " + mems[i].Content + " " + strings.Join(mems[i].Tags, " "))
				if err := tx.IndexMemoryText(ctx, mems[i].MemID, doc); err != nil {
					return err
				}
			}
		}
		for i := range lks {
			if err := store.Insert(ctx, tx, &lks[i]); err != nil {
				return err
			}
		}
		for i := range pubs {
			pubs[i].PubSeq = 0
			if err := store.Insert(ctx, tx, &pubs[i]); err != nil {
				return err
			}
		}
		for i := range grants {
			if err := store.Insert(ctx, tx, &grants[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func buildReplayAudience(ctx context.Context, db *store.DB, sesID string, from, cut int64, cutTime time.Time, triggers []int64) visibility.Audience {
	speakerTexts := map[core.PersonKey]string{}
	var newSeqs []int64
	var targets []core.PersonKey
	var count int
	if ms, err := store.List[store.Message](ctx, db, "msg_seq ASC", 0, "chat = ? AND msg_seq > ? AND msg_seq <= ? AND kind = ?", string(spaceChat), from, cut, string(core.KindChat)); err == nil {
		targets, count = visibility.ResolveTargetSpeakers(spaceChat, ms, triggers)
		for _, m := range ms {
			if m.FromSelf || !m.RecalledAt.IsZero() || m.Sender == "" {
				continue
			}
			newSeqs = append(newSeqs, m.Seq)
			if txt := strings.TrimSpace(m.Text); txt != "" {
				if prev := speakerTexts[m.Sender]; prev != "" {
					speakerTexts[m.Sender] = prev + " " + txt
				} else {
					speakerTexts[m.Sender] = txt
				}
			}
		}
	}
	return visibility.Audience{
		Chat:              spaceChat,
		Kind:              "group",
		SessionID:         sesID,
		SpeakerTexts:      speakerTexts,
		TargetSpeakers:    targets,
		SpeakerCount:      count,
		VisibleNewMsgSeqs: newSeqs,
		Cutoff:            cut,
		CutoffTime:        cutTime,
		CutoffPublishedAt: core.Millis(cutTime),
	}
}
