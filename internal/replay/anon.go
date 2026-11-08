package replay

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// 正文中的个人信息（11 §3.3）。顺序有关系：先替换更长、更具体的样式。
var piiRules = []struct {
	re   *regexp.Regexp
	repl func(string) string
}{
	{regexp.MustCompile(`https?://[^\s<>"）)]+`), func(s string) string {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			return "[链接 " + u.Hostname() + "]" // 链接只保留域名
		}
		return "[链接]"
	}},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`), func(string) string { return "[邮箱]" }},
	{regexp.MustCompile(`\b\d{17}[\dXx]\b|\d{17}[\dXx]`), func(string) string { return "[证件号]" }},
	{regexp.MustCompile(`1[3-9]\d{9}`), func(string) string { return "[手机号]" }},
	{regexp.MustCompile(`\d{5,11}`), func(string) string { return "[号码]" }},
}

// scrubPII 替换正文中明显的个人信息。
func scrubPII(s string) string {
	for _, r := range piiRules {
		s = r.re.ReplaceAllStringFunc(s, r.repl)
	}
	return s
}

// anonymizer 把昵称换成代号（11 §3.3）。代号按出现的先后分配：“群友 01”“群友 02”……
type anonymizer struct {
	alias map[string]string // 昵称 → 代号；同名的两个人共用的昵称映射为“某位群友”
	next  int
}

func newAnonymizer() *anonymizer { return &anonymizer{alias: map[string]string{}} }

// assign 给一个说话人分配代号。key 是区分说话人的依据（转发样例用昵称，群记录用人员键）。
func (a *anonymizer) newAlias() string {
	a.next++
	return fmt.Sprintf("群友 %02d", a.next)
}

// addName 登记一个名字对应的代号。同一个名字已经对应另一个代号时（两个人同名），正文中改用“某位群友”。
func (a *anonymizer) addName(name, alias string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	if cur, ok := a.alias[name]; ok && cur != alias {
		a.alias[name] = "某位群友"
		return
	}
	a.alias[name] = alias
}

// text 匿名化一段正文：先替换“@昵称”和昵称（长的先换），再替换个人信息。
func (a *anonymizer) text(s string) string {
	names := make([]string, 0, len(a.alias))
	for n := range a.alias {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool { return len([]rune(names[i])) > len([]rune(names[j])) })
	pairs := make([]string, 0, 4*len(names))
	for _, n := range names {
		pairs = append(pairs, "@"+n, "@"+a.alias[n], n, a.alias[n])
	}
	if len(pairs) > 0 {
		s = strings.NewReplacer(pairs...).Replace(s)
	}
	return scrubPII(s)
}
