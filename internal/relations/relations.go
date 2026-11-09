// Package relations 读取和检查维护者写的关系网文件（04 §4.5、12 §7.1）：
//
//	relations/people/<QQ号>.md、relations/groups/<群号>.md
//
// 开头是 YAML 头（只允许表中的字段），后面每行一条事实。无效的文件按不存在处理，并报告给调用方告警。
// 每次读取都读文件，所以改动下一次唤醒生效（00 §10）。
package relations

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// MaxBytes 是单个文件的上限 [初始值]：关系网只陈述事实（P-04），过长通常说明写进了不该写的内容。
const MaxBytes = 4 << 10

// 条目的种类。
const (
	KindPerson = "person"
	KindGroup  = "group"
)

// 可见范围。
const (
	ScopeAll        = "all"
	ScopeMaintainer = "maintainer"
)

// Entry 是一个人或一个群的说明。
type Entry struct {
	Kind    string   `json:"kind"`
	ID      int64    `json:"id"` // QQ 号或群号
	Names   []string `json:"names,omitempty"`
	KnowsAI *bool    `json:"knows_ai,omitempty"`
	Scope   string   `json:"scope"`
	Facts   []string `json:"facts"`
	Path    string   `json:"-"`
	Content []byte   `json:"-"`
	Hash    string   `json:"-"`
}

// Problem 是一个无效的文件。Reason 不含文件正文。
type Problem struct {
	Path   string
	Reason string
}

func (p Problem) Error() string { return p.Path + "：" + p.Reason }

// Store 读取关系网目录。
type Store struct {
	dir       string
	onInvalid func(Problem)     // 文件无效时（告警）
	onValid   func(path string) // 之前无效的文件变为有效或被删除时（解除告警）

	// 回调在自己的协程中按顺序执行：Get 常在调用方的写事务中被调用（03 选择会话时的 RelationsRevoked），
	// 告警又要写库，同步调用会在同一把写锁上等自己（评审 C-01）。
	qmu   sync.Mutex
	queue []func()
	kick  chan struct{}
	idle  sync.WaitGroup

	mu      sync.Mutex
	invalid map[string]bool
}

// New 创建 Store。dir 不存在时等同于没有任何条目。
func New(dir string, onInvalid func(Problem), onValid func(string)) *Store {
	s := &Store{dir: dir, onInvalid: onInvalid, onValid: onValid, invalid: map[string]bool{}, kick: make(chan struct{}, 1)}
	if onInvalid != nil || onValid != nil {
		go s.notifier()
	}
	return s
}

// notify 把回调排进队列，不阻塞调用方。
func (s *Store) notify(f func()) {
	s.qmu.Lock()
	s.queue = append(s.queue, f)
	s.idle.Add(1)
	s.qmu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Store) notifier() {
	for range s.kick {
		for {
			s.qmu.Lock()
			if len(s.queue) == 0 {
				s.qmu.Unlock()
				break
			}
			f := s.queue[0]
			s.queue = s.queue[1:]
			s.qmu.Unlock()
			f()
			s.idle.Done()
		}
	}
}

// flush 等待已排队的回调执行完（测试用）。
func (s *Store) flush() { s.idle.Wait() }

func (s *Store) path(kind string, id int64) string {
	sub := "people"
	if kind == KindGroup {
		sub = "groups"
	}
	return filepath.Join(s.dir, sub, strconv.FormatInt(id, 10)+".md")
}

// Get 读取一个条目。不存在或无效时 ok=false；无效时报告一次。
func (s *Store) Get(kind string, id int64) (Entry, bool) {
	p := s.path(kind, id)
	e, err := Load(p, kind, id)
	var pr Problem
	switch {
	case errors.As(err, &pr):
		s.mark(p, &pr)
		return Entry{}, false
	case err != nil: // 不存在
		s.mark(p, nil)
		return Entry{}, false
	}
	s.mark(p, nil)
	return e, true
}

func (s *Store) mark(path string, pr *Problem) {
	s.mu.Lock()
	was := s.invalid[path]
	if pr != nil {
		s.invalid[path] = true
	} else {
		delete(s.invalid, path)
	}
	s.mu.Unlock()
	switch {
	case pr != nil && !was && s.onInvalid != nil:
		p := *pr
		s.notify(func() { s.onInvalid(p) })
	case pr == nil && was && s.onValid != nil:
		s.notify(func() { s.onValid(path) })
	}
}

// CheckAll 检查目录中的全部文件（12 §2.4 的 relations check）。返回有效的条目数和问题。
func (s *Store) CheckAll() (int, []Problem) {
	n := 0
	var ps []Problem
	for _, kind := range []string{KindPerson, KindGroup} {
		sub := map[string]string{KindPerson: "people", KindGroup: "groups"}[kind]
		files, _ := filepath.Glob(filepath.Join(s.dir, sub, "*"))
		sort.Strings(files)
		for _, f := range files {
			base := filepath.Base(f)
			id, err := strconv.ParseInt(strings.TrimSuffix(base, ".md"), 10, 64)
			if !strings.HasSuffix(base, ".md") || err != nil || id <= 0 {
				ps = append(ps, Problem{f, "文件名应为 <号码>.md"})
				continue
			}
			_, err = Load(f, kind, id)
			var pr Problem
			if errors.As(err, &pr) {
				ps = append(ps, pr)
				s.mark(f, &pr)
				continue
			}
			s.mark(f, nil)
			n++
		}
	}
	return n, ps
}

// Load 读取并检查一个文件（12 §7.1）。文件不存在时返回 os.ErrNotExist；无效时返回 Problem。
func Load(path, kind string, id int64) (Entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, err
	}
	bad := func(f string, a ...any) (Entry, error) { return Entry{}, Problem{path, fmt.Sprintf(f, a...)} }
	if len(b) > MaxBytes {
		return bad("超过 %d 字节", MaxBytes)
	}
	h := sha256.Sum256(b)
	e := Entry{Kind: kind, ID: id, Scope: ScopeAll, Path: path, Content: b, Hash: hex.EncodeToString(h[:])}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return bad("开头没有 --- 包围的头")
	}
	head, after, ok := strings.Cut("\n"+text[4:], "\n---") // 前面补一个换行：头可以是空的
	if !ok {
		return bad("头没有用 --- 结束")
	}
	rest, body, _ := strings.Cut(after, "\n") // rest 是结束的 --- 那一行剩下的部分
	if strings.TrimSpace(rest) != "" {
		return bad("结束头的 --- 后面不能有内容")
	}
	allowed := map[string]bool{"scope": true}
	if kind == KindPerson {
		allowed["qq"], allowed["names"], allowed["knows_ai"] = true, true, true
	}
	seen := map[string]bool{}
	lines := strings.Split(head, "\n")
	for i := 0; i < len(lines); i++ {
		l := stripComment(lines[i])
		if strings.TrimSpace(l) == "" {
			continue
		}
		k, v, ok := strings.Cut(l, ":")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") {
			return bad("头的第 %d 行不是“字段: 值”", i)
		}
		if !allowed[k] {
			return bad("不认识的字段 %q", k)
		}
		if seen[k] {
			return bad("字段 %q 重复", k)
		}
		seen[k] = true
		switch k {
		case "qq":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n != id {
				return bad("qq 与文件名不一致")
			}
		case "names":
			var names []string
			if v == "" { // 块列表：后面若干行“- 名字”
				for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "- ") {
					i++
					names = append(names, unquote(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(stripComment(lines[i])), "- "))))
				}
			} else {
				if !strings.HasPrefix(v, "[") || !strings.HasSuffix(v, "]") {
					return bad("names 应写成 [名字1, 名字2]")
				}
				for _, x := range strings.Split(v[1:len(v)-1], ",") {
					if x = unquote(strings.TrimSpace(x)); x != "" {
						names = append(names, x)
					}
				}
			}
			for _, x := range names {
				if x == "" {
					return bad("names 中有空的名字")
				}
			}
			e.Names = names
		case "knows_ai":
			switch v {
			case "true":
				t := true
				e.KnowsAI = &t
			case "false":
				f := false
				e.KnowsAI = &f
			default:
				return bad("knows_ai 只能是 true 或 false")
			}
		case "scope":
			if v != ScopeAll && v != ScopeMaintainer {
				return bad("scope 只能是 all 或 maintainer")
			}
			e.Scope = v
		}
	}
	if kind == KindPerson && !seen["qq"] {
		return bad("缺少 qq")
	}
	for _, l := range strings.Split(body, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		e.Facts = append(e.Facts, l)
	}
	return e, nil
}

// stripComment 去掉 YAML 行尾的“ # 注释”。
func stripComment(l string) string {
	if i := strings.Index(l, " #"); i >= 0 {
		return l[:i]
	}
	if strings.HasPrefix(strings.TrimSpace(l), "#") {
		return ""
	}
	return l
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

// VisibleIn 判断这个条目能不能带入某个会话：scope=maintainer 只在维护者的会话中（04 §4.5）。
func (e Entry) VisibleIn(maintainerChat bool) bool { return e.Scope == ScopeAll || maintainerChat }
