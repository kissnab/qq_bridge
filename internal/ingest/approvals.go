package ingest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

func (p *Processor) approvalEnabled() bool {
	a := p.d.Config.Autonomy
	return a.Enabled && a.ApprovalEnabled
}

func (p *Processor) collectApproval(ctx context.Context, e onebot.Event) error {
	target := e.UserID
	switch {
	case e.RequestType == "friend":
	case e.RequestType == "group" && e.SubType == "invite":
		target = e.GroupID
	default:
		return nil
	}
	if target <= 0 || e.UserID <= 0 {
		return nil
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d|%s|%d", e.RequestType, target, e.UserID, e.Flag, e.Time)))
	var id string
	var count int64
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := p.d.Clock.Now()
		inserted, err := store.InsertIgnore(ctx, tx, &store.ApprovalEvent{
			Fingerprint: fmt.Sprintf("%x", sum), Kind: e.RequestType, TargetID: target, RequesterID: e.UserID,
			Flag: e.Flag, Comment: e.Comment, EventTime: time.Unix(e.Time, 0), ReceivedAt: now})
		if err != nil {
			return err
		}
		if !inserted {
			return p.decide(ctx, tx, "request", e.RequestType, "ignored", "APPROVAL_DUPLICATE", nil)
		}
		a, found, err := store.Get[store.Approval](ctx, tx,
			"kind=? AND target_id=? AND requester_id=? AND state IN ('pending','processing','verifying','unknown')",
			e.RequestType, target, e.UserID)
		if err != nil || found && a.State != "pending" {
			return err
		}
		days := p.d.Config.Autonomy.ApprovalExpireDays
		if days <= 0 {
			days = 7
		}
		expiry := now.AddDate(0, 0, days)
		if found {
			id = a.ApvID
			_, err = store.Update[store.Approval](ctx, tx, map[string]any{"revision": a.Revision + 1,
				"flag": e.Flag, "comment": e.Comment, "expires_at": store.Ms(expiry), "updated_at": store.Ms(now)}, "apv_id=?", id)
		} else {
			id = core.NewID("apv")
			err = store.Insert(ctx, tx, &store.Approval{ApvID: id, Revision: 1, Kind: e.RequestType,
				TargetID: target, RequesterID: e.UserID, Flag: e.Flag, Comment: e.Comment,
				State: "pending", CreatedAt: now, UpdatedAt: now, ExpiresAt: expiry})
			if err == nil {
				err = p.decide(ctx, tx, "approval", id, "pending", "APPROVAL_CREATED", nil)
			}
		}
		if err != nil {
			return err
		}
		count, err = store.Count[store.Approval](ctx, tx, "state='pending'")
		return err
	})
	if err == nil && id != "" {
		p.d.Alerts.Open(ctx, "approval", "approval:"+id, "normal",
			map[string]any{"apv_id": id, "kind": e.RequestType, "pending": count, "hint": "/pending"})
	}
	return err
}

// 按群去重，使预占转正、多个邀请人和幂等 /allow 均只占一个名额。
func groupCapacity(ctx context.Context, tx *store.Tx, target core.ChatKey) (bool, error) {
	active, err := store.List[store.Chat](ctx, tx, "", 0, "type=? AND status=?", core.ChatGroup, store.ChatActive)
	if err != nil {
		return false, err
	}
	used := make(map[core.ChatKey]bool)
	for _, c := range active {
		if c.Key == target {
			return true, nil
		}
		used[c.Key] = true
	}
	reserved, err := store.List[store.Approval](ctx, tx, "", 0,
		"kind='group' AND action='approve' AND state IN ('processing','verifying','unknown')")
	if err != nil {
		return false, err
	}
	for _, a := range reserved {
		used[core.GroupChat(a.TargetID)] = true
	}
	delete(used, target)
	return len(used) < 10, nil
}

type ApprovalClient interface {
	Channel
	DoLate(context.Context, string, any, func(onebot.Response)) (onebot.Response, error)
}

type Approvals struct {
	*Processor
	Client ApprovalClient
	Sched  *scheduler.Scheduler
}

func approvalChat(a store.Approval) core.ChatKey {
	if a.Kind == "group" {
		return core.GroupChat(a.TargetID)
	}
	return core.PrivateChat(a.TargetID)
}

// Prepare 只把不可变的确认绑定保留在内存中，确认时重新读取凭据。
func (s *Approvals) Prepare(ctx context.Context, id, action string) (func(context.Context) (string, error), error) {
	a, ok, err := store.Get[store.Approval](ctx, s.d.DB, "apv_id=? AND state='pending'", id)
	if err != nil {
		return nil, err
	}
	if !ok || !s.approvalEnabled() || action != "approve" && action != "reject" {
		return nil, errors.New("没有对应的待审申请")
	}
	revision, digest := a.Revision, sha256.Sum256([]byte(a.Flag))
	return func(ctx context.Context) (string, error) {
		return s.executeApproval(ctx, id, action, revision, digest)
	}, nil
}

func (s *Approvals) executeApproval(ctx context.Context, id, action string, revision int64, digest [32]byte) (string, error) {
	var a store.Approval
	var denied string
	err := s.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.d.Clock.Now()
		row, ok, err := store.Get[store.Approval](ctx, tx, "apv_id=?", id)
		if err != nil {
			return err
		}
		a = row
		if !ok || a.State != "pending" || a.Revision != revision || !a.ExpiresAt.After(now) || sha256.Sum256([]byte(a.Flag)) != digest {
			denied = "APPROVAL_STALE_CONFIRM"
		} else if a.Kind == "group" && action == "approve" {
			if ok, err := groupCapacity(ctx, tx, approvalChat(a)); err != nil {
				return err
			} else if !ok {
				denied = "APPROVAL_CAPACITY_LIMIT"
			}
		}
		if denied != "" {
			return s.decide(ctx, tx, "approval", id, "denied", core.ReasonCode(denied), nil)
		}
		c, _, err := tx.GetChat(ctx, approvalChat(a))
		if err != nil {
			return err
		}
		a.ActionID, a.Action = core.NewID("act"), action
		by := s.d.Identity.MaintainerQQ
		n, err := store.Update[store.Approval](ctx, tx, map[string]any{"state": "processing", "action": action,
			"action_id": a.ActionID, "decided_by": by, "target_epoch": c.ChatEpoch,
			"action_started_at": store.Ms(now), "updated_at": store.Ms(now)},
			"apv_id=? AND revision=? AND state='pending' AND expires_at>?", id, revision, store.Ms(now))
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("APPROVAL_STALE_CONFIRM")
		}
		return store.Insert(ctx, tx, &store.ApprovalAction{ActionID: a.ActionID, ApvID: id,
			Revision: revision, Action: action, DecidedBy: by, State: "processing", CreatedAt: now})
	})
	if err != nil || denied != "" {
		return denied, err
	}

	params := map[string]any{"flag": a.Flag, "approve": action == "approve"}
	method := "set_friend_add_request"
	if a.Kind == "group" {
		method = "set_group_add_request"
		params["sub_type"], params["reason"] = "invite", ""
	} else {
		params["remark"] = ""
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	save := context.WithoutCancel(ctx)
	resp, callErr := s.Client.DoLate(call, method, params, func(r onebot.Response) {
		if _, err := s.response(save, a, r, nil); err != nil {
			s.d.Log.Error("保存晚到审核结果失败", "apv_id", id)
		}
	})
	return s.response(save, a, resp, callErr)
}

func invalidFlag(r onebot.Response) bool {
	msg := strings.ToLower(r.Message + " " + r.Wording)
	return r.Retcode == 100 || r.Retcode == 1400 || strings.Contains(msg, "参数错误") ||
		strings.Contains(msg, "参数无效") || strings.Contains(msg, "invalid param") ||
		strings.Contains(msg, "过期") || strings.Contains(msg, "失效") || strings.Contains(msg, "expired") ||
		strings.Contains(msg, "flag") && (strings.Contains(msg, "invalid") || strings.Contains(msg, "无效") || strings.Contains(msg, "not found") || strings.Contains(msg, "不存在"))
}

func (s *Approvals) response(ctx context.Context, a store.Approval, r onebot.Response, callErr error) (string, error) {
	state, reason := "unknown", "APPROVAL_UNKNOWN"
	switch {
	case callErr != nil:
	case r.OK() && a.Action == "approve":
		state, reason = "verifying", ""
	case r.OK():
		state, reason = "rejected", "APPROVAL_REJECTED"
	case invalidFlag(r):
		state, reason = "failed", "APPROVAL_FLAG_INVALID"
	}
	err := s.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.d.Clock.Now()
		set := map[string]any{"state": state, "updated_at": store.Ms(now)}
		if state == "verifying" {
			a.NextVerifyAt = now.Add(verifyDelay[0])
			set["next_verify_at"] = store.Ms(a.NextVerifyAt)
		}
		n, err := store.Update[store.Approval](ctx, tx, set,
			"apv_id=? AND action_id=? AND state IN ('processing','unknown')", a.ApvID, a.ActionID)
		if err != nil || n == 0 {
			return err
		}
		if state == "verifying" {
			if err := s.scheduleVerify(ctx, tx, a); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, a, state, reason, now)
	})
	if state == "failed" {
		return "APPROVAL_FLAG_INVALID 请在手机 QQ 处理后用 /allow", err
	}
	if reason != "" {
		return reason, err
	}
	return state, err
}

func (s *Approvals) record(ctx context.Context, tx *store.Tx, a store.Approval, state, reason string, now time.Time) error {
	set := map[string]any{"state": state}
	if state != "verifying" && state != "unknown" {
		set["finished_at"] = store.Ms(now)
	}
	if _, err := store.Update[store.ApprovalAction](ctx, tx, set, "action_id=?", a.ActionID); err != nil {
		return err
	}
	if reason == "" {
		return nil
	}
	return s.decide(ctx, tx, "approval", a.ApvID, state, core.ReasonCode(reason), nil)
}
