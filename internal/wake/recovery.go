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
		o.endAttempt(ctx, a, bat, class, "WAKE_RECOVERED", delivered, delivered)
		if o.d.Ledger != nil {
			_ = o.d.Ledger.SettleAttempt(ctx, a.ID, delivered) // 用量缺失按预留计入（00 §6.6）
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
		o.requeue(ctx, w, "WAKE_RECOVERED", w.AttemptsCounted)
	}
	// 探测租约一律清空（03 §4.3 第 5 步）
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.BrainState](ctx, tx, map[string]any{"probe_att": "", "check_att": ""}, "id = 1")
		if err != nil {
			return err
		}
		_, err = store.Update[store.Batch](ctx, tx, map[string]any{"state": "discarded"}, "state = ?", "open")
		return err
	})
}
