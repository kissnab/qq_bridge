package ops

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/kissnab/claude_bridge/internal/store"
)

type ApprovalAdmin interface {
	Prepare(context.Context, string, string) (func(context.Context) (string, error), error)
	Resolve(context.Context, string, string) (string, error)
}

func (o *Ops) RegisterApprovals(admin ApprovalAdmin) {
	o.Register(&Command{Name: "pending", Desc: "列出待审和待核销申请", QQ: true, Local: true, Run: o.pendingApprovals})
	o.Register(&Command{Name: "approve", Usage: "<apv_id>", Desc: "批准申请，需确认", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) != 1 {
				return "用法：/approve <apv_id>", nil
			}
			run, err := admin.Prepare(ctx, r.Args[0], "approve")
			if err != nil {
				return "", err
			}
			return o.askConfirm(r.Entry, []string{"approve", r.Args[0]}, run), nil
		}})
	o.Register(&Command{Name: "reject", Usage: "<apv_id> [reason]", Desc: "拒绝申请", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) == 0 {
				return "用法：/reject <apv_id> [reason]", nil
			}
			run, err := admin.Prepare(ctx, r.Args[0], "reject")
			if err != nil {
				return "", err
			}
			return run(ctx)
		}})
	o.Register(&Command{Name: "approve-resolve", Usage: "<apv_id> <approved|rejected>", Desc: "核销结果未知的申请", QQ: true, Local: true,
		Run: func(ctx context.Context, r Request) (string, error) {
			if len(r.Args) != 2 {
				return "用法：/approve-resolve <apv_id> <approved|rejected>", nil
			}
			return admin.Resolve(ctx, r.Args[0], r.Args[1])
		}})
}

var escapeComment = strings.NewReplacer("&", "&amp;", "[", "&#91;", "]", "&#93;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")

func cleanComment(text string) string {
	var b strings.Builder
	size := 0
	for _, r := range text {
		if !unicode.IsPrint(r) {
			r = ' '
		}
		part := escapeComment.Replace(string(r))
		size += len([]rune(part))
		if size > 80 {
			break
		}
		b.WriteString(part)
	}
	return b.String()
}

const approvalListHeader = "【申请审核】"

func (o *Ops) pendingApprovals(ctx context.Context, _ Request) (string, error) {
	rows, err := store.List[store.Approval](ctx, o.db, "created_at, apv_id", 0, "state IN ('pending','unknown')")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "没有待审或待核销申请", nil
	}
	var b strings.Builder
	b.WriteString(approvalListHeader + "\n")
	for _, a := range rows {
		fmt.Fprintf(&b, "%s %s %s %s 目标 %d 申请人 %d 说明「%s」\n",
			a.ApvID, a.State, a.Action, a.Kind, a.TargetID, a.RequesterID, cleanComment(a.Comment))
	}
	return strings.TrimSpace(b.String()), nil
}
