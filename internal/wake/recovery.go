package wake

import (
	"context"

	"github.com/kissnab/claude_bridge/internal/store"
)

// Recover 是启动恢复（03 §9.2）：在调度器开始取任务之前，按批次、尝试、唤醒和结算的状态组合裁定，不调用模型。
// P1 的批次只有待发消息，发布在一个事务中完成，所以不会留下 committed 的批次。
func (o *Orchestrator) Recover(ctx context.Context) error {
	atts, err := store.List[store.Attempt](ctx, o.d.DB, "", 0, "state IN ?", []string{"preparing", "running"})
	if err != nil {
		return err
	}
	for _, a := range atts {
		delivered := a.Delivery != "none"
		class := ""
		if delivered {
			class = "crash" // 没有经过正常停止就中断，按 crash 计入（03 §9.1）
		}
		bat := store.Batch{ID: a.BatID}
		if err := o.endAttempt(ctx, a, bat, class, "WAKE_RECOVERED", delivered, delivered); err != nil {
			return err
		}
		if o.d.Ledger != nil {
			_ = o.d.Ledger.SettleAttempt(ctx, a.ID) // 单一账本口径：由 reservation_runs 裁定已知/未知（00 §6.6）
		}
		if delivered {
			_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
				w, ok, err := store.Get[store.Wake](ctx, tx, "wak_id = ?", a.WakID)
				if err != nil || !ok {
					return err
				}
				_, err = store.Update[store.Wake](ctx, tx, map[string]any{"attempts_counted": w.AttemptsCounted + 1}, "wak_id = ?", w.ID)
				return err
			})
		}
	}
	if err := o.settleOrphans(ctx); err != nil {
		return err
	}
	ws, err := store.List[store.Wake](ctx, o.d.DB, "", 0, "state = ?", StateRunning)
	if err != nil {
		return err
	}
	for _, w := range ws {
		max := Kinds[w.Kind].MaxAttempts
		if max == 0 {
			max = o.d.Config.MaxAttempts
		}
		if w.AttemptsCounted >= max {
			o.abandon(ctx, w, "crash", w.AttemptsCounted)
			continue
		}
		if err := o.requeue(ctx, w, "WAKE_RECOVERED", w.AttemptsCounted); err != nil {
			return err
		}
	}
	// 探测租约一律清空（03 §4.3 第 5 步）
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		orphans, err := store.List[store.Session](ctx, tx, "", 0, "state='transient'")
		if err != nil {
			return err
		}
		for _, ses := range orphans {
			if _, err := store.Update[store.Session](ctx, tx, map[string]any{
				"state": "lost", "closed_at": store.Ms(o.d.Clock.Now()), "close_reason": "crash_recover",
			}, "ses_id=?", ses.ID); err != nil {
				return err
			}
			if err := o.decide(ctx, tx, "session", ses.ID, "lost", "SESSION_LOST", map[string]any{"reason": "crash_recover"}); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.BrainState](ctx, tx, map[string]any{"probe_att": "", "check_att": ""}, "id = 1"); err != nil {
			return err
		}
		if _, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{"probe_att": "", "check_att": ""}, "provider <> ?", ""); err != nil {
			return err
		}
		_, err = store.Update[store.Batch](ctx, tx, map[string]any{"state": "discarded"}, "state = ?", "open")
		return err
	})
}

// settleOrphans 结算启动时仍未结算的预留（评审 C-07）：发布之后、结算之前停止的尝试，失败收尾之后、结算之前停止的尝试，
// /check 和回放（回放的尝试不在 attempts 中，只有正式账本的预留）。业务结果不变，只补计账；按尝试 ID 只结算一次。
// 单一账本口径：完全由 reservation_runs 中的登记与实绩决定已知与否，不再回看 attempt_runs.result。
func (o *Orchestrator) settleOrphans(ctx context.Context) error {
	if o.d.Ledger == nil {
		return nil
	}
	rs, err := store.List[store.Reservation](ctx, o.d.DB, "", 0, "state = ?", "open")
	if err != nil {
		return err
	}
	for _, r := range rs {
		if err := o.d.Ledger.SettleAttempt(ctx, r.AttID); err != nil {
			return err
		}
		o.d.Log.Info("启动时结算遗留的预留", "att", r.AttID, "scope", r.Scope)
	}
	return nil
}
