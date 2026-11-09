package relations

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, sub, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, sub, name)
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "people", "123456.md", "---\nqq: 123456\nnames: [小林, \"林哥\"]   # 称呼\nknows_ai: true\nscope: all\n---\n喜欢爬山\n\n# 维护者自己的备注\n在上海工作\n")
	write(t, dir, "people", "222222.md", "---\r\nqq: 222222\r\nnames:\r\n  - 阿杰\r\n  - 杰哥\r\n---\r\n")
	write(t, dir, "groups", "30001.md", "---\nscope: maintainer\n---\n大学同学群\n")
	write(t, dir, "groups", "30002.md", "---\n---\n只有正文\n")
	s := New(dir, nil, nil)
	e, ok := s.Get(KindPerson, 123456)
	if !ok || strings.Join(e.Names, "|") != "小林|林哥" || e.KnowsAI == nil || !*e.KnowsAI || e.Scope != ScopeAll || strings.Join(e.Facts, "|") != "喜欢爬山|在上海工作" || e.Hash == "" {
		t.Fatalf("%+v", e)
	}
	e, ok = s.Get(KindPerson, 222222)
	if !ok || strings.Join(e.Names, "|") != "阿杰|杰哥" || e.KnowsAI != nil || len(e.Facts) != 0 {
		t.Fatalf("%+v", e)
	}
	g, ok := s.Get(KindGroup, 30001)
	if !ok || g.Scope != ScopeMaintainer || g.VisibleIn(false) || !g.VisibleIn(true) {
		t.Fatalf("%+v", g)
	}
	if g, ok := s.Get(KindGroup, 30002); !ok || g.Facts[0] != "只有正文" {
		t.Fatalf("%+v", g)
	}
	if _, ok := s.Get(KindPerson, 999999); ok {
		t.Fatal("missing file found")
	}
}

// 无效的文件按不存在处理，并告警一次；修正后解除（12 §7.1）
func TestInvalid(t *testing.T) {
	cases := map[string]string{
		"qq 不一致":   "---\nqq: 1\n---\nx\n",
		"缺少 qq":    "---\nnames: [a]\n---\n",
		"未知字段":     "---\nqq: 123456\nage: 3\n---\n",
		"scope":    "---\nqq: 123456\nscope: everyone\n---\n",
		"knows_ai": "---\nqq: 123456\nknows_ai: yes\n---\n",
		"没有头":      "小林喜欢爬山\n",
		"头没结束":     "---\nqq: 123456\n",
		"太长":       "---\nqq: 123456\n---\n" + strings.Repeat("很长的事实\n", 400),
		"重复字段":     "---\nqq: 123456\nqq: 123456\n---\n",
		"names 格式": "---\nqq: 123456\nnames: 小林\n---\n",
	}
	for name, c := range cases {
		dir := t.TempDir()
		var bad []Problem
		var fixed []string
		s := New(dir, func(p Problem) { bad = append(bad, p) }, func(p string) { fixed = append(fixed, p) })
		p := write(t, dir, "people", "123456.md", c)
		if _, ok := s.Get(KindPerson, 123456); ok {
			t.Fatalf("%s: accepted", name)
		}
		s.Get(KindPerson, 123456)
		s.flush()
		if len(bad) != 1 || strings.Contains(bad[0].Reason, "小林喜欢") {
			t.Fatalf("%s: problems %+v", name, bad)
		}
		os.WriteFile(p, []byte("---\nqq: 123456\n---\n"), 0o600)
		_, ok := s.Get(KindPerson, 123456)
		s.flush()
		if !ok || len(fixed) != 1 {
			t.Fatalf("%s: not fixed", name)
		}
	}
}

func TestCheckAll(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "people", "123456.md", "---\nqq: 123456\n---\n")
	write(t, dir, "people", "notes.txt", "x")
	write(t, dir, "groups", "30001.md", "---\nqq: 30001\n---\n") // 群没有 qq 字段
	n, ps := New(dir, nil, nil).CheckAll()
	if n != 1 || len(ps) != 2 {
		t.Fatalf("%d %+v", n, ps)
	}
}
