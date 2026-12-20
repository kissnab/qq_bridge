package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
)

var verifyDelay = [...]time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 10 * time.Minute}

func (s *Approvals) Register() {
	if !s.approvalEnabled() {
		return
	}
	s.Sched.Register(scheduler.Handler{Kind: "approval_verify", Timeout: 20 * time.Second, Run: s.Verify})
	s.Sched.Register(scheduler.Handler{Kind: "approval_sweep", Every: 15 * time.Minute, Run: s.Sweep})
	s.Sched.Register(scheduler.Handler{Kind: "friend_sync", Every: time.Hour, Timeout: 30 * time.Second, Run: s.SyncFriends})
}

func (s *Approvals) scheduleVerify(ctx context.Context, tx *store.Tx, a store.Approval) error {
	_, err := s.Sched.Schedule(ctx, tx, scheduler.JobSpec{Kind: "approval_verify", DueAt: a.NextVerifyAt,
		DedupeKey: "approval_verify:" + a.ActionID, OnExists: scheduler.Replace, CreatedBy: "14"})
	return err
}

func (s *Approvals) Recover(ctx context.Context) error {
	return s.d.DB.Write(ctx, func(tx *store.Tx) error {
		if !s.approvalEnabled() {
			_, err := store.Update[store.Job](ctx, tx, map[string]any{"state": "cancelled",
				"ended_at": store.Ms(s.d.Clock.Now()), "followup_spec": ""},
				"kind IN ('approval_verify','approval_sweep','friend_sync') AND state='pending'")
			return err
		}
		rows, err := store.List[store.Approval](ctx, tx, "", 0, "state IN ('processing','verifying')")
		if err != nil {
			return err
		}
		for _, a := range rows {
			if a.State == "verifying" {
				if err := s.scheduleVerify(ctx, tx, a); err != nil {
					return err
				}
			} else if err := s.transition(ctx, tx, a, "unknown", "APPROVAL_UNKNOWN", s.d.Clock.Now()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Approvals) Sweep(ctx context.Context, _ store.Job) error {
	return s.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.d.Clock.Now()
		rows, err := store.List[store.Approval](ctx, tx, "", 0, "state='pending' AND expires_at<=?", store.Ms(now))
		if err != nil {
			return err
		}
		for _, a := range rows {
			if _, err := store.Update[store.Approval](ctx, tx, map[string]any{"state": "expired", "updated_at": store.Ms(now)},
				"apv_id=? AND state='pending'", a.ApvID); err != nil {
				return err
			}
			if err := s.decide(ctx, tx, "approval", a.ApvID, "expired", "APPROVAL_EXPIRED", nil); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Approvals) transition(ctx context.Context, tx *store.Tx, a store.Approval, state, reason string, now time.Time) error {
	n, err := store.Update[store.Approval](ctx, tx, map[string]any{"state": state, "updated_at": store.Ms(now),
		"verify_attempts": a.VerifyAttempts}, "apv_id=? AND action_id=? AND state=?", a.ApvID, a.ActionID, a.State)
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("审核状态已变化")
	}
	return s.record(ctx, tx, a, state, reason, now)
}

// 任一行缺少有效 ID 时整批丢弃，避免把坏数据当成删除。
func (s *Approvals) membership(ctx context.Context, kind string) map[int64]bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := s.Client.Do(ctx, "get_"+kind+"_list", nil)
	if err != nil || !resp.OK() {
		return nil
	}
	var rows []struct {
		User  json.Number `json:"user_id"`
		Group json.Number `json:"group_id"`
	}
	if json.Unmarshal(resp.Data, &rows) != nil {
		return nil
	}
	ids := make(map[int64]bool, len(rows))
	for _, row := range rows {
		value := row.User
		if kind == "group" {
			value = row.Group
		}
		id, err := value.Int64()
		if err != nil || id <= 0 {
			return nil
		}
		ids[id] = true
	}
	return ids
}

func (s *Approvals) Verify(ctx context.Context, j store.Job) error {
	action := strings.TrimPrefix(j.DedupeKey, "approval_verify:")
	a, ok, err := store.Get[store.Approval](ctx, s.d.DB, "action_id=? AND state='verifying'", action)
	if err != nil || !ok || a.NextVerifyAt.After(s.d.Clock.Now()) {
		return err
	}
	confirmed := s.membership(ctx, a.Kind)[a.TargetID]
	return s.d.DB.Write(ctx, func(tx *store.Tx) error {
		row, ok, err := store.Get[store.Approval](ctx, tx,
			"apv_id=? AND action_id=? AND state='verifying' AND verify_attempts=?", a.ApvID, action, a.VerifyAttempts)
		if err != nil || !ok {
			return err
		}
		now := s.d.Clock.Now()
		row.VerifyAttempts++
		if confirmed {
			_, err := s.admit(ctx, tx, row, now)
			return err
		}
		if row.VerifyAttempts >= int64(len(verifyDelay)) {
			return s.transition(ctx, tx, row, "unknown", "APPROVAL_VERIFY_DEFERRED", now)
		}
		row.NextVerifyAt = now.Add(verifyDelay[row.VerifyAttempts])
		if _, err := store.Update[store.Approval](ctx, tx, map[string]any{"verify_attempts": row.VerifyAttempts,
			"next_verify_at": store.Ms(row.NextVerifyAt), "updated_at": store.Ms(now)}, "apv_id=?", row.ApvID); err != nil {
			return err
		}
		return s.scheduleVerify(ctx, tx, row)
	})
}

func (s *Approvals) Resolve(ctx context.Context, id, result string) (string, error) {
	var out string
	err := s.d.DB.Write(ctx, func(tx *store.Tx) error {
		a, ok, err := store.Get[store.Approval](ctx, tx, "apv_id=? AND state='unknown'", id)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("没有对应的待核销申请")
		}
		now := s.d.Clock.Now()
		switch result {
		case "approved":
			out, err = s.admit(ctx, tx, a, now)
			return err
		case "rejected":
			out = "APPROVAL_REJECTED"
			return s.transition(ctx, tx, a, result, out, now)
		default:
			return errors.New("核销结果应为 approved 或 rejected")
		}
	})
	return out, err
}

func (s *Approvals) admit(ctx context.Context, tx *store.Tx, a store.Approval, now time.Time) (string, error) {
	k := approvalChat(a)
	c, _, err := tx.GetChat(ctx, k)
	if err != nil {
		return "", err
	}
	if c.ChatEpoch != a.TargetEpoch {
		return "会话代次已变，保留当前准入状态", s.transition(ctx, tx, a, "failed", "APPROVAL_STALE_CONFIRM", now)
	}
	if a.Kind == "group" {
		ok, err := groupCapacity(ctx, tx, k)
		if err != nil {
			return "", err
		}
		if !ok {
			if a.State == "verifying" {
				return "APPROVAL_CAPACITY_LIMIT", s.transition(ctx, tx, a, "unknown", "APPROVAL_CAPACITY_LIMIT", now)
			}
			return "APPROVAL_CAPACITY_LIMIT", s.decide(ctx, tx, "approval", a.ApvID, "denied", "APPROVAL_CAPACITY_LIMIT", nil)
		}
	}
	if err := s.SetStatusTx(ctx, tx, k, store.ChatActive, "approval:"+a.ApvID, now); err != nil {
		return "", err
	}
	if a.Kind == "friend" {
		friend := true
		if err := tx.TouchPerson(ctx, core.QQPerson(a.TargetID), "", &friend, now); err != nil {
			return "", err
		}
	}
	return "APPROVAL_APPROVED", s.transition(ctx, tx, a, "approved", "APPROVAL_APPROVED", now)
}

func (s *Approvals) SyncFriends(ctx context.Context, _ store.Job) error {
	chats, err := store.List[store.Chat](ctx, s.d.DB, "", 0, "type=? AND status=?", core.ChatPrivate, store.ChatActive)
	if err != nil {
		return err
	}
	ids := s.membership(ctx, "friend")
	if len(ids) == 0 {
		return nil
	}
	return s.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := s.d.Clock.Now()
		for _, old := range chats {
			_, id, err := core.ParseChat(old.Key)
			if err != nil || s.d.Identity.IsMaintainer(id) {
				continue
			}
			cur, ok, err := tx.GetChat(ctx, old.Key)
			if err != nil {
				return err
			}
			if !ok || cur.ChatEpoch != old.ChatEpoch {
				continue
			}
			person, _, err := store.Get[store.Person](ctx, tx, "person=?", core.QQPerson(id))
			if err != nil {
				return err
			}
			if ids[id] == person.IsFriend {
				continue
			}
			if ids[id] {
				friend := true
				if err := tx.TouchPerson(ctx, core.QQPerson(id), "", &friend, now); err != nil {
					return err
				}
			} else if err := s.SetStatusTx(ctx, tx, old.Key, store.ChatDisabled, "friend_sync", now); err != nil {
				return err
			}
		}
		return nil
	})
}
