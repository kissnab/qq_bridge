// Package replay 是回放评估（11）：样例的导入、匿名化和确认，判断点，在独立的回放空间中运行候选，盲评和汇总。
// 回放不发送消息，也不改动正式数据；正式数据库中只写样例、回放结果和“回放”额度范围的用量（00 §9）。
package replay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// 样例的状态。
const (
	StateImporting = "importing"
	StateDraft     = "draft"
	StateApproved  = "approved"
)

// Config 是回放的参数（11 §10）[初始值]。
type Config struct {
	ImportIdle   time.Duration // 导入模式自动结束
	Points       int           // 每个样例自动选的判断点
	PointGap     int           // 判断点至少相隔几条
	QuietGap     time.Duration // 安静判断点的间隔
	ReviewWindow int           // 盲评页面的上下文条数
	FromChatMax  int           // from-chat 一次最多取几条
	NewMessages  int           // 回放时作为“新消息”的条数，更早的作为 <earlier>
	GroupNote    string        // 转发样例的群说明
	ChatNote     string        // 取自她所在群的样例的群说明
	Keep         time.Duration // 回放目录保留
}

// DefaultConfig 返回初始值。
func DefaultConfig() Config {
	return Config{ImportIdle: 30 * time.Minute, Points: 3, PointGap: 10, QuietGap: 10 * time.Minute, ReviewWindow: 30, FromChatMax: 300,
		NewMessages: 20, GroupNote: "这是一个你加入不久、群里的人都不太熟的群", ChatNote: "这是你所在的一个群", Keep: 30 * 24 * time.Hour}
}

// Channel 是展开转发用的 OneBot 动作。
type Channel interface {
	Do(ctx context.Context, action string, params any) (onebot.Response, error)
}

// Service 是回放模块。
type Service struct {
	db    *store.DB
	ch    Channel
	cfg   Config
	dir   string // data/ 目录：样例媒体在 samples/，回放空间在 replay/
	clock core.Clock
	log   *slog.Logger
	run   Runtime

	mu        sync.Mutex
	importing string // 正在导入的样例
	idle      *time.Timer
	parts     [][]fwdNode // 这次导入中各段转发（拼接前）
	runs      sync.WaitGroup
}

// New 创建 Service。
func New(db *store.DB, ch Channel, dataDir string, cfg Config, clock core.Clock, log *slog.Logger) *Service {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, ch: ch, cfg: cfg, dir: dataDir, clock: clock, log: log.With("module", "11")}
}

func (s *Service) decide(ctx context.Context, tx *store.Tx, subj, id, outcome string, reason core.ReasonCode, detail map[string]any) error {
	return tx.InsertDecision(ctx, store.Decision{At: s.clock.Now(), Module: "11", SubjectType: subj, SubjectID: id, Outcome: outcome, Reason: reason, Detail: detail})
}

// ---- 导入（11 §3.1） ----

type fwdNode struct {
	name string
	at   time.Time
	segs []core.Segment
	text string // 拼接比较用：节点正文
}

// Importing 实现 ingest 的分流：维护者私聊中是否处于导入模式（01 §7）。
func (s *Service) Importing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.importing != ""
}

// Start 开始导入（/sample start <名字>）。
func (s *Service) Start(ctx context.Context, name string) (string, error) {
	s.mu.Lock()
	if s.importing != "" {
		cur := s.importing
		s.mu.Unlock()
		return "", fmt.Errorf("已经在导入 %s，先发 /sample end", cur)
	}
	id := core.NewID("smp")
	s.importing, s.parts = id, nil
	s.idle = time.AfterFunc(s.cfg.ImportIdle, func() { _, _ = s.End(context.Background()) })
	s.mu.Unlock()
	if name == "" {
		name = s.clock.Now().Format("0102-1504")
	}
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		return store.Insert(ctx, tx, &store.Sample{ID: id, Name: name, Source: "forward", State: StateImporting, CreatedAt: s.clock.Now()})
	})
	if err != nil {
		s.mu.Lock()
		s.importing = ""
		s.idle.Stop()
		s.mu.Unlock()
	}
	return id, err
}

// Forward 收到导入模式中的一段合并转发：立即展开（E08：链接约 1 小时后大量失效）。
func (s *Service) Forward(ctx context.Context, forwardID string) {
	nodes, err := s.expand(ctx, forwardID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.importing == "" {
		return
	}
	s.idle.Reset(s.cfg.ImportIdle)
	if err != nil {
		s.log.Warn("样例的转发无法展开", "sample", s.importing, "err", err)
		return
	}
	s.parts = append(s.parts, nodes)
}

func (s *Service) expand(ctx context.Context, forwardID string) ([]fwdNode, error) {
	resp, err := s.ch.Do(ctx, "get_forward_msg", map[string]any{"message_id": forwardID})
	if err != nil {
		return nil, err
	}
	if !resp.OK() {
		return nil, errors.New("get_forward_msg 失败")
	}
	var d struct {
		Messages []struct {
			Time     int64           `json:"time"`
			Nickname string          `json:"nickname"`
			Sender   onebot.Sender   `json:"sender"`
			Message  json.RawMessage `json:"message"`
			Content  json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(resp.Data, &d); err != nil {
		return nil, err
	}
	decodeSegs := func(raw json.RawMessage) []onebot.RawSegment {
		s := strings.TrimSpace(string(raw))
		if s == "" || s == "null" {
			return nil
		}
		var segs []onebot.RawSegment
		if json.Unmarshal(raw, &segs) == nil && len(segs) > 0 {
			return segs
		}
		var txt string
		if json.Unmarshal(raw, &txt) == nil && txt != "" {
			return []onebot.RawSegment{{Type: "text", Data: map[string]any{"text": txt}}}
		}
		return nil
	}
	var out []fwdNode
	for _, m := range d.Messages {
		name := m.Sender.Nickname
		if name == "" {
			name = m.Nickname
		}
		n := fwdNode{name: name, at: time.Unix(m.Time, 0)}
		rawSegs := decodeSegs(m.Message)
		if len(rawSegs) == 0 {
			rawSegs = decodeSegs(m.Content)
		}
		var text strings.Builder
		for _, sg := range rawSegs {
			switch sg.Type {
			case "text":
				t := onebot.Str(sg.Data["text"])
				n.segs = append(n.segs, core.Segment{Type: "text", Data: map[string]any{"text": t}})
				text.WriteString(t)
			case "image":
				// 10 还没有实现：P1 不下载，记为“图片，已无法查看”（SAMPLE_MEDIA_UNAVAILABLE）；不对失效图片调用 get_image（E08）
				n.segs = append(n.segs, core.Segment{Type: "image", Data: map[string]any{"unavailable": true}})
				text.WriteString("[图片]")
			case "face":
				n.segs = append(n.segs, core.Segment{Type: "face", Data: map[string]any{"id": onebot.Str(sg.Data["id"])}})
				text.WriteString("[表情]")
			case "reply":
				n.segs = append(n.segs, core.Segment{Type: "reply", Data: map[string]any{"missing": true}}) // E08：转发中的引用找不到原消息
			case "at": // 转发里的 @ 已经是正文中的“@昵称”（E08）；万一是段，也按文字处理
				t := "@" + onebot.Str(sg.Data["name"])
				n.segs = append(n.segs, core.Segment{Type: "text", Data: map[string]any{"text": t}})
				text.WriteString(t)
			case "forward":
				n.segs = append(n.segs, core.Segment{Type: "text", Data: map[string]any{"text": "[聊天记录]"}})
				text.WriteString("[聊天记录]")
			}
		}
		n.text = text.String()
		out = append(out, n)
	}
	return out, nil
}

// stitch 按重叠拼接相邻的两段（11 §3.2）：前一段末尾和后一段开头相同（名字、时间、正文）的部分只留一份。
// 重叠不唯一或时间倒序时不拼接，原样相接并返回 ambiguous。
func stitch(parts [][]fwdNode) ([]fwdNode, bool) {
	same := func(a, b fwdNode) bool { return a.name == b.name && a.at.Equal(b.at) && a.text == b.text }
	var out []fwdNode
	ambiguous := false
	for i, p := range parts {
		if i == 0 || len(out) == 0 || len(p) == 0 {
			out = append(out, p...)
			continue
		}
		var ks []int
		for k := 1; k <= min(len(out), len(p)); k++ {
			ok := true
			for j := 0; j < k; j++ {
				if !same(out[len(out)-k+j], p[j]) {
					ok = false
					break
				}
			}
			if ok {
				ks = append(ks, k)
			}
		}
		switch {
		case len(ks) == 1:
			out = append(out, p[ks[0]:]...)
		case len(ks) > 1:
			ambiguous = true // 例如连续几条相同的“哈哈”：不能确定重叠多少
			out = append(out, p...)
		default:
			if p[0].at.Before(out[len(out)-1].at) {
				ambiguous = true
			}
			out = append(out, p...)
		}
	}
	return out, ambiguous
}

// End 结束导入（/sample end，或 30 分钟没有新的转发）：拼接、匿名化，状态改为 draft，自动选判断点。
func (s *Service) End(ctx context.Context) (string, error) {
	s.mu.Lock()
	id, parts := s.importing, s.parts
	s.importing, s.parts = "", nil
	if s.idle != nil {
		s.idle.Stop()
	}
	s.mu.Unlock()
	if id == "" {
		return "", errors.New("没有在导入")
	}
	nodes, ambiguous := stitch(parts)
	an := newAnonymizer()
	aliasOf := map[string]string{}
	for _, n := range nodes {
		if _, ok := aliasOf[n.name]; !ok {
			aliasOf[n.name] = an.newAlias()
			an.addName(n.name, aliasOf[n.name])
		}
	}
	msgs := make([]store.SampleMessage, 0, len(nodes))
	for i, n := range nodes {
		msgs = append(msgs, store.SampleMessage{SmpID: id, Seq: i + 1, Speaker: "member", Alias: aliasOf[n.name], At: n.at, Segments: anonSegs(an, n.segs)})
	}
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		for i := range msgs {
			if err := store.Insert(ctx, tx, &msgs[i]); err != nil {
				return err
			}
		}
		for name, al := range aliasOf {
			if err := store.Insert(ctx, tx, &store.SampleAlias{SmpID: id, Original: name, Alias: al}); err != nil {
				return err
			}
		}
		set := map[string]any{"state": StateDraft, "count": len(msgs)}
		if ambiguous {
			set["flags"] = "SAMPLE_STITCH_AMBIGUOUS"
			if err := s.decide(ctx, tx, "sample", id, "ambiguous", "SAMPLE_STITCH_AMBIGUOUS", nil); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.Sample](ctx, tx, set, "smp_id = ?", id); err != nil {
			return err
		}
		if err := s.autoPoints(ctx, tx, id, msgs); err != nil {
			return err
		}
		return s.decide(ctx, tx, "sample", id, StateDraft, "SAMPLE_IMPORTED", map[string]any{"count": len(msgs), "parts": len(parts)})
	})
	if err != nil {
		return "", err
	}
	note := ""
	if ambiguous {
		note = "；有拼接不确定的地方，请在本机检查"
	}
	return fmt.Sprintf("样例 %s：%d 条，状态 draft%s。在本机用 ./ctl sample show %s 检查，再 approve", id, len(msgs), note, id), nil
}

// anonSegs 匿名化消息段中的文字。
func anonSegs(an *anonymizer, segs []core.Segment) []core.Segment {
	out := make([]core.Segment, 0, len(segs))
	for _, sg := range segs {
		d := map[string]any{}
		for k, v := range sg.Data {
			d[k] = v
		}
		if t, ok := d["text"].(string); ok {
			d["text"] = an.text(t)
		}
		out = append(out, core.Segment{Type: sg.Type, Data: d})
	}
	return out
}

// ---- 查看、补充替换、确认、删除（11 §3.4） ----

// contentHash 是样例消息的哈希：确认时记下，回放前核对（AC-11-25）。
func contentHash(msgs []store.SampleMessage) string {
	h := sha256.New()
	for _, m := range msgs {
		b, _ := json.Marshal(struct {
			Seq      int
			Speaker  string
			Alias    string
			At       int64
			Segments []core.Segment
			Signals  string
		}{m.Seq, m.Speaker, m.Alias, m.At.UnixMilli(), m.Segments, m.Signals})
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) sample(ctx context.Context, id string) (store.Sample, error) {
	smp, ok, err := store.Get[store.Sample](ctx, s.db, "smp_id = ? AND state <> ?", id, "deleted")
	if err == nil && !ok {
		err = fmt.Errorf("没有样例 %s", id)
	}
	return smp, err
}

// List 列出样例：只有编号、来源、条数和状态（QQ 中也可以看，AC-11-06）。
func (s *Service) List(ctx context.Context) (string, error) {
	ss, err := store.List[store.Sample](ctx, s.db, "created_at", 0, "state <> ?", "deleted")
	if err != nil {
		return "", err
	}
	if len(ss) == 0 {
		return "没有样例", nil
	}
	var b strings.Builder
	for _, x := range ss {
		n, _ := store.Count[store.SamplePoint](ctx, s.db, "smp_id = ?", x.ID)
		fmt.Fprintf(&b, "%s  %s  %d 条  判断点 %d  %s\n", x.ID, x.Source, x.Count, n, x.State) // 不含名字和正文（AC-11-06）
	}
	return strings.TrimSpace(b.String()), nil
}

// Show 显示匿名化后的全文，只在本机（11 §3.4）。
func (s *Service) Show(ctx context.Context, id string) (string, error) {
	smp, err := s.sample(ctx, id)
	if err != nil {
		return "", err
	}
	msgs, err := store.List[store.SampleMessage](ctx, s.db, "seq", 0, "smp_id = ?", id)
	if err != nil {
		return "", err
	}
	pts, _ := store.List[store.SamplePoint](ctx, s.db, "seq", 0, "smp_id = ?", id)
	pt := map[int]string{}
	for _, p := range pts {
		pt[p.Seq] = p.Kind
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s（%s，%s，%d 条）%s\n", smp.ID, smp.Name, smp.Source, smp.State, smp.Count, smp.Flags)
	for _, m := range msgs {
		mark := ""
		if k, ok := pt[m.Seq]; ok {
			mark = " ◆判断点:" + k
		}
		fmt.Fprintf(&b, "#%d %s %s：%s%s\n", m.Seq, m.At.In(time.Local).Format("01-02 15:04"), speakerLabel(m), plain(m.Segments), mark)
	}
	return strings.TrimSpace(b.String()), nil
}

func speakerLabel(m store.SampleMessage) string {
	switch m.Speaker {
	case "self":
		return "她"
	case "account":
		return "她的账号"
	}
	return m.Alias
}

// plain 把消息段写成一行文字（查看和盲评页面用）。
func plain(segs []core.Segment) string {
	var b strings.Builder
	for _, sg := range segs {
		switch sg.Type {
		case "text":
			b.WriteString(fmt.Sprint(sg.Data["text"]))
		case "at":
			if sg.Data["self"] == true {
				b.WriteString("@她")
			} else {
				b.WriteString("@" + fmt.Sprint(sg.Data["alias"]))
			}
		case "reply":
			if q, ok := sg.Data["seq"]; ok {
				fmt.Fprintf(&b, "[引用 #%v] ", q)
			} else {
				b.WriteString("[引用了一条不在记录中的消息] ")
			}
		case "image":
			b.WriteString("[图片]")
		case "face":
			b.WriteString("[表情]")
		case "long":
			b.WriteString("[长文] " + fmt.Sprint(sg.Data["text"]))
		default:
			b.WriteString("[" + sg.Type + "]")
		}
	}
	return strings.ReplaceAll(b.String(), "\n", " ⏎ ")
}

// Alias 补充替换：把正文中的一个名字换成代号（例如昵称的简称、外号）。只能在 draft 时做。
func (s *Service) Alias(ctx context.Context, id, name, alias string) (string, error) {
	smp, err := s.sample(ctx, id)
	if err != nil {
		return "", err
	}
	if smp.State != StateDraft {
		return "", errors.New("只有 draft 的样例可以修改")
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(alias) == "" {
		return "", errors.New("用法：sample alias <样例> <名字> <代号>")
	}
	an := &anonymizer{alias: map[string]string{name: alias}}
	n := 0
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		msgs, err := store.List[store.SampleMessage](ctx, tx, "seq", 0, "smp_id = ?", id)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			segs := anonSegs(an, m.Segments)
			b0, _ := json.Marshal(m.Segments)
			b1, _ := json.Marshal(segs)
			if string(b0) == string(b1) {
				continue
			}
			n++
			if _, err := store.Update[store.SampleMessage](ctx, tx, map[string]any{"segments_json": string(b1)}, "smp_id = ? AND seq = ?", id, m.Seq); err != nil {
				return err
			}
		}
		if _, err := store.Delete[store.SampleAlias](ctx, tx, "smp_id = ? AND original = ?", id, name); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &store.SampleAlias{SmpID: id, Original: name, Alias: alias})
	})
	return fmt.Sprintf("替换了 %d 条", n), err
}

// Approve 确认样例（draft → approved），记下内容哈希。
func (s *Service) Approve(ctx context.Context, id string) (string, error) {
	smp, err := s.sample(ctx, id)
	if err != nil {
		return "", err
	}
	if smp.State != StateDraft {
		return "", fmt.Errorf("样例是 %s，只有 draft 可以确认", smp.State)
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		msgs, err := store.List[store.SampleMessage](ctx, tx, "seq", 0, "smp_id = ?", id)
		if err != nil {
			return err
		}
		if _, err := store.Update[store.Sample](ctx, tx, map[string]any{"state": StateApproved, "approved_at": store.Ms(s.clock.Now()), "content_hash": contentHash(msgs)},
			"smp_id = ? AND state = ?", id, StateDraft); err != nil {
			return err
		}
		return s.decide(ctx, tx, "sample", id, StateApproved, "SAMPLE_APPROVED", nil)
	})
	return "已确认 " + id, err
}

// Delete 删除样例：消息、来源、对照表、判断点、基线和它自己的媒体目录（AC-11-15、AC-11-22）。回放结果保留。
func (s *Service) Delete(ctx context.Context, id string) (string, error) {
	if _, err := s.sample(ctx, id); err != nil {
		return "", err
	}
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		for _, del := range []func() error{
			func() error { _, err := store.Delete[store.SampleMessage](ctx, tx, "smp_id = ?", id); return err },
			func() error { _, err := store.Delete[store.SampleSource](ctx, tx, "smp_id = ?", id); return err },
			func() error { _, err := store.Delete[store.SampleAlias](ctx, tx, "smp_id = ?", id); return err },
			func() error { _, err := store.Delete[store.SamplePoint](ctx, tx, "smp_id = ?", id); return err },
			func() error { _, err := store.Delete[store.SampleBaseline](ctx, tx, "smp_id = ?", id); return err },
			func() error { _, err := store.Delete[store.SampleMedia](ctx, tx, "smp_id = ?", id); return err },
		} {
			if err := del(); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.Sample](ctx, tx, map[string]any{"state": "deleted"}, "smp_id = ?", id); err != nil {
			return err
		}
		return s.decide(ctx, tx, "sample", id, "deleted", "SAMPLE_DELETED", nil)
	})
	if err != nil {
		return "", err
	}
	_ = os.RemoveAll(filepath.Join(s.dir, "samples", id)) // 只删样例自己的目录
	return "已删除 " + id, nil
}

// ---- 判断点（11 §4） ----

var questionMarks = []string{"?", "？", "吗", "呢", "怎么", "为什么", "啥", "什么", "哪"}

// autoPoints 按 E09 的类型自动选判断点：有人叫她（只在群记录样例中）、问句之后、长时间安静之后、随机；至少相隔 PointGap 条。
func (s *Service) autoPoints(ctx context.Context, tx *store.Tx, id string, msgs []store.SampleMessage) error {
	type cand struct {
		seq  int
		kind string
	}
	var cs []cand
	for _, m := range msgs {
		if m.Speaker != "member" {
			continue
		}
		if m.Signals != "" {
			cs = append(cs, cand{m.Seq, "mention"})
		}
	}
	for _, m := range msgs {
		if m.Speaker != "member" {
			continue
		}
		t := strings.TrimSpace(plain(m.Segments))
		for _, q := range questionMarks {
			if strings.HasSuffix(t, q) || (q != "?" && q != "？" && strings.Contains(t, q)) {
				cs = append(cs, cand{m.Seq, "question"})
				break
			}
		}
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Speaker == "member" && msgs[i].At.Sub(msgs[i-1].At) > s.cfg.QuietGap {
			cs = append(cs, cand{msgs[i].Seq, "quiet"})
		}
	}
	if len(msgs) > 0 { // 随机：按样例编号确定，同一个样例每次相同
		h := sha256.Sum256([]byte(id))
		cs = append(cs, cand{msgs[int(h[0])%len(msgs)].Seq, "random"})
	}
	var picked []cand
	limit := s.cfg.Points
	for _, c := range cs {
		if c.kind == "mention" {
			limit = max(limit, len(picked)+1) // 有人叫她的点都要（11 §3.5 的样例就是为了它们）
		}
		if len(picked) >= limit {
			break
		}
		ok := true
		for _, p := range picked {
			if abs(p.seq-c.seq) < s.cfg.PointGap {
				ok = false
				break
			}
		}
		if ok {
			picked = append(picked, c)
		}
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].seq < picked[j].seq })
	for _, p := range picked {
		if _, err := store.InsertIgnore(ctx, tx, &store.SamplePoint{SmpID: id, Seq: p.seq, Kind: p.kind}); err != nil {
			return err
		}
	}
	return nil
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Point 手动增加或删除判断点（sample point <smp> <序号> [del]）。
func (s *Service) Point(ctx context.Context, id string, seq int, del bool) (string, error) {
	smp, err := s.sample(ctx, id)
	if err != nil {
		return "", err
	}
	if seq < 1 || seq > smp.Count {
		return "", fmt.Errorf("序号要在 1–%d 之间", smp.Count)
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		if del {
			_, err := store.Delete[store.SamplePoint](ctx, tx, "smp_id = ? AND seq = ?", id, seq)
			return err
		}
		_, err := store.InsertIgnore(ctx, tx, &store.SamplePoint{SmpID: id, Seq: seq, Kind: "manual"})
		return err
	})
	if del {
		return fmt.Sprintf("已删除判断点 #%d", seq), err
	}
	return fmt.Sprintf("已增加判断点 #%d", seq), err
}
