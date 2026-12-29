package reflect

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type FamiliaritySetArgs struct {
	Person string `json:"person"`
	Level  string `json:"level"`
	Reason string `json:"reason"`
}

func validSpeaker(person core.PersonKey, self int64) bool {
	id, err := core.ParsePerson(person)
	return err == nil && id != self && core.QQPerson(id) == person
}

func (s *Service) FamiliarityEnabled() bool {
	return s != nil && s.cfg().MemoryDisclosure.AutoEvolveEnabled
}

func (s *Service) SetFamiliarity(ctx context.Context, c gateway.Call, args FamiliaritySetArgs) error {
	cfg := s.cfg()
	d := cfg.MemoryDisclosure.WithEvolutionDefaults()
	if c.Kind != "reflection_main" || c.Audience.Kind != "reflection" || c.BatID == "" || !d.AutoEvolveEnabled {
		return memory.ErrWriteFenced
	}
	person := core.PersonKey(args.Person)
	if !validSpeaker(person, cfg.Identity.SelfQQ) {
		return gateway.ArgError{Msg: "需要有效的 qq:<正整数>，不能调整自己"}
	}
	if args.Level != "L1" && args.Level != "L2" && args.Level != "L3" {
		return gateway.ArgError{Msg: "熟悉度仅允许 L1、L2、L3"}
	}
	reason := strings.TrimSpace(args.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > 120 {
		return gateway.ArgError{Msg: "调整理由须为 1 至 120 个字符"}
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		r, _, err := writable(ctx, tx, c)
		if err != nil {
			return err
		}
		if r.TriggerKind == "manual" {
			return memory.ErrWriteFenced
		}
		reject := func(code core.ReasonCode, msg string) error {
			if err := tx.AuditDecision(ctx, store.Decision{At: s.Clock.Now(), Module: "08", SubjectType: "person",
				SubjectID: args.Person, Outcome: "denied", Reason: code, Refs: []string{c.BatID, c.ID}}); err != nil {
				return err
			}
			return gateway.ArgError{Msg: msg}
		}
		if slices.Contains(d.LockedPeople, args.Person) {
			return reject("FAMILIARITY_LOCKED", "该人员熟悉度已被维护者锁定")
		}
		states, err := store.List[store.PersonFamiliarityState](ctx, tx, "", 1, "person=?", person)
		if err != nil {
			return err
		}
		cur := visibility.DisclosurePolicy(d, states).PersonLevel(person)
		step := visibility.FamiliarityRank(visibility.FamiliarityLevel(args.Level)) - visibility.FamiliarityRank(cur)
		if step == 0 {
			return gateway.ArgError{Msg: "当前已是该档位"}
		}
		if step != 1 && step != -1 {
			return reject("FAMILIARITY_STEP_LIMIT", "每次只能升降一档")
		}
		staged, err := store.List[store.PersonFamiliarityEvent](ctx, tx, "", 5, "bat_id=? AND state='staged'", c.BatID)
		if err != nil {
			return err
		}
		for _, event := range staged {
			if event.Person == person {
				return reject("FAMILIARITY_STEP_LIMIT", "本轮已经调整过该人员")
			}
		}
		if len(staged) >= 5 {
			return reject("FAMILIARITY_STEP_LIMIT", "本轮最多调整五人")
		}
		var days store.FamiliarityDays
		if step > 0 {
			counts, err := store.CountFamiliarityDays(ctx, tx, []core.PersonKey{person}, r.CutoffAt)
			if err != nil {
				return err
			}
			days = counts[person]
			active, interactive := d.EvolveMinDaysL2, 1
			sameDay := false
			if args.Level == "L3" {
				active, interactive = d.EvolveMinDaysL3, 2
				sameDay = len(states) > 0 && states[0].UpdatedDay == r.BusinessDay
			}
			if days.Active < active || days.Interactive < interactive || sameDay {
				msg := fmt.Sprintf("发言 %d/%d 天，同会话互动 %d/%d 天", days.Active, active, days.Interactive, interactive)
				if sameDay {
					msg += "，本业务日已调整，不能再升 L3"
				}
				return reject("FAMILIARITY_THRESHOLD_UNMET", msg)
			}
		}
		return store.Insert(ctx, tx, &store.PersonFamiliarityEvent{
			EvID: core.NewID("fam"), BatID: c.BatID, TcID: c.ID, Day: r.BusinessDay, Person: person,
			FromLevel: string(cur), ToLevel: args.Level, ActiveDays: days.Active,
			Reason: reason, State: "staged", CreatedAt: s.Clock.Now(),
		})
	})
}

func discardFamiliarity(ctx context.Context, tx *store.Tx, bat string) error {
	_, err := store.Update[store.PersonFamiliarityEvent](ctx, tx, map[string]any{"state": "discarded"},
		"bat_id=? AND state='staged'", bat)
	return err
}

func publishFamiliarity(ctx context.Context, tx *store.Tx, bat string, now time.Time) (int, error) {
	events, err := store.List[store.PersonFamiliarityEvent](ctx, tx, "ev_id", 0, "bat_id=? AND state='staged'", bat)
	if err != nil || len(events) == 0 {
		return 0, err
	}
	for _, e := range events {
		// 网关若未能提交工具收尾事务，不能让尚未确认成功的调用进入投影。
		tc, ok, err := store.Get[store.ToolCall](ctx, tx, "tc_id=?", e.TcID)
		if err != nil {
			return 0, err
		}
		if !ok || tc.Status != "ok" {
			return 0, memory.ErrWriteFenced
		}
		n, err := store.Update[store.PersonFamiliarityState](ctx, tx, map[string]any{
			"level": e.ToLevel, "reason": e.Reason, "updated_day": e.Day, "updated_bat": bat, "updated_at": store.Ms(now),
		}, "person=?", e.Person)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			if err := store.Insert(ctx, tx, &store.PersonFamiliarityState{Person: e.Person, Level: e.ToLevel,
				Reason: e.Reason, UpdatedDay: e.Day, UpdatedBat: bat, UpdatedAt: now}); err != nil {
				return 0, err
			}
		}
		if err := tx.InsertDecision(ctx, store.Decision{At: now, Module: "08", SubjectType: "person",
			SubjectID: string(e.Person), Outcome: "published", Reason: "FAMILIARITY_EVOLVED", Refs: []string{bat, e.TcID, e.EvID},
			Detail: map[string]any{"from": e.FromLevel, "to": e.ToLevel, "active_days": e.ActiveDays}}); err != nil {
			return 0, err
		}
	}
	_, err = store.Update[store.PersonFamiliarityEvent](ctx, tx, map[string]any{"state": "published"},
		"bat_id=? AND state='staged'", bat)
	return len(events), err
}
