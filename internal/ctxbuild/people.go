package ctxbuild

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/store"
)

// SetRelations 设置关系网（04 §4.5）。不设置时不写 <people>。
func (b *Builder) SetRelations(s *relations.Store) { b.rel = s }

// candidate 是一个可能带入 <people> 的人或群。
type candidate struct {
	kind  string
	id    int64
	key   string // 人员键或会话键，session_injections 的 key
	shown string // 在这个聊天中显示的名字
	role  string
}

// peopleCandidates 按 04 §4.5 的顺序列出相关的人：维护者、私聊对方，然后按这次说话的先后，再是被 @ 的人；最后是群说明。
// 只看可信的顶层发送者和顶层消息中的 @，转发记录里的名字不算（AC-04-28）。
func (b *Builder) peopleCandidates(spec BuildSpec, r *renderer, shown []store.Message) []candidate {
	var out []candidate
	seen := map[core.PersonKey]bool{core.QQPerson(b.id.SelfQQ): true}
	add := func(k core.PersonKey, name, role string) {
		if seen[k] {
			return
		}
		qq, err := strconv.ParseInt(strings.TrimPrefix(string(k), "qq:"), 10, 64)
		if err != nil || !strings.HasPrefix(string(k), "qq:") {
			return
		}
		seen[k] = true
		out = append(out, candidate{kind: relations.KindPerson, id: qq, key: string(k), shown: name, role: role})
	}
	lastName := map[core.PersonKey]string{}
	for _, m := range shown {
		if !m.FromSelf {
			lastName[m.Sender] = r.from(m)
		}
	}
	name := func(k core.PersonKey) string {
		if n, ok := lastName[k]; ok {
			return n
		}
		return r.src.personName(k)
	}
	if b.id.MaintainerQQ != 0 {
		k := core.QQPerson(b.id.MaintainerQQ)
		add(k, name(k), "maintainer")
	}
	typ, id, _ := core.ParseChat(spec.Chat)
	if typ == core.ChatPrivate {
		k := core.QQPerson(id)
		add(k, name(k), "")
	}
	for _, m := range shown {
		if !m.FromSelf {
			add(m.Sender, name(m.Sender), "")
		}
	}
	for _, m := range shown {
		for _, s := range m.Segments {
			if s.Type == "at" {
				if p, ok := s.Data["person"].(string); ok {
					add(core.PersonKey(p), name(core.PersonKey(p)), "")
				}
			}
		}
	}
	if typ == core.ChatGroup {
		out = append(out, candidate{kind: relations.KindGroup, id: id, key: string(spec.Chat)})
	}
	return out
}

// snapshot 取得这份内容的快照编号：同一个人、同一个内容哈希只存一份（04 §9.5）。
func (b *Builder) snapshot(ctx context.Context, c candidate, e relations.Entry) (string, error) {
	var id string
	err := b.db.Write(ctx, func(tx *store.Tx) error {
		s, ok, err := store.Get[store.RelationSnapshot](ctx, tx, "kind = ? AND snap_key = ? AND hash = ?", c.kind, c.key, e.Hash)
		if err != nil {
			return err
		}
		if ok {
			id = s.ID
			return nil
		}
		parsed, _ := json.Marshal(e)
		id = core.NewID("ver")
		return store.Insert(ctx, tx, &store.RelationSnapshot{ID: id, Kind: c.kind, Key: c.key, Path: e.Path, Hash: e.Hash, Content: string(e.Content),
			Parsed: string(parsed), FirstSeenAt: b.clock.Now()})
	})
	return id, err
}

// renderEntry 渲染一个条目；facts 是带入的事实行数，少于全部时注明。
func (b *Builder) renderEntry(c candidate, e relations.Entry, groupName string, facts int, replaces bool) string {
	var attrs strings.Builder
	var lines []string
	if c.kind == relations.KindGroup {
		fmt.Fprintf(&attrs, `name="%s"`, escAttr(groupName, b.cfg.AttrMax))
	} else {
		n := c.shown
		if len(e.Names) > 0 {
			n = e.Names[0]
		}
		if n == "" {
			n = "某人"
		}
		fmt.Fprintf(&attrs, `name="%s"`, escAttr(n, b.cfg.AttrMax))
		if c.shown != "" && c.shown != n {
			fmt.Fprintf(&attrs, ` shown_as="%s"`, escAttr(c.shown, b.cfg.AttrMax))
		}
		if c.role != "" {
			fmt.Fprintf(&attrs, ` role="%s"`, c.role)
		}
		if len(e.Names) > 1 {
			lines = append(lines, "称呼："+esc(strings.Join(e.Names, "、")))
		}
		if e.KnowsAI != nil && *e.KnowsAI {
			lines = append(lines, "知道你是 AI")
		} else {
			lines = append(lines, "不确定是否知道你是 AI") // P-24：false 或没写都按不确定
		}
	}
	if replaces {
		attrs.WriteString(` replaces="earlier"`)
	}
	for _, f := range e.Facts[:facts] {
		lines = append(lines, esc(f))
	}
	if facts < len(e.Facts) {
		lines = append(lines, fmt.Sprintf("（另有 %d 条没有带入）", len(e.Facts)-facts))
	}
	tag := c.kind
	return "<" + tag + " " + attrs.String() + ">\n" + strings.Join(lines, "\n") + "\n</" + tag + ">"
}

// people 组装 <people>（04 §4.5、§5.3）。返回正文、清单项和说明（N_PERSON_REPLACED）。
func (b *Builder) people(ctx context.Context, spec BuildSpec, r *renderer, shown []store.Message, groupName string, injected map[string]store.Injection) (string, []item, []string, error) {
	if b.rel == nil {
		return "", nil, nil, nil
	}
	maintChat := b.id.MaintainerQQ != 0 && spec.Chat == b.id.MaintainerChat()
	budget := b.cfg.People
	var body strings.Builder
	var items []item
	var notes []string
	for _, c := range b.peopleCandidates(spec, r, shown) {
		e, ok := b.rel.Get(c.kind, c.id)
		if !ok || !e.VisibleIn(maintChat) {
			continue // 关系网中没有的人不写条目
		}
		snap, err := b.snapshot(ctx, c, e)
		if err != nil {
			return "", nil, nil, err
		}
		replaces := false
		if x, ok := injected[c.kind+":"+c.key]; ok && !spec.NewSession {
			if x.Ref == snap && x.Outcome == "included" {
				continue // 会话中已有这一版
			}
			replaces = x.Ref != snap
		}
		facts := len(e.Facts)
		t := b.renderEntry(c, e, groupName, facts, replaces)
		for Tokens(t) > budget && facts > 0 { // 从后往前去掉事实行
			facts--
			t = b.renderEntry(c, e, groupName, facts, replaces)
		}
		if Tokens(t) > budget {
			items = append(items, item{section: "people", kind: c.kind, key: c.key, ref: snap, outcome: "omitted", reason: "CTX_PEOPLE_BUDGET"})
			continue
		}
		budget -= Tokens(t) + 1
		body.WriteString(t + "\n")
		oc := "included"
		if facts < len(e.Facts) {
			oc = "partial"
		}
		items = append(items, item{section: "people", kind: c.kind, key: c.key, ref: snap, outcome: oc, tokens: Tokens(t)})
		if replaces {
			who := groupName
			if c.kind == relations.KindPerson {
				who = c.shown
				if len(e.Names) > 0 {
					who = e.Names[0]
				}
			}
			notes = append(notes, fmt.Sprintf("<people> 中关于%s的说明是最新的，替代之前的版本", esc(firstRunes(who, b.cfg.AttrMax))))
		}
	}
	return body.String(), items, notes, nil
}

// RelationsRevoked 是 04 的 RelationsCheck（04 §4.5）：这个会话带入过的人物和群说明，只要有一个文件已不存在、无效，
// 或按当前 scope 对这个会话不再可见，就返回 true，03 关闭会话、新建（relations_revoked）。只是“这次没有相关”不算。
func (b *Builder) RelationsRevoked(ctx context.Context, q store.Querier, ses string, chat core.ChatKey) (bool, []string, error) {
	if b.rel == nil {
		return false, nil, nil
	}
	inj, err := store.List[store.Injection](ctx, q, "at", 0, "ses_id = ? AND kind IN ?", ses, []string{relations.KindPerson, relations.KindGroup})
	if err != nil {
		return false, nil, err
	}
	latest := map[string]store.Injection{}
	for _, x := range inj {
		latest[x.Kind+":"+x.Key] = x
	}
	maintChat := b.id.MaintainerQQ != 0 && chat == b.id.MaintainerChat()
	var gone []string
	for _, x := range latest {
		var id int64
		if x.Kind == relations.KindPerson {
			id, _ = strconv.ParseInt(strings.TrimPrefix(x.Key, "qq:"), 10, 64)
		} else {
			_, id, _ = core.ParseChat(core.ChatKey(x.Key))
		}
		e, ok := b.rel.Get(x.Kind, id)
		if !ok || !e.VisibleIn(maintChat) {
			gone = append(gone, x.Kind+":"+x.Key)
		}
	}
	return len(gone) > 0, gone, nil
}
