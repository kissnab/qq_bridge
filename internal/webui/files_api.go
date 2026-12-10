package webui

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var safeDocNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}\.md$`)

type docEntry struct {
	Path      string `json:"path"`      // 相对路径，如 identity/base.md、relations/people/12345.md
	Category  string `json:"category"`  // identity | readme | people | groups
	Name      string `json:"name"`      // 文件名（不含 .md 时前端可展示）
	Exists    bool   `json:"exists"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Deletable bool   `json:"deletable"`
}

func (s *Server) resolveSafeDocPath(rel string) (cleanRel string, absPath string, category string, deletable bool, err error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	rel = strings.TrimPrefix(rel, "/")
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", "", "", false, errors.New("非法文档路径")
		}
	}
	cleanRel = path.Clean(rel)
	if cleanRel == "." || strings.HasPrefix(cleanRel, "../") || strings.Contains(cleanRel, "/../") {
		return "", "", "", false, errors.New("非法文档路径")
	}

	switch {
	case cleanRel == "identity/base.md":
		category = "identity"
		deletable = false
	case cleanRel == "relations/README.md":
		category = "readme"
		deletable = false
	case strings.HasPrefix(cleanRel, "relations/people/"):
		base := strings.TrimPrefix(cleanRel, "relations/people/")
		if strings.Contains(base, "/") || !safeDocNameRe.MatchString(base) {
			return "", "", "", false, errors.New("人物关系文件名不合法（仅允许字母/数字/下划线/连字符，并以 .md 结尾）")
		}
		category = "people"
		deletable = true
	case strings.HasPrefix(cleanRel, "relations/groups/"):
		base := strings.TrimPrefix(cleanRel, "relations/groups/")
		if strings.Contains(base, "/") || !safeDocNameRe.MatchString(base) {
			return "", "", "", false, errors.New("群聊关系文件名不合法（仅允许字母/数字/下划线/连字符，并以 .md 结尾）")
		}
		category = "groups"
		deletable = true
	default:
		return "", "", "", false, errors.New("只允许访问 identity/base.md、relations/README.md 及 relations/people|groups/*.md")
	}

	absPath = filepath.Join(s.opts.RootDir, filepath.FromSlash(cleanRel))
	// 防止符号链接逃逸出 RootDir
	if err := ensureInsideRoot(s.opts.RootDir, absPath); err != nil {
		return "", "", "", false, err
	}
	return cleanRel, absPath, category, deletable, nil
}

func ensureInsideRoot(root, target string) error {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = filepath.Clean(root)
	}
	// 如果目标本身存在则解析目标；否则解析最近的已存在父目录
	check := target
	for {
		if _, err := os.Lstat(check); err == nil {
			realTarget, rerr := filepath.EvalSymlinks(check)
			if rerr != nil {
				return errors.New("路径解析失败")
			}
			rel, rerr := filepath.Rel(realRoot, realTarget)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return errors.New("拒绝访问目录之外的符号链接")
			}
			return nil
		}
		parent := filepath.Dir(check)
		if parent == check {
			return errors.New("目标路径超出根目录")
		}
		check = parent
	}
}

func (s *Server) handleListDocs(w http.ResponseWriter, r *http.Request) {
	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	entries := make([]docEntry, 0, 16)
	addFixed := func(rel, cat, name string) {
		abs := filepath.Join(s.opts.RootDir, filepath.FromSlash(rel))
		e := docEntry{Path: rel, Category: cat, Name: name, Deletable: false}
		if fi, err := os.Stat(abs); err == nil && !fi.IsDir() {
			e.Exists = true
			e.Size = fi.Size()
			e.UpdatedAt = fi.ModTime().Format(time.RFC3339)
		}
		entries = append(entries, e)
	}
	addFixed("identity/base.md", "identity", "base.md")
	addFixed("relations/README.md", "readme", "README.md")

	scanDir := func(subRel, cat string) {
		dir := filepath.Join(s.opts.RootDir, filepath.FromSlash(subRel))
		des, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		var names []string
		for _, de := range des {
			if de.IsDir() || !safeDocNameRe.MatchString(de.Name()) {
				continue
			}
			names = append(names, de.Name())
		}
		sort.Strings(names)
		for _, n := range names {
			abs := filepath.Join(dir, n)
			if err := ensureInsideRoot(s.opts.RootDir, abs); err != nil {
				continue
			}
			e := docEntry{
				Path:      subRel + "/" + n,
				Category:  cat,
				Name:      n,
				Exists:    true,
				Deletable: true,
			}
			if fi, err := os.Stat(abs); err == nil {
				e.Size = fi.Size()
				e.UpdatedAt = fi.ModTime().Format(time.RFC3339)
			}
			entries = append(entries, e)
		}
	}
	scanDir("relations/people", "people")
	scanDir("relations/groups", "groups")

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"items": entries,
	})
}

func (s *Server) handleGetDocFile(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	cleanRel, absPath, cat, deletable, err := s.resolveSafeDocPath(rel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	b, err := os.ReadFile(absPath)
	exists := true
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			exists = false
			b = nil
		} else {
			writeError(w, http.StatusInternalServerError, "读取文档失败："+err.Error())
			return
		}
	}
	var updatedAt string
	if fi, serr := os.Stat(absPath); serr == nil {
		updatedAt = fi.ModTime().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"path":       cleanRel,
		"category":   cat,
		"exists":     exists,
		"deletable":  deletable,
		"content":    string(b),
		"size":       len(b),
		"updated_at": updatedAt,
	})
}

func (s *Server) handleSaveDocFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cleanRel, absPath, cat, deletable, err := s.resolveSafeDocPath(req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 基础身份不允许保存为空（会导致 bridge 拒绝开口）
	if cleanRel == "identity/base.md" && strings.TrimSpace(req.Content) == "" {
		writeError(w, http.StatusBadRequest, "基础身份 base.md 不能为空（留空会导致她拒绝发言）")
		return
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	if cleanRel == "identity/base.md" {
		if old, rerr := os.ReadFile(absPath); rerr == nil && len(old) > 0 {
			_ = atomicWriteFile(absPath+".bak", old, 0o644)
		}
	}
	if err := writePreservingInode(absPath, []byte(req.Content), 0o644); err != nil {
		writeError(w, http.StatusInternalServerError, "保存文档失败："+err.Error())
		return
	}
	s.log.Info("已保存文档", "path", cleanRel, "bytes", len(req.Content))

	var updatedAt string
	if fi, serr := os.Stat(absPath); serr == nil {
		updatedAt = fi.ModTime().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"path":       cleanRel,
		"category":   cat,
		"deletable":  deletable,
		"size":       len(req.Content),
		"updated_at": updatedAt,
		"hot_reload": true, // identity/base.md 与 relations/*.md 均在下一次唤醒实时读取
	})
}

func (s *Server) handleDeleteDocFile(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	cleanRel, absPath, _, deletable, err := s.resolveSafeDocPath(rel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !deletable {
		writeError(w, http.StatusForbidden, fmt.Sprintf("不允许删除受保护文档 %s", cleanRel))
		return
	}

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	if err := os.Remove(absPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "文档不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "删除文档失败："+err.Error())
		return
	}
	s.log.Info("已删除关系文档", "path", cleanRel)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": cleanRel})
}
