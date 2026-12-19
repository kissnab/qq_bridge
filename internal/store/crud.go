package store

import (
	"context"
	"errors"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// 通用的增删改查。传入模型就能读写对应的表；新增一张表只需要写模型。
// 这几个方法把约定固定下来：找不到返回 ok=false；更新只接受条件和字段表；冲突时不写入用标准的 ON CONFLICT。

// insert 写入一行。
func insert[T any](g *gorm.DB, v *T) error { return g.Create(v).Error }

// insertIgnore 写入一行；违反唯一约束时不写入，返回 inserted=false（SQLite 和 PostgreSQL 都支持 ON CONFLICT DO NOTHING）。
func insertIgnore[T any](g *gorm.DB, v *T) (bool, error) {
	res := g.Clauses(clause.OnConflict{DoNothing: true}).Create(v)
	return res.RowsAffected == 1, res.Error
}

// get 按条件取一行。找不到时 ok=false，不是错误。
func get[T any](g *gorm.DB, query string, args ...any) (T, bool, error) {
	var v T
	err := g.Where(query, args...).Take(&v).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return v, false, nil
	}
	return v, err == nil, err
}

// list 按条件取多行。order 为空时不排序；limit<=0 时不限。
func list[T any](g *gorm.DB, order string, limit int, query string, args ...any) ([]T, error) {
	var out []T
	q := g
	if query != "" {
		q = q.Where(query, args...)
	}
	if order != "" {
		q = q.Order(order)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	return out, q.Find(&out).Error
}

// count 统计行数。
func count[T any](g *gorm.DB, query string, args ...any) (int64, error) {
	var n int64
	q := g.Model(new(T))
	if query != "" {
		q = q.Where(query, args...)
	}
	return n, q.Count(&n).Error
}

// updateWhere 按条件更新若干列，返回改了几行。状态变化都用它做“比较后更新”：条件中带上原来的状态，
// 改了 0 行就说明状态已被别处改变。set 中的时间用 ms() 转为毫秒。
func updateWhere[T any](g *gorm.DB, set map[string]any, query string, args ...any) (int64, error) {
	res := g.Model(new(T)).Where(query, args...).Updates(set)
	return res.RowsAffected, res.Error
}

// deleteWhere 按条件删除。
func deleteWhere[T any](g *gorm.DB, query string, args ...any) (int64, error) {
	res := g.Where(query, args...).Delete(new(T))
	return res.RowsAffected, res.Error
}

// ms 把时间转为库中保存的毫秒（00 §3.4）。零值为 0。
func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// columnsOf 返回模型的列名（schema_test 用）。
func columnsOf(model any) ([]string, error) {
	s, err := schema.Parse(model, &sync.Map{}, schema.NamingStrategy{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range s.Fields {
		if f.DBName != "" {
			out = append(out, f.DBName)
		}
	}
	return out, nil
}

// Querier 是可以读的对象：*DB（读连接）或 *Tx（写事务内）。只有 store 的类型能满足它。
type Querier interface {
	gormDB(ctx context.Context) *gorm.DB
}

func (db *DB) gormDB(ctx context.Context) *gorm.DB { return db.read(ctx) }
func (t *Tx) gormDB(ctx context.Context) *gorm.DB  { return t.q(ctx) }

// 以下是导出给各模块的通用方法：传入模型和条件就能读写对应的表（P-29）。
// 条件用标准 SQL 的写法（例如 "chat = ? AND state IN ?"）；表的归属仍按 00 §4.3，谁的表谁来写。

// Insert 写入一行。
func Insert[T any](ctx context.Context, tx *Tx, v *T) error { return insert(tx.q(ctx), v) }

// InsertIgnore 写入一行；违反唯一约束时不写入，返回 false。
func InsertIgnore[T any](ctx context.Context, tx *Tx, v *T) (bool, error) {
	return insertIgnore(tx.q(ctx), v)
}

// Get 按条件取一行，找不到时 ok=false。
func Get[T any](ctx context.Context, q Querier, cond string, args ...any) (T, bool, error) {
	return get[T](q.gormDB(ctx), cond, args...)
}

// List 按条件取多行；cond 为空时取全部。
func List[T any](ctx context.Context, q Querier, order string, limit int, cond string, args ...any) ([]T, error) {
	return list[T](q.gormDB(ctx), order, limit, cond, args...)
}

// Count 统计行数。
func Count[T any](ctx context.Context, q Querier, cond string, args ...any) (int64, error) {
	return count[T](q.gormDB(ctx), cond, args...)
}

// Update 按条件更新若干列，返回改了几行。状态变化在条件里带上原来的状态（比较后更新）。时间用 Ms 转换。
func Update[T any](ctx context.Context, tx *Tx, set map[string]any, cond string, args ...any) (int64, error) {
	return updateWhere[T](tx.q(ctx), set, cond, args...)
}

// Delete 按条件删除。
func Delete[T any](ctx context.Context, tx *Tx, cond string, args ...any) (int64, error) {
	return deleteWhere[T](tx.q(ctx), cond, args...)
}

// Ms 把时间转为库中的毫秒，供 Update 的字段表和条件使用。
func Ms(t time.Time) int64 { return ms(t) }

// Put 用完整行替换同一主键的投影，保留零值字段。
func Put[T any](ctx context.Context, tx *Tx, v *T) error {
	g := tx.q(ctx)
	stmt := &gorm.Statement{DB: g}
	if err := stmt.Parse(v); err != nil {
		return err
	}
	// 使用已序列化的 excluded 列，避免自动更新时间绕过 millis。
	var keys []clause.Column
	for _, name := range stmt.Schema.PrimaryFieldDBNames {
		keys = append(keys, clause.Column{Name: name})
	}
	return g.Clauses(clause.OnConflict{Columns: keys, DoUpdates: clause.AssignmentColumns(stmt.Schema.DBNames)}).Create(v).Error
}
