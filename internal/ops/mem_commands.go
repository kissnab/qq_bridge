package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// MemoryAdmin 是 07 记忆服务提供给运维命令的接口（07 §6）。
type MemoryAdmin interface {
	AdminSearch(ctx context.Context, query string, limit int) ([]memory.AdminSearchItem, error)
	SetMemoryTier(context.Context, string, string, int) (memory.TierResult, error)
	SetMemoryDisclosure(context.Context, string, visibility.DisclosureLevel, string, bool) (memory.DiscloseResult, error)
	RevokeMemory(ctx context.Context, memID, reason string) (memory.RevokeResult, error)
	RevokeBatch(ctx context.Context, batID string, skipMoved bool, reason string) (memory.RevokeResult, error)
}

const tierUsage = "tier <mem_id> <permanent|temporary|archive> [--ttl <days>]"

const discloseUsage = "disclose <mem_id> <strict_private|chat_local|shared_open> [--approved] [--shared <脱敏文案>]"

// RegisterMemory 注册 /mem 维护与安全撤销命令（07 §6、MR-05）。
func (o *Ops) RegisterMemory(m MemoryAdmin) {
	if m == nil {
		return
	}
	o.Register(&Command{Name: "familiarity", Desc: "查看当前人员熟悉度及来源", QQ: true, Local: true, Run: o.familiarity})
	o.Register(&Command{
		Name:  "mem",
		Usage: "search <关键词> | " + tierUsage + " | " + discloseUsage + " | revoke <mem_id> [原因] | revoke-batch <bat_id> [--skip-moved] [原因]",
		Desc:  "查询和撤销长期记忆，设置时效与披露级别（QQ 侧不回显记忆正文）",
		QQ:    true,
		Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/mem search <关键词> | " + tierUsage + " | " + discloseUsage + " | revoke <mem_id> [原因] | revoke-batch <bat_id> [--skip-moved] [原因]", nil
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
					if r.Entry == EntryQQ {
						return "", errors.New("记忆查询失败")
					}
					return "", err
				}
				if len(items) == 0 {
					return "没有找到匹配的记忆。", nil
				}
				var b strings.Builder
				for _, it := range items {
					ts := fmtTime(core.FromMillis(it.UpdatedAt))
					level := it.DisclosureLevel
					if level == "" {
						level = string(visibility.DisclosureChatLocal)
					}
					tier, _ := memory.NormalizeTier(it.Tier)
					if it.ExpiresAt > 0 {
						tier += " 至 " + fmtTime(core.FromMillis(it.ExpiresAt))
					}
					fmt.Fprintf(&b, "%s [%s/%s/%s] tier=%s %s (%s)\n", it.MemID, it.Category, it.Visibility, level, tier, it.VerID, ts)
					if r.Entry == EntryLocal {
						fmt.Fprintf(&b, "  %s：%s\n", it.Title, it.Content)
					}
				}
				return strings.TrimRight(b.String(), "\n"), nil

			case "tier":
				if len(r.Args) != 3 && len(r.Args) != 5 {
					return "用法：/mem " + tierUsage, nil
				}
				days := 0
				if len(r.Args) == 5 {
					n, err := strconv.Atoi(r.Args[4])
					if r.Args[3] != "--ttl" || err != nil || n < 1 || n > 365 {
						return "用法：/mem " + tierUsage + "（天数 1–365）", nil
					}
					days = n
				}
				res, err := m.SetMemoryTier(ctx, r.Args[1], r.Args[2], days)
				if err != nil {
					if r.Entry == EntryQQ {
						return "", errors.New("记忆时效设置失败，请检查记忆编号、时效和天数")
					}
					return "", err
				}
				msg := fmt.Sprintf("已设置 %s（%s）时效为 %s", res.MemID, res.VerID, res.Tier)
				if res.ExpiresAt > 0 {
					msg += "，至 " + fmtTime(core.FromMillis(res.ExpiresAt))
				}
				return msg, nil

			case "disclose":
				if len(r.Args) < 3 {
					return "用法：/mem " + discloseUsage, nil
				}
				var approved bool
				var shared string
				for i := 3; i < len(r.Args); {
					switch r.Args[i] {
					case "--approved":
						approved = true
						i++
					case "--shared":
						i++
						start := i
						for i < len(r.Args) && !strings.HasPrefix(r.Args[i], "--") {
							i++
						}
						if start == i || shared != "" {
							return "用法：/mem " + discloseUsage, nil
						}
						shared = strings.Join(r.Args[start:i], " ")
					default:
						return "用法：/mem " + discloseUsage, nil
					}
				}
				res, err := m.SetMemoryDisclosure(ctx, r.Args[1], visibility.DisclosureLevel(r.Args[2]), shared, approved)
				if err != nil {
					return "", err
				}
				msg := fmt.Sprintf("已设置 %s（%s）披露级别为 %s，已重置 %d 个受影响会话。", res.MemID, res.VerID, res.DisclosureLevel, res.LostSessions)
				if res.PendingApproval {
					msg += "私聊来源尚未确认，当前不会跨群放行。"
				}
				return msg, nil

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
				return "未知子命令；用法：/mem search | tier | disclose | revoke | revoke-batch", nil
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

func (o *Ops) familiarity(ctx context.Context, r Request) (string, error) {
	cfg := o.cfg.MemoryDisclosure
	if o.LiveConfig != nil {
		cfg = o.LiveConfig().MemoryDisclosure
	}
	rows, err := store.List[store.PersonFamiliarityState](ctx, o.db, "", 0, "")
	if err != nil {
		return "", errors.New("熟悉度查询失败")
	}
	p := visibility.DisclosurePolicy(cfg, rows)
	states := make(map[core.PersonKey]store.PersonFamiliarityState, len(rows))
	for _, row := range rows {
		states[row.Person] = row
	}
	var people []core.PersonKey
	for person := range p.PersonFamiliarity {
		people = append(people, person)
	}
	slices.Sort(people)
	var b strings.Builder
	for _, person := range people {
		state, evolved := states[person]
		source := "维护者基线"
		if slices.Contains(cfg.LockedPeople, string(person)) {
			source = "维护者锁定"
		} else if evolved {
			source = "复盘演进 " + state.UpdatedDay
		}
		fmt.Fprintf(&b, "%s %s %s", person, p.PersonLevel(person), source)
		if r.Entry == EntryLocal && state.Reason != "" {
			fmt.Fprintf(&b, "（最近演进理由：%s）", strings.Join(strings.Fields(state.Reason), " "))
		}
		b.WriteByte('\n')
	}
	if b.Len() == 0 {
		return "暂无单独设置的人员，默认 L1。", nil
	}
	return strings.TrimSpace(b.String()), nil
}
