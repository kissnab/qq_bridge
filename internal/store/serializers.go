package store

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"gorm.io/gorm/schema"
)

// 字段与列之间的转换，在模型的 gorm 标签中用 serializer 指定：
//   - millis：time.Time ↔ 毫秒整数（00 §3.4：库中一律存 UTC 毫秒）；零值时间存 0。
//   - nullstr：string ↔ 可空文本；空字符串存 NULL（唯一约束只约束非空值，例如 messages.out_id）。
//   - nullint：int64 ↔ 可空整数；0 存 NULL（例如 messages.reply_to_seq）。
//   - json：gorm 自带，切片和结构体存为 JSON 文本。

func init() {
	schema.RegisterSerializer("millis", millisSer{})
	schema.RegisterSerializer("nullstr", nullStrSer{})
	schema.RegisterSerializer("nullint", nullIntSer{})
}

func toInt64(v any) (int64, bool, error) {
	switch x := v.(type) {
	case nil:
		return 0, false, nil
	case int64:
		return x, true, nil
	case int:
		return int64(x), true, nil
	case float64:
		return int64(x), true, nil
	case []byte:
		n, err := strconv.ParseInt(string(x), 10, 64)
		return n, true, err
	case string:
		n, err := strconv.ParseInt(x, 10, 64)
		return n, true, err
	}
	return 0, false, fmt.Errorf("无法转为整数：%T", v)
}

type millisSer struct{}

func (millisSer) Scan(ctx context.Context, f *schema.Field, dst reflect.Value, dbValue any) error {
	n, _, err := toInt64(dbValue)
	if err != nil {
		return err
	}
	var t time.Time
	if n != 0 {
		t = time.UnixMilli(n)
	}
	return f.Set(ctx, dst, t)
}

func (millisSer) Value(_ context.Context, _ *schema.Field, _ reflect.Value, fieldValue any) (any, error) {
	t, _ := fieldValue.(time.Time)
	return ms(t), nil
}

type nullStrSer struct{}

func (nullStrSer) Scan(ctx context.Context, f *schema.Field, dst reflect.Value, dbValue any) error {
	var s string
	switch x := dbValue.(type) {
	case nil:
	case string:
		s = x
	case []byte:
		s = string(x)
	default:
		s = fmt.Sprint(x)
	}
	return f.Set(ctx, dst, s)
}

func (nullStrSer) Value(_ context.Context, _ *schema.Field, _ reflect.Value, fieldValue any) (any, error) {
	if s, _ := fieldValue.(string); s != "" {
		return s, nil
	}
	return nil, nil
}

type nullIntSer struct{}

func (nullIntSer) Scan(ctx context.Context, f *schema.Field, dst reflect.Value, dbValue any) error {
	n, _, err := toInt64(dbValue)
	if err != nil {
		return err
	}
	return f.Set(ctx, dst, n)
}

func (nullIntSer) Value(_ context.Context, _ *schema.Field, _ reflect.Value, fieldValue any) (any, error) {
	if n, _ := fieldValue.(int64); n != 0 {
		return n, nil
	}
	return nil, nil
}
