package reflect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

const exportOwner = "qq_bridge:mind:v1"

type tree struct {
	rev int64
	docs []store.MindDoc
	memories []store.Memory
	stats []store.DailyStat
}

func (s *Service) Export(ctx context.Context) error {
	return s.ExportJob(ctx, store.Job{})
}

func (s *Service) ExportJob(ctx context.Context, j store.Job) error {
	var t tree
	err := s.DB.View(ctx, func(q store.Querier) error {
		st, _, err := store.Get[store.MindExportState](ctx, q, "id=1")
		if err != nil {
			return err
		}
		t.rev = st.CurrentRev
		if t.docs, err = store.List[store.MindDoc](ctx, q, "doc_id", 0, ""); err != nil {
			return err
		}
		if t.memories, err = store.List[store.Memory](ctx, q, "source_chat,mem_id", 0, "deleted=0"); err != nil {
			return err
		}
		t.stats, err = store.List[store.DailyStat](ctx, q, "day", 0, "")
		return err
	})
	if err != nil {
		return err
	}
	next := s.sibling("next." + strconv.FormatInt(t.rev, 10) + "." + core.NewID("dir"))
	if err = os.Mkdir(next, 0700); err != nil {
		return err
	}
	defer os.RemoveAll(next)
	if err = os.WriteFile(filepath.Join(next, ".export_owner"), []byte(exportOwner), 0600); err != nil {
		return err
	}
	if err = t.render(next); err != nil {
		return err
	}
	return s.install(ctx, next, t.rev, j)
}

var unsafeName = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

func (t tree) render(root string) error {
	for _, name := range []string{"diary", "overview", "stats", "memories/by-chat"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			return err
		}
	}
	write := func(name, body string) error {
		if !filepath.IsLocal(name) {
			return errors.New("非法导出路径")
		}
		return os.WriteFile(filepath.Join(root, name), []byte(body), 0600)
	}
	if err := write("self.md", ""); err != nil {
		return err
	}
	for _, d := range t.docs {
		name := "self.md"
		if d.DocID != "self" {
			kind, day, ok := strings.Cut(d.DocID, ":")
			if !ok || (kind != "diary" && kind != "overview") || unsafeName.MatchString(day) {
				return errors.New("非法文档标识")
			}
			name = kind + "/" + day + ".md"
		}
		if err := write(name, d.Content); err != nil {
			return err
		}
	}
	for _, d := range t.stats {
		if unsafeName.MatchString(d.Day) {
			return errors.New("非法统计日期")
		}
		raw, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return err
		}
		if err = write("stats/" + d.Day + ".md", "# " + d.Day + "\n\n    " + strings.ReplaceAll(string(raw), "\n", "\n    ") + "\n"); err != nil {
			return err
		}
	}
	byChat := map[string]*strings.Builder{}
	var chats []string
	for _, m := range t.memories {
		name := unsafeName.ReplaceAllString(string(m.SourceChat), "_")
		if byChat[name] == nil {
			chats = append(chats, name)
			byChat[name] = new(strings.Builder)
		}
		var labels []string
		if m.Tier != "" && m.Tier != "permanent" {
			labels = append(labels, m.Tier)
		}
		if m.DisclosureLevel != "" {
			labels = append(labels, m.DisclosureLevel)
		}
		suffix := ""
		if len(labels) > 0 {
			suffix = " [" + strings.Join(labels, " | ") + "]"
		}
		fmt.Fprintf(byChat[name], "## %s (%s)%s\n\n%s\n\n", m.Title, m.MemID, suffix, m.Content)
	}
	sort.Strings(chats)
	var index strings.Builder
	for _, name := range chats {
		path := "by-chat/" + name + ".md"
		if err := write("memories/" + path, byChat[name].String()); err != nil {
			return err
		}
		fmt.Fprintf(&index, "- [%s](%s)\n", name, path)
	}
	if err := write("memories/index.md", index.String()); err != nil {
		return err
	}
	return write(".export_rev", strconv.FormatInt(t.rev, 10))
}

func (s *Service) sibling(suffix string) string {
	return filepath.Join(filepath.Dir(s.dir), "." + filepath.Base(s.dir) + "." + suffix)
}

func (s *Service) diskRev() int64 {
	b, err := os.ReadFile(filepath.Join(s.dir, ".export_rev"))
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return max(n, 0)
}

// 同时持有互斥锁直到 SQLite 提交。目录已就位时，数据库失败也不能撤回目录。
func (s *Service) install(ctx context.Context, next string, rev int64, j store.Job) error {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	if err := s.checkDir(); err != nil {
		return err
	}
	defer os.RemoveAll(next)
	st, _, err := store.Get[store.MindExportState](ctx, s.DB, "id=1")
	if err != nil {
		return err
	}
	disk := s.diskRev()
	if rev <= max(st.ExportedRev, disk) {
		return s.advance(ctx, j, max(st.ExportedRev, disk))
	}
	prev := s.sibling("prev")
	if _, err = os.Stat(s.dir); os.IsNotExist(err) {
		if err = s.rename(prev, s.dir); err != nil && !os.IsNotExist(err) {
			return err
		}
		if restored := s.diskRev(); rev <= restored {
			return s.advance(ctx, j, restored)
		}
	}
	if err = os.RemoveAll(prev); err != nil {
		return err
	}
	moved := false
	if err = s.rename(s.dir, prev); err == nil { moved = true } else if !os.IsNotExist(err) { return err }
	if err = s.rename(next, s.dir); err != nil {
		if moved {
			err = errors.Join(err, s.rename(prev, s.dir))
		}
		c := context.WithoutCancel(ctx)
		save := s.DB.Write(c, func(tx *store.Tx) error {
			_, e := store.Update[store.MindExportState](c, tx, map[string]any{"last_error": err.Error()}, "id=1")
			return e
		})
		return errors.Join(err, save)
	}
	if err = os.RemoveAll(prev); err != nil {
		return err
	}
	return s.advance(ctx, j, rev)
}

func (s *Service) advance(ctx context.Context, j store.Job, rev int64) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		st, _, err := store.Get[store.MindExportState](ctx, tx, "id=1")
		if err != nil {
			return err
		}
		rev = max(rev, st.ExportedRev)
		if _, err = store.Update[store.MindExportState](ctx, tx, map[string]any{
			"exported_rev": rev, "last_exported_at": store.Ms(s.Clock.Now()), "last_error": ""}, "id=1"); err != nil { return err }
		if j.ID != "" {
			if err := s.Scheduler.FinishRevisionTx(ctx, tx, j); err != nil {
				return err
			}
		}
		if st.CurrentRev > rev {
			return s.scheduleExport(ctx, tx)
		}
		return nil
	})
}

// 正式目录和备份需要有效修订号。构建中的临时目录也接受独立所有权标记。
func checkOwned(dir string, building bool) error {
	fi, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("导出路径不是普通目录 %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return err
	}
	if building {
		owner := filepath.Join(dir, ".export_owner")
		if info, err := os.Lstat(owner); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(exportOwner)) {
			if raw, err := os.ReadFile(owner); err == nil && string(raw) == exportOwner {
				return nil
			}
		}
	}
	marker := filepath.Join(dir, ".export_rev")
	fi, err = os.Lstat(marker)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 32 {
		return fmt.Errorf("拒绝接管非空目录 %s，缺少有效导出标记", dir)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	rev, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || rev < 0 {
		return fmt.Errorf("无效导出修订号 %s", dir)
	}
	return nil
}

var nextSuffix = regexp.MustCompile(`^[0-9]+\.dir_[0-9A-HJKMNP-TV-Z]{26}$`)

func (s *Service) checkDir() error {
	rel := s.Config.Reflect.ExportDir
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return errors.New("非法导出目录")
	}
	parent := filepath.Dir(s.dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(s.Config.Paths.Data)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	if filepath.Join(root, filepath.Dir(rel)) != resolved {
		return errors.New("导出目录的父路径不能经过符号链接")
	}
	probe, err := os.MkdirTemp(parent, ".export-check-")
	if err != nil {
		return err
	}
	if err = os.Remove(probe); err != nil {
		return err
	}
	if err := checkOwned(s.dir, false); err != nil {
		return err
	}
	if err := checkOwned(s.sibling("prev"), false); err != nil {
		return err
	}
		abs, err := filepath.Abs(s.dir)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && strings.ReplaceAll(fields[4], `\040`, " ") == abs {
			return errors.New("导出目录不能是挂载点，请挂载其父目录")
		}
	}
	return nil
}

func (s *Service) Recover(ctx context.Context) error {
	s.exportMu.Lock()
	defer s.exportMu.Unlock()
	if err := s.checkDir(); err != nil {
		return err
	}
	prev := s.sibling("prev")
	if _, err := os.Stat(s.dir); os.IsNotExist(err) {
		if err = s.rename(prev, s.dir); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if err != nil { return err }
	if err := os.RemoveAll(prev); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(s.dir))
	if err != nil {
		return err
	}
	for _, e := range entries {
		suffix, match := strings.CutPrefix(e.Name(), filepath.Base(s.sibling("next.")))
		path := filepath.Join(filepath.Dir(s.dir), e.Name())
		if e.IsDir() && match && nextSuffix.MatchString(suffix) && checkOwned(path, true) == nil {
			if err = os.RemoveAll(path); err != nil {
				return err
			}
		}
	}
	disk := s.diskRev()
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		st, _, err := store.Get[store.MindExportState](ctx, tx, "id=1")
		if err != nil {
			return err
		}
		if disk > st.ExportedRev {
			if _, err = store.Update[store.MindExportState](ctx, tx, map[string]any{"exported_rev": disk, "last_error": "", "last_exported_at": store.Ms(s.Clock.Now())}, "id=1"); err != nil {
				return err
			}
		}
		if disk != st.CurrentRev {
			// 阅读版被移除或损坏时创建新修订号，不降低水位。
			if st.CurrentRev <= max(disk, st.ExportedRev) {
				if _, err = store.Update[store.MindExportState](ctx, tx, map[string]any{"current_rev": max(disk, st.ExportedRev) + 1}, "id=1"); err != nil {
					return err
				}
			}
			if err = s.scheduleExport(ctx, tx); err != nil {
				return err
			}
		}
		// 全新数据库没有错过上一业务日，第一次运行安排在下一个截止点。
		if n, err := store.Count[store.Message](ctx, tx, ""); err != nil { return err } else if n == 0 && st.CurrentRev == 0 {
			now := s.Clock.Now().In(zone)
			t, err := time.Parse("15:04", s.Config.Reflect.CutoffTime)
			if err != nil {
				return err
			}
			due := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, zone)
			if !due.After(now) {
				due = due.AddDate(0, 0, 1)
			}
			if _, err = s.Scheduler.Schedule(ctx, tx, scheduler.JobSpec{Kind: core.JobReflectionDaily, DedupeKey: "periodic:" + core.JobReflectionDaily, DueAt: due, OnExists: scheduler.Keep}); err != nil {
				return err
			}
		}
		rs, err := store.List[store.ReflectionRun](ctx, tx, "cutoff_at", 0, "state IN ('running','pending')")
		if err != nil {
			return err
		}
		for _, r := range rs {
			if r.State == "running" {
				if err = discardFamiliarity(ctx, tx, r.BatID); err != nil {
					return err
				}
				if _, err = store.Update[store.Batch](ctx, tx, map[string]any{"state": "discarded"}, "bat_id=? AND state='open'", r.BatID); err != nil {
					return err
				}
				if _, err = store.Update[store.ReflectionRun](ctx, tx, map[string]any{"state": "pending"}, "run_id=?", r.RunID); err != nil {
					return err
				}
			}
			if _, err = s.Scheduler.Schedule(ctx, tx, job(r.RunID, s.Clock.Now())); err != nil {
				return err
			}
		}
		return nil
	})
}
