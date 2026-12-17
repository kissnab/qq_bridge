package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/kissnab/claude_bridge/internal/store"
)

type ReflectAdmin interface {
	ScheduleNow(context.Context) (string, error)
	RetryDay(context.Context, string) (string, error)
	Rollback(context.Context, string) error
}

func (o *Ops) RegisterReflect(s ReflectAdmin) {
	o.Register(&Command{Name: "reflect", Usage: "status | now | retry <YYYY-MM-DD>", Desc: "最近七天复盘及统计，或手动预演/重跑指定日复盘", QQ: true, Local: true,
		Confirm: func(r Request) bool {
			return r.Entry == EntryQQ && ((len(r.Args) == 1 && r.Args[0] == "now") || (len(r.Args) == 2 && r.Args[0] == "retry"))
		},
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 1 && r.Args[0] == "now" {
				id, err := s.ScheduleNow(ctx)
				return "已安排复盘预演（不发布） " + id, err
			}
			if len(r.Args) == 2 && r.Args[0] == "retry" {
				id, err := s.RetryDay(ctx, r.Args[1])
				return "已安排重跑正式复盘 " + r.Args[1] + " " + id, err
			}
			if len(r.Args) != 1 || r.Args[0] != "status" {
				return "用法：/reflect status | now | retry <YYYY-MM-DD>", nil
			}
			runs, err := store.List[store.ReflectionRun](ctx, o.db, "cutoff_at DESC", 0,
				`business_day IN (SELECT DISTINCT business_day FROM reflection_runs ORDER BY 1 DESC LIMIT 7)`)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			for _, run := range runs {
				fmt.Fprintf(&b, "%s %s 截止 %s m%d\n", run.RunID, run.State, fmtTime(run.CutoffAt), run.CutoffSeq)
				if run.TriggerKind == "manual" {
					continue
				}
				d, ok, err := store.Get[store.DailyStat](ctx, o.db, "day=?", run.BusinessDay)
				if err != nil {
					return "", err
				}
				if ok {
					fmt.Fprintf(&b, "收/发 %d/%d 唤醒成功/放弃 %d/%d 看图 %d 记忆增改删 %d/%d/%d 摘要 %d 自我更新 %d 输入/输出 %d/%d 告警 %d\n",
						d.MsgsReceived, d.MsgsSent, d.WakesSucceeded, d.WakesAbandoned, d.ImagesViewed, d.MemoriesCreated, d.MemoriesUpdated, d.MemoriesDeleted, d.EpisodesCreated, d.SelfDocUpdated, d.InputTokens, d.OutputTokens, d.AlertsOpened)
				}
			}
			if b.Len() == 0 {
				return "尚无复盘", nil
			}
			return strings.TrimSpace(b.String()), nil
		}})
	o.Register(&Command{Name: "mind", Usage: "history [文档] | diff <版本> | rollback <版本>", Desc: "查看或回滚思维文档", QQ: true, Local: true,
		Confirm: func(r Request) bool { return len(r.Args) == 2 && r.Args[0] == "rollback" },
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 2 && r.Args[0] == "rollback" {
				return "已回滚并安排导出", s.Rollback(ctx, r.Args[1])
			}
			if len(r.Args) == 2 && r.Args[0] == "diff" {
				if r.Entry != EntryLocal {
					return "仅限本机 ctl", nil
				}
				v, ok, err := store.Get[store.MindDocVersion](ctx, o.db, "ver_id=? AND ver_id IN (SELECT ver_id FROM entity_publishes WHERE entity_type='mind_doc')", r.Args[1])
				if err != nil || !ok {
					return "找不到版本", err
				}
				be, _, err := store.Get[store.BatchEntity](ctx, o.db, "bat_id=? AND entity_type='mind_doc' AND entity_id=?", v.BatID, v.DocID)
				if err != nil {
					return "", err
				}
				base := v.BaseVerID
				if be.StagedVerID == v.VerID {
					base = be.BaseVerID
				}
				old, _, err := store.Get[store.MindDocVersion](ctx, o.db, "ver_id=?", base)
				if err != nil {
					return "", err
				}
				return mindDiff(base, v.VerID, old.Content, v.Content), nil
			}
			if len(r.Args) == 0 || len(r.Args) > 2 || r.Args[0] != "history" {
				return "用法：/mind history [文档] | diff <版本> | rollback <版本>", nil
			}
			doc := "self"
			if len(r.Args) == 2 {
				doc = r.Args[1]
			}
			rows, err := store.List[store.EntityPublish](ctx, o.db, "published_at DESC,pub_seq DESC", 0, "entity_type='mind_doc' AND entity_id=?", doc)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			for _, row := range rows {
				v, _, err := store.Get[store.MindDocVersion](ctx, o.db, "ver_id=?", row.VerID)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "%s %s %s %s %v\n", fmtTime(row.PublishedAt), row.VerID, row.Op, v.ChangeNote, v.RiskFlags)
			}
			if b.Len() == 0 {
				return "尚无版本", nil
			}
			return strings.TrimSpace(b.String()), nil
		}})
}

func mindDiff(base, id, old, current string) string {
	a, b := strings.Split(old, "\n"), strings.Split(current, "\n")
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	i, j := len(a), len(b)
	for i > start && j > start && a[i-1] == b[j-1] {
		i--
		j--
	}
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", base, id)
	if start == i && start == j {
		return out.String() + "内容相同"
	}
	fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", start+1, i-start, start+1, j-start)
	for _, line := range a[start:i] {
		fmt.Fprintf(&out, "-%s\n", line)
	}
	for _, line := range b[start:j] {
		fmt.Fprintf(&out, "+%s\n", line)
	}
	return out.String()
}
