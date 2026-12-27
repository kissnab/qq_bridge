package wake

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

func isActive(kind string) bool {
	return kind == KindPlan.Name || kind == KindBrief.Name || kind == KindCheck.Name || kind == KindFreeTime.Name
}

func incompatible(a, b string) bool {
	return a != b && (isActive(a) || isActive(b))
}

func allowed(chat core.ChatKey, list []string) bool {
	return len(list) == 0 || slices.Contains(list, string(chat))
}

func (o *Orchestrator) enabled(kind string, chat core.ChatKey) bool {
	cfg := o.rt.Config()
	a := cfg.Autonomy
	switch kind {
	case KindPlan.Name:
		return a.Enabled && a.PlansEnabled && allowed(chat, a.PlanAllowChats)
	case KindBrief.Name:
		return a.Enabled && cfg.Reflect.DailyBriefToMaintainer && o.d.Identity.IsMaintainerChat(chat)
	case KindCheck.Name:
		return a.Enabled && a.AttentionEnabled && allowed(chat, a.AttentionAllowChats)
	case KindFreeTime.Name:
		return a.Enabled && a.FreeTimeEnabled && len(cfg.Schedule.FreeTimeSlots) > 0
	}
	return true
}

// AllowsTools 让已签发的工具令牌也遵守活动开关和会话白名单。
func (o *Orchestrator) AllowsTools(kind string, chat core.ChatKey) bool {
	return !isActive(kind) || o.enabled(kind, chat)
}

func triggerKind(t store.Trigger) Kind {
	k := Kinds[t.Kind]
	if t.Floor && t.Kind == KindCheck.Name {
		k.Priority, k.Scope = 5, usage.ScopeCheckFloor
	}
	return k
}

func brake(kind string, pro usage.ProState) bool {
	tier := usage.Tier(pro.Utilization)
	if pro.Rejected || tier >= .90 {
		return true
	}
	switch kind {
	case KindPlan.Name, KindBrief.Name, KindFreeTime.Name, "replay":
		return tier >= .60
	case KindCheck.Name, KindReflectionMain.Name, KindReflectionSelf.Name:
		return tier >= .75
	}
	return false
}

// takeSlot 按调度器的优先级顺序竞争槽位。复盘也不能占掉最后一个聊天槽。
func (o *Orchestrator) takeSlot(w store.Wake) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	slots := o.d.Config.Slots
	if len(o.active) >= slots || o.active[w.Chat] {
		return false
	}
	if isActive(w.Kind) {
		if o.hasAutonomous || (slots == 2 && o.active["reflection"]) {
			return false
		}
		o.autonomous, o.hasAutonomous = w.Chat, true
	}
	o.active[w.Chat] = true
	return true
}

func (o *Orchestrator) withdraw(ctx context.Context, tx *store.Tx, w store.Wake) error {
	if _, err := store.Update[store.Wake](ctx, tx, map[string]any{
		"state": StateCancelled, "end_reason": "WAKE_DEFERRED", "ended_at": store.Ms(o.d.Clock.Now()),
	}, "wak_id = ?", w.ID); err != nil {
		return err
	}
	if fn := o.d.OnReturnToSchedule; fn != nil {
		if err := fn(ctx, tx, w); err != nil {
			return err
		}
	}
	return o.decide(ctx, tx, "wake", w.ID, "cancelled", "WAKE_DEFERRED", map[string]any{"returned": true})
}

var shanghai = func() *time.Location {
	zone, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*60*60)
	}
	return zone
}()

// QuietUntil 返回当前静默区间的开区间终点，清醒时返回零值。
func QuietUntil(s config.ScheduleConfig, now time.Time) time.Time {
	if !s.Enabled {
		return time.Time{}
	}
	from, to, _ := strings.Cut(s.QuietHours, "-")
	local := now.In(shanghai)
	date := local.Format(time.DateOnly) + " "
	start, err1 := time.ParseInLocation("2006-01-02 15:04", date+from, shanghai)
	end, err2 := time.ParseInLocation("2006-01-02 15:04", date+to, shanghai)
	if err1 != nil || err2 != nil {
		return time.Time{}
	}
	if start.After(end) {
		if local.Before(end) {
			start = start.AddDate(0, 0, -1)
		} else {
			end = end.AddDate(0, 0, 1)
		}
	}
	if !local.Before(start) && local.Before(end) {
		return end
	}
	return time.Time{}
}

func (o *Orchestrator) quiet(ctx context.Context, tx *store.Tx, w store.Wake, now time.Time) bool {
	s := o.rt.Config().Schedule
	end := QuietUntil(s, now)
	if end.IsZero() {
		return false
	}
	switch w.Kind {
	case KindPrivate.Name, KindMention.Name:
		return !s.QuietAllowMentions && !(w.Kind == KindPrivate.Name && o.d.Identity.IsMaintainerChat(w.Chat))
	case KindFollowUp.Name:
		f, ok, err := store.Get[store.FollowupState](ctx, tx, "chat = ?", w.Chat)
		return err != nil || !ok || !now.Before(f.WindowUntil) || f.ChainStartedAt.IsZero() || QuietUntil(s, f.ChainStartedAt).Equal(end)
	default:
		return isActive(w.Kind) || w.Kind == "daily_brief"
	}
}

func (o *Orchestrator) sleep(ctx context.Context, tx *store.Tx, w store.Wake, now time.Time) error {
	due := QuietUntil(o.rt.Config().Schedule, now)
	if isActive(w.Kind) {
		due = due.Add(rand.N(10 * time.Minute))
	}
	var keep []store.Trigger
	for _, t := range w.Triggers {
		if t.Deadline == 0 || store.Ms(due) < t.Deadline {
			keep = append(keep, t)
		}
	}
	state := StateDeferred
	set := map[string]any{"not_before": store.Ms(due), "defer_reason": "WAKE_QUIET_HOURS"}
	if len(keep) == 0 {
		state = StateCancelled
		set["end_reason"], set["ended_at"] = "WAKE_EXPIRED", store.Ms(now)
	} else {
		w.Triggers = keep
		recompute(&w, due)
		set["triggers_json"], set["priority"], set["kind"] = jsonOf(keep), w.Priority, w.Kind
	}
	set["state"] = state
	if _, err := store.Update[store.Wake](ctx, tx, set, "wak_id = ?", w.ID); err != nil {
		return err
	}
	return o.decide(ctx, tx, "wake", w.ID, state, "WAKE_QUIET_HOURS", map[string]any{"until": store.Ms(due)})
}

func (o *Orchestrator) CheckHealthyTx(ctx context.Context, tx *store.Tx, chat core.ChatKey) bool {
	snap, err := o.rt.SnapshotTx(ctx, tx)
	if err != nil {
		return false
	}
	snap, _, reason := o.wakeRoute(ctx, tx, store.Wake{Kind: KindCheck.Name, Chat: chat}, snap)
	if reason != "" || !o.rt.usable(snap) {
		return false
	}
	bs, err := o.brain.targetIn(ctx, tx, snap.target())
	return err == nil && bs.State == BrainHealthy
}

// FreeTimeSlot 与聊天调度共用同一槽位表。返回 nil 表示稍后再试。
func (o *Orchestrator) FreeTimeSlot(ctx context.Context) (func(), error) {
	const key core.ChatKey = "free_time"
	if !o.takeSlot(store.Wake{Chat: key, Kind: KindFreeTime.Name}) {
		return nil, nil
	}
	release := func() {
		o.releaseSlot(key)
		o.wakeUp()
	}
	if o.d.Config.Slots == 1 {
		n, err := store.Count[store.Wake](ctx, o.d.DB,
			"state IN ? AND not_before<=? AND priority<?", []string{StateQueued, StateDeferred},
			store.Ms(o.d.Clock.Now()), KindFreeTime.Priority)
		if err != nil || n > 0 {
			release()
			return nil, err
		}
	}
	return release, nil
}
