package reflect

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func TestExportFailureMonotonicAndRecovery(t *testing.T) {
	ctx := t.Context()
	s, _ := setup(t)
	setRev := func(n int64) {
		check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
			_, err := store.Update[store.MindExportState](ctx, tx, map[string]any{"current_rev": n}, "id=1")
			return err
		}))
	}
	check(t, s.Recover(ctx))
	s.Memory.OnPublished = s.Changed
	put(t, s, store.Memory{MemID: "m", VerID: "v", SourceChat: core.GroupChat(7), Content: "最后一条", Tags: []string{}, Subjects: []string{}, Scope: json.RawMessage(`[]`)})
	setRev(9)
	check(t, s.Export(ctx))
	owner, err := os.ReadFile(filepath.Join(s.dir, ".export_owner"))
	if err != nil || string(owner) != exportOwner {
		t.Fatal("缺少构建所有权标记", err)
	}
	file := filepath.Join(s.dir, "memories", "by-chat", "qq_g_7.md")
	_, err = os.Stat(file)
	check(t, err)
	_, err = s.Memory.RevokeMemory(ctx, "m", "test")
	check(t, err)
	j := get[store.Job](t, s, "kind='mind_export' AND state='pending'")
	check(t, s.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "running"}, "job_id=?", j.ID)
		return err
	}))
	check(t, s.ExportJob(ctx, j))
	get[store.Job](t, s, "job_id=? AND state='done'", j.ID)
	if _, err = os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("残留已删除分组")
	}

	raw, err := sql.Open("sqlite", filepath.Join(s.Config.Paths.Data, "test.db"))
	check(t, err)
	defer raw.Close()
	setRev(12)
	_, err = raw.Exec(`CREATE TRIGGER fail_rev BEFORE UPDATE OF exported_rev ON mind_export_state
		BEGIN SELECT RAISE(ABORT,'export test'); END`)
	check(t, err)
	if err = s.Export(ctx); err == nil || s.diskRev() != 12 {
		t.Fatal("切换后数据库失败", err, s.diskRev())
	}
	if get[store.MindExportState](t, s, "id=1").ExportedRev != 10 {
		t.Fatal("数据库水位")
	}
	_, err = raw.Exec("DROP TRIGGER fail_rev")
	check(t, err)
	late := s.sibling("next.11." + core.NewID("dir"))
	check(t, os.Mkdir(late, 0700))
	check(t, s.install(ctx, late, 11, store.Job{}))
	if s.diskRev() != 12 || get[store.MindExportState](t, s, "id=1").ExportedRev != 12 {
		t.Fatal("水位倒退")
	}

	setRev(13)
	s.rename = func(from, to string) error {
		if to == s.dir && from != s.sibling("prev") {
			return errors.New("rename test")
		}
		return os.Rename(from, to)
	}
	if err = s.Export(ctx); err == nil || s.diskRev() != 12 {
		t.Fatal("未恢复旧目录", err)
	}
	s.rename = os.Rename
	check(t, s.Export(ctx))
	if s.diskRev() != 13 {
		t.Fatal("未重试")
	}
	check(t, os.Rename(s.dir, s.sibling("prev")))
	check(t, os.Mkdir(late, 0700))
	check(t, s.Recover(ctx))
	if s.diskRev() != 13 {
		t.Fatal("崩溃恢复")
	}
	if _, err = os.Stat(late); !os.IsNotExist(err) {
		t.Fatal("临时目录残留")
	}
}

func TestRecoverInterruptedPrivateExport(t *testing.T) {
	s, _ := setup(t)
	next := s.sibling("next.7." + core.NewID("dir"))
	check(t, os.Mkdir(next, 0700))
	check(t, os.WriteFile(filepath.Join(next, ".export_owner"), []byte(exportOwner), 0600))
	check(t, os.Mkdir(filepath.Join(next, "diary"), 0700))
	check(t, os.WriteFile(filepath.Join(next, "diary", "private.md"), []byte("私密日记"), 0600))
	// 渲染中断，尚未写入 .export_rev。
	check(t, s.Recover(t.Context()))
	if _, err := os.Lstat(next); !os.IsNotExist(err) {
		t.Fatalf("未清除中断的导出目录：%v", err)
	}
}

func TestExportRefusesUnownedDirectories(t *testing.T) {
	for _, name := range []string{"target", "prev", "next"} {
		t.Run(name, func(t *testing.T) {
			s, _ := setup(t)
			ctx := t.Context()
			path := s.dir
			if name == "prev" {
				path = s.sibling("prev")
			}
			if name == "next" {
				path = s.sibling("next.1." + core.NewID("dir"))
			}
			check(t, os.Mkdir(path, 0700))
			file := filepath.Join(path, "backup")
			check(t, os.WriteFile(file, []byte("用户备份"), 0600))
			check(t, s.DB.Write(ctx, func(tx *store.Tx) error { return s.Changed(ctx, tx) }))
			for _, err := range []error{s.Recover(ctx), s.Export(ctx)} {
				if (err == nil) != (name == "next") {
					t.Fatal(name, err)
				}
			}
			data, err := os.ReadFile(file)
			if err != nil || string(data) != "用户备份" {
				t.Fatal(err, string(data))
			}
		})
	}
}
