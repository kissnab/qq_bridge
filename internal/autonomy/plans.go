package autonomy

import (
	"context"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

var (
	ErrPlanTarget = errors.New("PLAN_TARGET_FORBIDDEN")
	ErrPlanLimit = errors.New("PLAN_LIMIT_REACHED")
)

type PlanArgs struct {
	ID string `json:"plan_id"`
	Target core.ChatKey `json:"target_chat"`
	Due *time.Time `json:"due_at"`
	Expires *time.Time `json:"expires_at"`
	Note *string `json:"note"`
}

func (s *Service) PlansEnabled() bool {
	a := s.cfg().Autonomy
	return a.Enabled && a.PlansEnabled
}

func (s *Service) planAllowed(chat core.ChatKey) bool {
	a := s.cfg().Autonomy
	return a.Enabled && a.PlansEnabled && allowed(chat, a.PlanAllowChats)
}

func (s *Service) planRole(c gateway.Call, target core.ChatKey) (bool, error) {
	if !s.PlansEnabled() {
		return false, ErrPlanTarget
	}
	if Internal(c.Kind) {
		return true, nil
	}
	switch c.Kind {
	case "chat_private", "chat_mention", "chat_follow_up", "chat_check", "chat_plan":
		if s.cfg().IdentityInfo().IsMaintainerChat(c.Chat) {
			return true, nil
		}
		if c.Chat != "" && s.planAllowed(c.Chat) && (target == "" || target == c.Chat) {
			return false, nil
		}
	}
	return false, ErrPlanTarget
}

// 复盘只读截止时的版本。叠加同批次暂存，保证连续工具调用能读到自己的修改。
func planView(ctx context.Context, q store.Querier, c gateway.Call) (map[string]store.PlanVersion, error) {
	rows := c.Audience.Plans
	if c.Kind != "reflection_main" || !c.Audience.FrozenReflection() {
		var err error
		rows, err = store.List[store.PlanVersion](ctx, q, "", 0, "ver_id IN (SELECT ver_id FROM plans WHERE state='scheduled')")
		if err != nil {
			return nil, err
		}
	}
	out := make(map[string]store.PlanVersion)
	for _, v := range rows {
		out[v.PlanID] = v
	}
	if c.BatID != "" {
		staged, err := store.List[store.PlanVersion](ctx, q, "", 0, "bat_id=? AND ver_id IN (SELECT staged_ver_id FROM batch_entities WHERE bat_id=? AND entity_type='plan')", c.BatID, c.BatID)
		if err != nil {
			return nil, err
		}
		for _, v := range staged {
			out[v.PlanID] = v
		}
	}
	return out, nil
}

func (s *Service) ListPlans(ctx context.Context, c gateway.Call, a PlanArgs) ([]store.PlanVersion, error) {
	all, err := s.planRole(c, a.Target)
	if err != nil || a.Target != "" && !s.planAllowed(a.Target) {
		return nil, ErrPlanTarget
	}
	var rows []store.PlanVersion
	err = s.DB.View(ctx, func(q store.Querier) error {
		view, err := planView(ctx, q, c)
		if err != nil {
			return err
		}
		for _, v := range view {
			if v.State != "scheduled" || !s.planAllowed(v.TargetChat) || !all && c.Chat != v.TargetChat ||
				a.Target != "" && a.Target != v.TargetChat || a.ID != "" && a.ID != v.PlanID {
					continue
				}
			if _, ok, err := store.Get[store.Chat](ctx, q, "chat=? AND chat_epoch=? AND status='active'", v.TargetChat, v.TargetEpoch); err != nil {
				return err
			} else if !ok {
				continue
			}
			if !all && !visibility.PlanVisible(ctx, q, v.PlanID, v.VerID, v.ExposureComplete, v.TargetChat) {
				v.Note = ""
			}
			rows = append(rows, v)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if a.ID != "" && len(rows) == 0 {
		return nil, ErrPlanTarget
	}
	slices.SortFunc(rows, func(a, b store.PlanVersion) int { return a.DueAt.Compare(b.DueAt) })
	return rows, nil
}

func (s *Service) StagePlan(ctx context.Context, c gateway.Call, op string, a PlanArgs) (string, error) {
	all, err := s.planRole(c, a.Target)
	if err != nil {
		return "", err
	}
	if !c.CanWriteBatch {
		return "", memory.ErrWriteFenced
	}
	err = s.DB.Write(ctx, func(tx *store.Tx) error {
		fence := c.WriteFence
		if fence == nil {
			fence = memory.DefaultWriteFence(c.BatID)
		}
		if err := fence(ctx, tx, c.ID); err != nil {
			return err
		}
		view, err := planView(ctx, tx, c)
		if err != nil {
			return err
		}
		now := s.Clock.Now()
		old, found := view[a.ID]
		v := old
		switch op {
		case "create":
			if a.ID != "" {
				return ErrPlanTarget
			}
			if a.Target == "" {
				a.Target = c.Chat
			}
			a.ID = core.NewID("pln")
			v = store.PlanVersion{PlanID: a.ID, OriginKind: c.Kind, OriginChat: c.Chat, OriginWak: c.Wak, State: "scheduled"}
		case "update", "cancel":
			if !found || old.State != "scheduled" || !all && old.TargetChat != c.Chat || !s.planAllowed(old.TargetChat) {
				return ErrPlanTarget
			}
			src, ok, err := tx.GetChat(ctx, old.TargetChat)
			if err != nil {
				return err
			}
			if !ok || src.Status != store.ChatActive || src.ChatEpoch != old.TargetEpoch {
				return ErrPlanTarget
			}
			if old.BatID != c.BatID {
				v.BaseVerID = old.VerID
			}
			if op == "cancel" {
				if a.Target != "" && a.Target != old.TargetChat || a.Note != nil || a.Due != nil || a.Expires != nil {
					return ErrPlanTarget
				}
				v.State, v.FinishReason = "cancelled", "PLAN_CANCELLED"
			}
		default:
			return ErrPlanTarget
		}
		if a.Target != "" {
			v.TargetChat = a.Target
		}
		if !s.planAllowed(v.TargetChat) || v.TargetChat == "" {
			return ErrPlanTarget
		}
		chat, ok, err := tx.GetChat(ctx, v.TargetChat)
		if err != nil {
			return err
		}
		if !ok || chat.Status != store.ChatActive {
			return ErrPlanTarget
		}
		if !Internal(c.Kind) && c.Wak != "" {
			w, ok, err := store.Get[store.Wake](ctx, tx, "wak_id=? AND chat=? AND state='running'", c.Wak, c.Chat)
			if err != nil {
				return err
			}
			if !ok || c.Chat == v.TargetChat && w.CreatedAt.Before(chat.StatusAt) {
				return ErrPlanTarget
			}
		}
		v.TargetEpoch = chat.ChatEpoch
		v.VerID, v.BatID, v.TcID, v.Op, v.CreatedAt = core.NewID("ver"), c.BatID, c.ID, op, now
		if a.Due != nil {
			v.DueAt = *a.Due
			if op == "create" || !v.DueAt.Equal(old.DueAt) {
				v.ExpiresAt = v.DueAt.Add(6*time.Hour)
			}
		}
		if a.Expires != nil {
			v.ExpiresAt = *a.Expires
		}
		if a.Note != nil {
			v.Note = *a.Note
		}
		if v.DueAt.IsZero() || !v.ExpiresAt.After(v.DueAt) || v.ExpiresAt.After(v.DueAt.Add(72*time.Hour)) || utf8.RuneCountInString(v.Note) > 300 {
			return gateway.ArgError{Msg: "需要有效的 due_at、晚于到期且不超过 72 小时的 expires_at 和最多 300 字备注"}
		}
		if v.State == "scheduled" {
			if err := s.checkCapacity(ctx, tx, v); err != nil {
				return err
			}
		}
		if op == "create" || a.Note != nil && *a.Note != old.Note {
			if err := snapshotContacts(ctx, tx, c, &v); err != nil {
				return err
			}
		} else if err := inheritContacts(ctx, tx, &v, old.VerID); err != nil {
			return err
		}
		return stageVersion(ctx, tx, v)
	})
	if err != nil {
		return "", err
	}
	return a.ID, nil
}

// 容量约束看实时投影和本批次最终状态，不依赖不同计划的发布顺序或复盘截止时间。
func (s *Service) checkCapacity(ctx context.Context, tx *store.Tx, v store.PlanVersion) error {
	view, err := planView(ctx, tx, gateway.Call{BatID: v.BatID})
	if err != nil {
		return err
	}
	view[v.PlanID] = v
	total, local := 0, 0
	for _, p := range view {
		if p.State != "scheduled" {
			continue
		}
		total++
		if p.TargetChat == v.TargetChat {
			local++
		}
	}
	limits := s.cfg().Autonomy
	if total > limits.PlanMaxActive || local > limits.PlanMaxPerChat {
		return ErrPlanLimit
	}
	return nil
}

func stageVersion(ctx context.Context, tx *store.Tx, v store.PlanVersion) error {
	if err := store.Insert(ctx, tx, &v); err != nil {
		return err
	}
	return memory.StageEntityOp(ctx, tx, v.BatID, v.TcID, "plan", v.PlanID, v.BaseVerID, v.VerID, v.Op, v.CreatedAt)
}

func snapshotContacts(ctx context.Context, tx *store.Tx, c gateway.Call, v *store.PlanVersion) error {
	key := visibility.ExposureKey(c.Kind, c.Ses, c.Att)
	if Internal(c.Kind) {
		x, ok, err := store.Get[store.AttemptExposure](ctx, tx, "att_id=?", c.Att)
		v.ExposureComplete = ok && err == nil && x.ExposureComplete
	} else {
		x, ok, err := store.Get[store.Session](ctx, tx, "ses_id=? AND chat=?", key, c.Chat)
		v.ExposureComplete = ok && err == nil && x.ExposureComplete
	}
	rows, err := store.List[store.SessionExposure](ctx, tx, "", 0, "ses_id=?", key)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		v.ExposureComplete = false
	}
	for _, r := range rows {
		if err := store.Insert(ctx, tx, &store.PlanContactItem{PlanID: v.PlanID, VerID: v.VerID, SourceType: r.SourceType,
			SourceRef: r.SourceRef, SourceVer: r.SourceVer, SourceChat: r.SourceChat, Visibility: r.Visibility, Provider: r.Provider}); err != nil {
				return err
			}
	}
	return nil
}

func inheritContacts(ctx context.Context, tx *store.Tx, v *store.PlanVersion, prev string) error {
	rows, err := store.List[store.PlanContactItem](ctx, tx, "", 0, "plan_id=? AND ver_id=?", v.PlanID, prev)
	if err != nil {
		return err
	}
	for _, r := range rows {
		r.VerID = v.VerID
		if err := store.Insert(ctx, tx, &r); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) PublishPlanTx(ctx context.Context, tx *store.Tx, be store.BatchEntity, now time.Time) error {
	if err := memory.DefaultWriteFence(be.BatID)(ctx, tx, ""); err != nil {
		return err
	}
	v, ok, err := store.Get[store.PlanVersion](ctx, tx, "ver_id=? AND plan_id=? AND bat_id=?", be.StagedVerID, be.EntityID, be.BatID)
	if err != nil {
		return err
	}
	if !ok || v.BaseVerID != be.BaseVerID {
		return memory.ErrWriteFenced
	}
	err = s.projectPlan(ctx, tx, v, now)
	if errors.Is(err, ErrPlanTarget) || errors.Is(err, ErrPlanLimit) {
		// 暂存后准入或额度被其他事务抢先改变，丢弃重试，避免挂入 publish_failed。
		return errors.Join(err, &memory.ConflictError{Items: []memory.ConflictItem{{EntityType:"plan", EntityID:v.PlanID, Expected:v.BaseVerID}}})
	}
	return err
}

func (s *Service) projectPlan(ctx context.Context, tx *store.Tx, v store.PlanVersion, now time.Time) error {
	head, _, err := store.Get[store.EntityHead](ctx, tx, "entity_type='plan' AND entity_id=?", v.PlanID)
	if err != nil {
		return err
	}
	if head.VerID != v.BaseVerID {
		return &memory.ConflictError{Items: []memory.ConflictItem{{EntityType: "plan", EntityID: v.PlanID, Expected: v.BaseVerID, Actual: head.VerID}}}
	}
	old, found, err := store.Get[store.Plan](ctx, tx, "plan_id=?", v.PlanID)
	if err != nil {
		return err
	}
	if old.VerID != v.BaseVerID || found && old.State != "scheduled" {
		return memory.ErrWriteFenced
	}
	p := store.Plan{PlanID: v.PlanID, VerID: v.VerID, TargetChat: v.TargetChat, TargetEpoch: v.TargetEpoch, OriginKind: v.OriginKind,
		OriginChat: v.OriginChat, OriginWak: v.OriginWak, DueAt: v.DueAt, ExpiresAt: v.ExpiresAt, Note: v.Note,
		ExposureComplete: v.ExposureComplete, State: v.State, JobKey: "plan_due:" + v.VerID, CreatedAt: now, UpdatedAt: now, FinishReason: v.FinishReason}
	if found {
		p.CreatedAt = old.CreatedAt
		if old.JobKey != "" {
			if err := s.Sched.CancelByKey(ctx, tx, old.JobKey); err != nil {
				return err
			}
		}
		if err := s.detachQueued(ctx, tx, old, now); err != nil {
			return err
		}
		state := "superseded"
		switch v.State {
		case "completed", "skipped": state = "judged"
		case "failed", "expired": state = v.State
		}
		if _, err := store.Update[store.PlanDispatch](ctx, tx, map[string]any{"state": state, "updated_at": store.Ms(now)}, "plan_id=? AND ver_id=?", p.PlanID, old.VerID); err != nil {
			return err
		}
	}
	if p.State == "scheduled" {
		chat, ok, err := tx.GetChat(ctx, p.TargetChat)
		if err != nil {
			return err
		}
		if !ok || !s.planAllowed(p.TargetChat) || chat.Status != store.ChatActive || chat.ChatEpoch != p.TargetEpoch {
			return ErrPlanTarget
		}
		if err := s.checkCapacity(ctx, tx, v); err != nil {
			return err
		}
		if err := s.schedulePlan(ctx, tx, p, p.DueAt); err != nil {
			return err
		}
	} else {
		p.FinishedAt = now
		if p.FinishReason != "" {
			if err := s.decision(ctx, tx, p.TargetChat, core.ReasonCode(p.FinishReason)); err != nil {
				return err
			}
		}
	}
	if err := store.Put(ctx, tx, &p); err != nil {
		return err
	}
	if err := memory.UpsertEntityHeadTx(ctx, tx, "plan", p.PlanID, p.VerID, false, now, v.BatID); err != nil {
		return err
	}
	return store.Insert(ctx, tx, &store.EntityPublish{EntityType: "plan", EntityID: p.PlanID, VerID: p.VerID, BatID: v.BatID, PublishedAt: now, Op: v.Op})
}

func (s *Service) terminal(ctx context.Context, tx *store.Tx, p store.Plan, state, reason string) error {
	now := s.Clock.Now()
	b := store.Batch{ID: core.NewID("bat"), AttID: core.NewID("att"), State: "published", CreatedAt: now, CommittedAt: now, PublishedAt: now}
	if err := store.Insert(ctx, tx, &b); err != nil {
		return err
	}
	v := store.PlanVersion{PlanID: p.PlanID, VerID: core.NewID("ver"), BaseVerID: p.VerID, BatID: b.ID, Op: "update",
		TargetChat: p.TargetChat, TargetEpoch: p.TargetEpoch, OriginKind: p.OriginKind, OriginChat: p.OriginChat, OriginWak: p.OriginWak,
		DueAt: p.DueAt, ExpiresAt: p.ExpiresAt, Note: p.Note, ExposureComplete: p.ExposureComplete, State: state, FinishReason: reason, CreatedAt: now}
	if err := inheritContacts(ctx, tx, &v, p.VerID); err != nil {
		return err
	}
	if err := stageVersion(ctx, tx, v); err != nil {
		return err
	}
	return s.projectPlan(ctx, tx, v, now)
}
