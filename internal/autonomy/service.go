// Package autonomy 管理群查看偏好、运行态和主动联系额度。
package autonomy

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/scheduler"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/wake"
)

var ErrDenied = errors.New("ATTENTION_NOT_ALLOWED")

type Service struct {
	hot atomic.Pointer[config.Config]
	HasPendingDebounce func(core.ChatKey) bool
	DB     *store.DB
	Config config.Config
	Clock  core.Clock
	Sched  *scheduler.Scheduler
	Ledger *usage.Ledger
	Wake   *wake.Orchestrator
}

// 已发布的配置（包括切片和映射）只读，启动配置仍可供未发布的服务使用。
func (s *Service) cfg() config.Config {
	if cfg := s.hot.Load(); cfg != nil {
		return *cfg
	}
	return s.Config
}

func (s *Service) UpdateConfig(cfg config.Config) {
	// 调用方可以在下一次发布前复用白名单的底层数组。
	cfg.Autonomy.AttentionAllowChats = slices.Clone(cfg.Autonomy.AttentionAllowChats)
	cfg.Autonomy.PlanAllowChats = slices.Clone(cfg.Autonomy.PlanAllowChats)
	cfg.Autonomy.ActiveSendAllowChats = slices.Clone(cfg.Autonomy.ActiveSendAllowChats)
	cfg.Schedule.FreeTimeSlots = slices.Clone(cfg.Schedule.FreeTimeSlots)
	s.hot.Store(&cfg)
}

func (s *Service) Enabled() bool {
	a := s.cfg().Autonomy
	return a.Enabled && a.AttentionEnabled
}

func allowed(chat core.ChatKey, list []string) bool {
	return len(list) == 0 || slices.Contains(list, string(chat))
}

func (s *Service) Allows(chat core.ChatKey) bool {
	a := s.cfg().Autonomy
	return a.Enabled && a.AttentionEnabled && allowed(chat, a.AttentionAllowChats)
}

func (s *Service) eligible(c store.Chat) bool {
	return c.Type == core.ChatGroup && c.Status == store.ChatActive && s.Allows(c.Key)
}

func (s *Service) decision(ctx context.Context, tx *store.Tx, chat core.ChatKey, code core.ReasonCode) error {
	return tx.InsertDecision(ctx, store.Decision{At: s.Clock.Now(), Module: "14", SubjectType: "chat",
		SubjectID: string(chat), Outcome: "attention", Reason: code})
}

func Internal(kind string) bool {
	return kind == "reflection_main" || kind == "free_time"
}

func (s *Service) StageAttention(ctx context.Context, call gateway.Call, chat core.ChatKey, minutes int64, note string) error {
	switch call.Kind {
	case "chat_mention", "chat_follow_up", "chat_check", "chat_plan":
		if chat != call.Chat {
			return ErrDenied
		}
	default:
		if !Internal(call.Kind) {
			return ErrDenied
		}
	}
	if !call.CanWriteBatch {
		return memory.ErrWriteFenced
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		fence := call.WriteFence
		if fence == nil {
			fence = memory.DefaultWriteFence(call.BatID)
		}
		if err := fence(ctx, tx, call.ID); err != nil {
			return err
		}
		c, _, err := tx.GetChat(ctx, chat)
		if err != nil {
			return err
		}
		if !s.eligible(c) {
			return ErrDenied
		}
		r, ok, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ?", chat)
		if err != nil {
			return err
		}
		if !ok || r.ChatEpoch != c.ChatEpoch {
			return ErrDenied
		}
		if !Internal(call.Kind) && call.Wak != "" {
			w, found, err := store.Get[store.Wake](ctx, tx, "wak_id = ? AND chat = ?", call.Wak, chat)
			if err != nil {
				return err
			}
			if !found || w.CreatedAt.Before(c.StatusAt) || w.State != wake.StateRunning {
				return ErrDenied
			}
		}
		var head store.EntityHead
		if call.Kind == "reflection_main" && call.Audience.FrozenReflection() {
			i := slices.IndexFunc(call.Audience.Attention, func(st store.AttentionState) bool {
				return st.Chat == chat && st.ChatEpoch == c.ChatEpoch
			})
			if i < 0 {
				return ErrDenied
			}
			head.VerID = call.Audience.Attention[i].VerID
		} else {
			head, _, err = store.Get[store.EntityHead](ctx, tx, "entity_type = 'attention' AND entity_id = ?", chat)
			if err != nil {
				return err
			}
		}
		a := s.cfg().Autonomy
		m := max(int64(a.CheckMinInterval.Duration/time.Minute), min(minutes, int64(a.CheckMaxInterval.Duration/time.Minute)))
		if m != minutes {
			if err := s.decision(ctx, tx, chat, "ATTENTION_CLAMPED"); err != nil {
				return err
			}
		}
		if runes := []rune(note); len(runes) > 100 {
			note = string(runes[:100])
		}
		now := s.Clock.Now()
		v := store.AttentionVersion{Chat: chat, VerID: core.NewID("ver"), BatID: call.BatID, TcID: call.ID,
			BaseVerID: head.VerID, ChatEpoch: c.ChatEpoch, IntervalMin: m, Note: note, RequestedAt: now, SetWak: call.Wak, CreatedAt: now}
		if err := store.Insert(ctx, tx, &v); err != nil {
			return err
		}
		op := "update"
		if head.VerID == "" {
			op = "create"
		}
		return memory.StageEntityOp(ctx, tx, call.BatID, call.ID, "attention", string(chat), head.VerID, v.VerID, op, now)
	})
}

func (s *Service) PublishAttentionTx(ctx context.Context, tx *store.Tx, be store.BatchEntity, now time.Time) error {
	if err := memory.DefaultWriteFence(be.BatID)(ctx, tx, ""); err != nil {
		return err
	}
	v, ok, err := store.Get[store.AttentionVersion](ctx, tx, "ver_id = ? AND bat_id = ? AND chat = ?", be.StagedVerID, be.BatID, be.EntityID)
	if err != nil {
		return err
	}
	if !ok {
		return memory.ErrWriteFenced
	}
	c, _, err := tx.GetChat(ctx, v.Chat)
	if err != nil {
		return err
	}
	head, _, err := store.Get[store.EntityHead](ctx, tx, "entity_type = 'attention' AND entity_id = ?", v.Chat)
	if err != nil {
		return err
	}
	if !s.eligible(c) || c.ChatEpoch != v.ChatEpoch || head.VerID != be.BaseVerID || v.BaseVerID != be.BaseVerID {
		return &memory.ConflictError{Items: []memory.ConflictItem{{EntityType: "attention", EntityID: be.EntityID, Expected: be.BaseVerID, Actual: head.VerID}}}
	}
	if err := store.Put(ctx, tx, &store.EntityHead{EntityType: "attention", EntityID: be.EntityID,
		VerID: v.VerID, UpdatedBat: be.BatID, UpdatedAt: now}); err != nil { return err }
	if err := store.Insert(ctx, tx, &store.EntityPublish{EntityType: "attention", EntityID: be.EntityID,
		VerID: v.VerID, BatID: be.BatID, PublishedAt: now, Op: be.Op}); err != nil { return err }
	if err := store.Put(ctx, tx, &store.AttentionState{Chat: v.Chat, VerID: v.VerID, ChatEpoch: v.ChatEpoch,
		IntervalMin: v.IntervalMin, Note: v.Note, RequestedAt: v.RequestedAt, SetWak: v.SetWak,
		UpdatedBat: be.BatID, UpdatedAt: now}); err != nil { return err }
	r, found, err := store.Get[store.AttentionRuntime](ctx, tx, "chat = ? AND chat_epoch = ?", v.Chat, v.ChatEpoch)
	if err != nil {
		return err
	}
	if !found {
		return memory.ErrWriteFenced
	}
	r.SettingVer = v.VerID
	if r.PendingWak != "" {
		return store.Put(ctx, tx, &r)
	}
	due := now.Add(time.Duration(v.IntervalMin) * time.Minute)
	if r.CooldownUntil.After(due) {
		due = r.CooldownUntil
	}
	return s.schedule(ctx, tx, r, due, "")
}

func (s *Service) ListForCall(ctx context.Context, call gateway.Call) ([]store.AttentionState, error) {
	if call.Kind != "reflection_main" || !call.Audience.FrozenReflection() {
		return s.List(ctx, call.Kind)
	}
	var rows []store.AttentionState
	for _, st := range call.Audience.Attention {
		c, ok, err := s.DB.GetChat(ctx, st.Chat)
		if err != nil {
			return nil, err
		}
		if ok && s.eligible(c) && st.ChatEpoch == c.ChatEpoch {
			rows = append(rows, st)
		}
	}
	return rows, nil
}

func (s *Service) List(ctx context.Context, kind string) ([]store.AttentionState, error) {
	return s.ListAttention(ctx, s.DB, kind)
}

func (s *Service) ListAttention(ctx context.Context, qh store.Querier, kind string) ([]store.AttentionState, error) {
	a := s.cfg().Autonomy
	if !a.Enabled || !a.AttentionEnabled || !Internal(kind) {
		return nil, ErrDenied
	}
	q := "EXISTS (SELECT 1 FROM chats c WHERE c.chat = attention_state.chat AND c.chat_epoch = attention_state.chat_epoch AND c.status = 'active' AND c.type = 'group')"
	if list := a.AttentionAllowChats; len(list) != 0 {
		return store.List[store.AttentionState](ctx, qh, "chat", 0, q+" AND chat IN ?", list)
	}
	return store.List[store.AttentionState](ctx, qh, "chat", 0, q)
}
