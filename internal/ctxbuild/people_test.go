package ctxbuild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/relations"
	"github.com/kissnab/claude_bridge/internal/store"
)

const (
	other2 = 20002
	other3 = 20003
)

func (f *fx) rel() string {
	f.t.Helper()
	dir := f.t.TempDir()
	os.MkdirAll(filepath.Join(dir, "people"), 0o700)
	os.MkdirAll(filepath.Join(dir, "groups"), 0o700)
	f.b.SetRelations(relations.New(dir, nil, nil))
	return dir
}

func put(t *testing.T, dir, sub, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, sub, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func section(p, tag string) string {
	i := strings.Index(p, "<"+tag+">")
	j := strings.Index(p, "</"+tag+">")
	if i < 0 || j < 0 {
		return ""
	}
	return p[i : j+len(tag)+3]
}

func (f *fx) settle(r BuildResult) {
	f.t.Helper()
	if err := f.db.Write(f.ctx, func(tx *store.Tx) error { return f.b.Settle(f.ctx, tx, r.ManifestID, true) }); err != nil {
		f.t.Fatal(err)
	}
}

// AC-04-12：群里说话的人中有两个在关系网中：<people> 只有这两人加维护者；恢复会话中不重复
func TestPeopleWho(t *testing.T) {
	f := setup(t)
	dir := f.rel()
	put(t, dir, "people", "10002.md", "---\nqq: 10002\nnames: [老板]\nknows_ai: true\n---\n是维护者\n")
	put(t, dir, "people", "20001.md", "---\nqq: 20001\nnames: [小林, 林哥]\n---\n喜欢爬山\n")
	put(t, dir, "people", "20002.md", "---\nqq: 20002\nnames: [阿杰]\nknows_ai: false\n---\n在上海\n")
	put(t, dir, "people", "20003.md", "---\nqq: 20003\n---\n这次没说话\n")
	put(t, dir, "groups", "30001.md", "---\n---\n大学同学群\n")
	a := f.msg(other, "去爬山吗", nil)
	b := f.msg(other2, "好啊", func(m *store.Message) { m.SenderName = "杰" })
	p, r := f.build(BuildSpec{NewSession: true, FromSeq: 0, ToSeq: b, Triggers: []int64{b}})
	ps := section(p, "people")
	for _, want := range []string{`<person name="老板" role="maintainer">`, `<person name="小林">`, "称呼：小林、林哥", "喜欢爬山",
		`<person name="阿杰" shown_as="杰">`, "不确定是否知道你是 AI", "知道你是 AI", `<group name="测试群">`, "大学同学群"} {
		if !strings.Contains(ps, want) {
			t.Fatalf("missing %q:\n%s", want, ps)
		}
	}
	if strings.Contains(ps, "这次没说话") || strings.Index(ps, "老板") > strings.Index(ps, "小林\">") {
		t.Fatalf("%s", ps)
	}
	if strings.Index(p, "<people>") > strings.Index(p, "<new_messages>") {
		t.Fatal("order")
	}
	f.settle(r)
	// 恢复会话：都已带过，不再重复
	c := f.msg(other, "走", nil)
	p, _ = f.build(BuildSpec{FromSeq: b, ToSeq: c})
	if section(p, "people") != "" {
		t.Fatalf("repeated:\n%s", p)
	}
	_ = a
}

// 改动后增量带入新版本并标明替代；A → B → A 时第三次带入 A（AC-04-42）
func TestPeopleReplace(t *testing.T) {
	f := setup(t)
	dir := f.rel()
	va := "---\nqq: 20001\n---\n版本甲\n"
	vb := "---\nqq: 20001\n---\n版本乙\n"
	put(t, dir, "people", "20001.md", va)
	seq := f.msg(other, "一", nil)
	_, r := f.build(BuildSpec{NewSession: true, FromSeq: 0, ToSeq: seq})
	f.settle(r)
	for i, v := range []string{vb, va} {
		put(t, dir, "people", "20001.md", v)
		prev := seq
		seq = f.msg(other, "再说一句", nil)
		p, r := f.build(BuildSpec{FromSeq: prev, ToSeq: seq})
		want := map[int]string{0: "版本乙", 1: "版本甲"}[i]
		if !strings.Contains(section(p, "people"), want) || !strings.Contains(p, `replaces="earlier"`) || !strings.Contains(section(p, "system_notice"), "替代之前的版本") {
			t.Fatalf("round %d:\n%s", i, p)
		}
		f.settle(r)
	}
	if n, _ := store.Count[store.RelationSnapshot](f.ctx, f.db, ""); n != 2 {
		t.Fatalf("snapshots %d", n) // 同一个内容只存一份
	}
}

// AC-04-26：条目被删除或 scope 收窄：RelationsCheck 返回 revoked；新会话中没有它；旧快照仍可追溯
func TestPeopleRevoked(t *testing.T) {
	f := setup(t)
	dir := f.rel()
	put(t, dir, "people", "20001.md", "---\nqq: 20001\n---\n秘密\n")
	seq := f.msg(other, "一", nil)
	_, r := f.build(BuildSpec{NewSession: true, FromSeq: 0, ToSeq: seq})
	f.settle(r)
	if rv, _, _ := f.b.RelationsRevoked(f.ctx, f.db, "ses_1", f.g); rv {
		t.Fatal("revoked while unchanged")
	}
	put(t, dir, "people", "20001.md", "---\nqq: 20001\nscope: maintainer\n---\n秘密\n")
	rv, detail, _ := f.b.RelationsRevoked(f.ctx, f.db, "ses_1", f.g)
	if !rv || len(detail) != 1 {
		t.Fatalf("%v %v", rv, detail)
	}
	p, _ := f.build(BuildSpec{Ses: "ses_2", NewSession: true, FromSeq: 0, ToSeq: seq})
	if strings.Contains(p, "秘密") {
		t.Fatalf("%s", p)
	}
	os.Remove(filepath.Join(dir, "people", "20001.md"))
	if rv, _, _ := f.b.RelationsRevoked(f.ctx, f.db, "ses_1", f.g); !rv {
		t.Fatal("deleted not revoked")
	}
	if n, _ := store.Count[store.RelationSnapshot](f.ctx, f.db, "content LIKE ?", "%秘密%"); n == 0 {
		t.Fatal("snapshot gone")
	}
	// 维护者私聊中 scope=maintainer 的条目可以带入
	put(t, dir, "people", "20001.md", "---\nqq: 20001\nscope: maintainer\n---\n秘密\n")
	mc := core.PrivateChat(maint)
	_ = f.db.Write(f.ctx, func(tx *store.Tx) error { _, err := tx.EnsureChat(f.ctx, mc, core.ChatPrivate, "", f.now); return err })
	ms := f.msg(maint, "@小林 怎么样", func(m *store.Message) {
		m.Chat = mc
		m.Segments = []core.Segment{{Type: "at", Data: map[string]any{"person": string(core.QQPerson(other))}}, {Type: "text", Data: map[string]any{"text": " 怎么样"}}}
	})
	p, _ = f.build(BuildSpec{Chat: mc, Ses: "ses_3", NewSession: true, FromSeq: 0, ToSeq: ms})
	if !strings.Contains(section(p, "people"), "秘密") {
		t.Fatalf("%s", p)
	}
}

// 放不下时从后往前去掉事实行，记为 partial；只看顶层发送者，转发记录里的名字不带入（AC-04-28）
func TestPeopleBudgetAndForward(t *testing.T) {
	f := setup(t)
	dir := f.rel()
	put(t, dir, "people", "20001.md", "---\nqq: 20001\n---\n"+strings.Repeat("一条很长很长的事实描述，用来占满预算。\n", 60))
	put(t, dir, "people", "20003.md", "---\nqq: 20003\n---\n转发里出现的人\n")
	seq := f.msg(other, "看这个", func(m *store.Message) {
		m.Text = "[转发] 小王：你好"
	})
	p, r := f.build(BuildSpec{NewSession: true, FromSeq: 0, ToSeq: seq})
	ps := section(p, "people")
	if !strings.Contains(ps, "条没有带入）") || Tokens(ps) > DefaultConfig().People+20 || strings.Contains(ps, "转发里出现的人") {
		t.Fatalf("%d\n%s", Tokens(ps), ps)
	}
	its, _ := store.List[store.ManifestItem](f.ctx, f.db, "idx", 0, "manifest_id = ? AND section = ?", r.ManifestID, "people")
	if len(its) != 1 || its[0].Outcome != "partial" {
		t.Fatalf("%+v", its)
	}
}

// 无效的文件按不存在处理
func TestPeopleInvalid(t *testing.T) {
	f := setup(t)
	dir := f.rel()
	put(t, dir, "people", "20001.md", "---\nqq: 1\n---\n不该出现\n")
	seq := f.msg(other, "一", nil)
	p, _ := f.build(BuildSpec{NewSession: true, FromSeq: 0, ToSeq: seq})
	if strings.Contains(p, "不该出现") || strings.Contains(p, "<people>") {
		t.Fatalf("%s", p)
	}
}
