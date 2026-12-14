package core

import "context"

type noQQKey struct{}

// WithoutQQ 禁止本次内部操作及其子任务向 QQ 外发，数据库告警仍可记录。
func WithoutQQ(ctx context.Context) context.Context {
	return context.WithValue(ctx, noQQKey{}, true)
}

func QQForbidden(ctx context.Context) bool {
	return ctx.Value(noQQKey{}) == true
}
