// Package store 是唯一接触数据库的包（00 §2、T-20）。它只负责“怎么写”；“谁有权改”由 00 §4.3 的归属表决定，
// 各模块通过这里的函数读写自己的表。
//
// 约定：
//   - 每张表一个模型（带 gorm 标签），读写通过 crud.go 中的通用方法；新增一张表只需要写模型。
//   - 更新只用“条件 + 字段表”（updateWhere），不用 Save 和 Updates(结构体)：后者会跳过零值字段。
//   - SQL 尽量用标准写法，保留将来换 PostgreSQL 的退路；只适用于 SQLite 的部分集中在 Open、迁移和 search.go。
//   - 迁移是带版本号的 SQL 文件，不用 AutoMigrate；schema_test 检查模型与表结构一致。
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
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// DB 持有一个写连接和一个读连接池（00 §4.2）。写入集中在一个连接上。
type DB struct {
	wsql *sql.DB
	rsql *sql.DB
	w    *gorm.DB
	r    *gorm.DB
	mu   sync.Mutex // 进程内的写事务串行
}

// Tx 是一个写事务。只能在 DB.Write 的回调中使用。
type Tx struct {
	g *gorm.DB
	rollbackAudit []Decision
}

// AuditDecision 即使调用方因拒绝操作回滚，仍保留安全审计。
func (t *Tx) AuditDecision(ctx context.Context, d Decision) error {
	t.rollbackAudit = append(t.rollbackAudit, d)
	return t.InsertDecision(ctx, d)
}

// ErrSchemaNewer 表示数据库版本高于程序版本，拒绝启动（00 §4.2）。
var ErrSchemaNewer = errors.New("数据库版本高于程序版本")

// SQLite 专有的连接设置：WAL、忙等待、写事务立即加锁。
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

func wrap(conn *sql.DB) (*gorm.DB, error) {
	// 日志一律关闭：SQL 参数中可能有聊天正文，不能进入普通日志（00 §7.4）。错误照常返回。
	return gorm.Open(sqlite.Dialector{Conn: conn}, &gorm.Config{
		SkipDefaultTransaction: true,
		Logger:                 logger.Default.LogMode(logger.Silent),
		NowFunc:                func() time.Time { return time.Now() },
	})
}

// Open 打开数据库并执行迁移。
func Open(ctx context.Context, path string) (*DB, error) {
	wsql, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, err
	}
	wsql.SetMaxOpenConns(1)
	db := &DB{wsql: wsql}
	if err := db.migrate(ctx); err != nil {
		wsql.Close()
		return nil, err
	}
	rsql, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		wsql.Close()
		return nil, err
	}
	rsql.SetMaxOpenConns(4)
	db.rsql = rsql
	if db.w, err = wrap(wsql); err != nil {
		db.Close()
		return nil, err
	}
	if db.r, err = wrap(rsql); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// OpenReadOnly 只读打开（离线自检用，12 §5）。不执行迁移。
func OpenReadOnly(ctx context.Context, path string) (*DB, error) {
	rsql, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	db := &DB{rsql: rsql}
	if db.r, err = wrap(rsql); err != nil {
		rsql.Close()
		return nil, err
	}
	return db, rsql.PingContext(ctx)
}

func (db *DB) Close() error {
	var errs []error
	if db.rsql != nil {
		errs = append(errs, db.rsql.Close())
	}
	if db.wsql != nil {
		errs = append(errs, db.wsql.Close())
	}
	return errors.Join(errs...)
}

// read 返回读连接上的查询。
func (db *DB) read(ctx context.Context) *gorm.DB { return db.r.WithContext(ctx) }

// Write 在一个写事务中执行 fn。fn 返回错误时回滚。
func (db *DB) Write(ctx context.Context, fn func(*Tx) error) error {
	if db.w == nil {
		return errors.New("只读打开的数据库不能写入")
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	var tx Tx
	err := db.w.WithContext(ctx).Transaction(func(g *gorm.DB) error {
		tx.g = g
		return fn(&tx)
	})
	if err != nil && len(tx.rollbackAudit) > 0 {
		c := context.WithoutCancel(ctx)
		audit := Tx{g: db.w}
		for _, d := range tx.rollbackAudit {
			err = errors.Join(err, audit.InsertDecision(c, d))
		}
	}
	return err
}

// q 返回事务中带 ctx 的查询。
func (t *Tx) q(ctx context.Context) *gorm.DB { return t.g.WithContext(ctx) }

// SchemaVersion 返回当前数据库版本。
func (db *DB) SchemaVersion(ctx context.Context) (int, error) {
	var v sql.NullInt64
	err := db.rsql.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&v)
	return int(v.Int64), err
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

// migrate 按版本号顺序执行迁移（00 §4.2）。数据库版本高于程序时拒绝。
func (db *DB) migrate(ctx context.Context) error { return db.migrateTo(ctx, 0) }

// migrateTo 迁移到 upTo 为止；0 表示全部。升级测试用它造出旧版本的数据库。
func (db *DB) migrateTo(ctx context.Context, upTo int) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	if _, err := db.wsql.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at BIGINT NOT NULL)`); err != nil {
		return err
	}
	var cur sql.NullInt64
	if err := db.wsql.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&cur); err != nil {
		return err
	}
	if len(ms) > 0 && int(cur.Int64) > ms[len(ms)-1].version {
		return fmt.Errorf("%w：数据库 %d，程序 %d", ErrSchemaNewer, cur.Int64, ms[len(ms)-1].version)
	}
	for _, m := range ms {
		if m.version <= int(cur.Int64) {
			continue
		}
		if upTo > 0 && m.version > upTo {
			break
		}
		tx, err := db.wsql.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("迁移 %s：%w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version(version,name,applied_at) VALUES(?,?,?)`, m.version, m.name, time.Now().UnixMilli()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
