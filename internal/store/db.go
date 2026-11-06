// Package store 是唯一接触 SQL 的包（00 §2、T-20）。它只负责“怎么写”；“谁有权改”由 00 §4.3 的归属表决定，
// 各模块通过这里的函数读写自己的表。
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// DB 持有一个写连接和一个读连接池（00 §4.2）。写入集中在一个连接上。
type DB struct {
	w  *sql.DB
	r  *sql.DB
	mu sync.Mutex // 进程内的写事务串行
}

// Tx 是一个写事务。只能在 DB.Write 的回调中使用。
type Tx struct{ tx *sql.Tx }

// ErrSchemaNewer 表示数据库版本高于程序版本，拒绝启动（00 §4.2）。
var ErrSchemaNewer = errors.New("数据库版本高于程序版本")

func dsn(path string, write bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if write {
		q.Add("_txlock", "immediate")
	} else {
		q.Add("_pragma", "query_only(1)")
	}
	return "file:" + path + "?" + q.Encode()
}

// Open 打开数据库并执行迁移。
func Open(ctx context.Context, path string) (*DB, error) {
	w, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	db := &DB{w: w}
	if err := db.migrate(ctx); err != nil {
		w.Close()
		return nil, err
	}
	r, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	db.r = r
	return db, nil
}

// OpenReadOnly 只读打开（离线自检用，12 §5）。不执行迁移。
func OpenReadOnly(ctx context.Context, path string) (*DB, error) {
	r, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	return &DB{r: r}, r.PingContext(ctx)
}

func (db *DB) Close() error {
	var errs []error
	if db.r != nil {
		errs = append(errs, db.r.Close())
	}
	if db.w != nil {
		errs = append(errs, db.w.Close())
	}
	return errors.Join(errs...)
}

// Write 在一个写事务中执行 fn。fn 返回错误时回滚。
func (db *DB) Write(ctx context.Context, fn func(*Tx) error) error {
	if db.w == nil {
		return errors.New("只读打开的数据库不能写入")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	tx, err := db.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(&Tx{tx}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (t *Tx) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, q, args...)
}

func (t *Tx) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, q, args...)
}

func (t *Tx) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, q, args...)
}

// SchemaVersion 返回当前数据库版本。
func (db *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := db.r.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_version`).Scan(&v)
	return v, err
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	ents, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range ents {
		n := e.Name()
		v, err := strconv.Atoi(strings.SplitN(n, "_", 2)[0])
		if err != nil {
			return nil, fmt.Errorf("迁移文件名不对：%s", n)
		}
		b, err := migrationFS.ReadFile("migrations/" + n)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{v, n, string(b)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// LatestVersion 是程序内置的最高迁移版本。
func LatestVersion() int {
	ms, err := loadMigrations()
	if err != nil || len(ms) == 0 {
		return 0
	}
	return ms[len(ms)-1].version
}

func (db *DB) migrate(ctx context.Context) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	if _, err := db.w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	var cur int
	if err := db.w.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM schema_version`).Scan(&cur); err != nil {
		return err
	}
	if len(ms) > 0 && cur > ms[len(ms)-1].version {
		return fmt.Errorf("%w：数据库 %d，程序 %d", ErrSchemaNewer, cur, ms[len(ms)-1].version)
	}
	for _, m := range ms {
		if m.version <= cur {
			continue
		}
		err := db.Write(ctx, func(t *Tx) error {
			if _, err := t.exec(ctx, m.sql); err != nil {
				return fmt.Errorf("迁移 %s：%w", m.name, err)
			}
			_, err := t.exec(ctx, `INSERT INTO schema_version(version,name,applied_at) VALUES(?,?,strftime('%s','now')*1000)`, m.version, m.name)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}
