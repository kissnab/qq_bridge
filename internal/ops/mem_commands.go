package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
)

// MemoryAdmin 是 07 记忆服务提供给运维命令的接口（07 §6）。
type MemoryAdmin interface {
	AdminSearch(ctx context.Context, query string, limit int) ([]memory.AdminSearchItem, error)
	RevokeMemory(ctx context.Context, memID, reason string) (memory.RevokeResult, error)
	RevokeBatch(ctx context.Context, batID string, skipMoved bool, reason string) (memory.RevokeResult, error)
}

// RegisterMemory 注册 /mem 维护与安全撤销命令（07 §6、MR-05）。
func (o *Ops) RegisterMemory(m MemoryAdmin) {
	if m == nil {
		return
	}
	o.Register(&Command{
		Name:  "mem",
		Usage: "search <关键词> | revoke <mem_id> [原因] | revoke-batch <bat_id> [--skip-moved] [原因]",
		Desc:  "查询或安全撤销长期记忆（QQ 侧不回显记忆正文）",
		QQ:    true,
		Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/mem search <关键词> | revoke <mem_id> [原因] | revoke-batch <bat_id> [--skip-moved] [原因]", nil
			}
			sub := strings.ToLower(strings.TrimSpace(r.Args[0]))
			switch sub {
			case "search":
				q := strings.TrimSpace(strings.Join(r.Args[1:], " "))
				if q == "" {
					return "用法：/mem search <关键词>", nil
				}
				items, err := m.AdminSearch(ctx, q, 10)
				if err != nil {
					return "", err
				}
				if len(items) == 0 {
					return "没有找到匹配的记忆。", nil
				}
				var b strings.Builder
				for _, it := range items {
					ts := fmtTime(core.FromMillis(it.UpdatedAt))
					if r.Entry == EntryLocal {
						fmt.Fprintf(&b, "%s [%s/%s] %s (%s)\n  %s：%s\n", it.MemID, it.Category, it.Visibility, it.VerID, ts, it.Title, it.Content)
					} else {
						// QQ 侧严禁回显记忆正文（07 §6）
						fmt.Fprintf(&b, "%s [%s/%s] %s (%s)\n", it.MemID, it.Category, it.Visibility, it.VerID, ts)
					}
				}
				return strings.TrimRight(b.String(), "\n"), nil

			case "revoke":
				if len(r.Args) < 2 {
					return "用法：/mem revoke <mem_id> [原因]", nil
				}
				memID := strings.TrimSpace(r.Args[1])
				reason := strings.TrimSpace(strings.Join(r.Args[2:], " "))
				res, err := m.RevokeMemory(ctx, memID, reason)
				if err != nil {
					return "", err
				}
				return formatRevokeResult("已撤销记忆", res), nil

			case "revoke-batch":
				if len(r.Args) < 2 {
					return "用法：/mem revoke-batch <bat_id> [--skip-moved] [原因]", nil
				}
				batID := strings.TrimSpace(r.Args[1])
				skipMoved := false
				var reasonParts []string
				for _, arg := range r.Args[2:] {
					if arg == "--skip-moved" {
						skipMoved = true
						continue
					}
					reasonParts = append(reasonParts, arg)
				}
				reason := strings.TrimSpace(strings.Join(reasonParts, " "))
				res, err := m.RevokeBatch(ctx, batID, skipMoved, reason)
				if err != nil {
					var ce *memory.ConflictError
					if errors.As(err, &ce) {
						var b strings.Builder
						fmt.Fprintf(&b, "检测到 %d 条记忆在后续批次中被修改，已中止撤销（如需跳过前移条目请追加 --skip-moved）：\n", len(ce.Items))
						for _, c := range ce.Items {
							fmt.Fprintf(&b, "- %s：当前版本 %s（批次 %s），预期 %s\n", c.EntityID, c.Actual, c.ActualBat, c.Expected)
						}
						return strings.TrimRight(b.String(), "\n"), nil
					}
					return "", err
				}
				return formatRevokeResult("已按批次撤销记忆", res), nil

			default:
				return "未知子命令；用法：/mem search | revoke | revoke-batch", nil
			}
		},
	})
}

func formatRevokeResult(prefix string, res memory.RevokeResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s：共 %d 条（维护批次 %s）", prefix, len(res.Revoked), res.MaintenanceBatID)
	if len(res.Skipped) > 0 {
		fmt.Fprintf(&b, "，跳过已前移 %d 条", len(res.Skipped))
	}
	if res.LostSessions > 0 {
		fmt.Fprintf(&b, "，已重置 %d 个受影响会话", res.LostSessions)
	}
	if len(res.DerivedWarnings) > 0 {
		fmt.Fprintf(&b, "\n注意：以下派生记忆版本曾引用被撤销记忆：%s", strings.Join(res.DerivedWarnings, ", "))
	}
	return b.String()
}
