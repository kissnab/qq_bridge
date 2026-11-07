package wake

import (
	"context"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Forever 表示一直暂停或静音，直到手动恢复。
var Forever = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// Pause 暂停所有需要模型的唤醒（03 §4.2、12 的 /pause）。消息照常保存。
func (o *Orchestrator) Pause(ctx context.Context, until time.Time, by string) error {
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		now := o.d.Clock.Now()
		if _, ok, err := store.Get[store.Pause](ctx, tx, "id = 1"); err != nil {
			return err
		} else if !ok {
			return store.Insert(ctx, tx, &store.Pause{ID: 1, Until: until, By: by, At: now})
		}
		_, err := store.Update[store.Pause](ctx, tx, map[string]any{"until_at": store.Ms(until), "by_who": by, "at": store.Ms(now)}, "id = 1")
		return err
	})
}

// Resume 解除全局暂停。
func (o *Orchestrator) Resume(ctx context.Context, by string) error {
	err := o.Pause(ctx, time.Time{}, by)
	o.wakeUp()
	return err
}

// Mute 静音一个会话；until 为零值时解除（03 §4.2）。消息照常保存，处理位置不动。
func (o *Orchestrator) Mute(ctx context.Context, chat core.ChatKey, until time.Time) error {
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		if _, ok, err := store.Get[store.ChatState](ctx, tx, "chat = ?", string(chat)); err != nil {
			return err
		} else if !ok {
			return store.Insert(ctx, tx, &store.ChatState{Chat: chat, MutedUntil: until})
		}
		_, err := store.Update[store.ChatState](ctx, tx, map[string]any{"muted_until": store.Ms(until)}, "chat = ?", string(chat))
		return err
	})
	o.wakeUp()
	return err
}

// ResetSession 关闭会话的 Claude 会话，下次新建（03 §6.2 的 manual）。chat 为空时关闭全部。
func (o *Orchestrator) ResetSession(ctx context.Context, chat core.ChatKey, by string) (int, error) {
	n := 0
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		cond, args := "state = ?", []any{"active"}
		if chat != "" {
			cond, args = "state = ? AND chat = ?", []any{"active", string(chat)}
		}
		ss, err := store.List[store.Session](ctx, tx, "", 0, cond, args...)
		if err != nil {
			return err
		}
		for _, s := range ss {
			if _, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "closed", "closed_at": store.Ms(o.d.Clock.Now()), "close_reason": "manual"},
				"ses_id = ? AND state = ?", s.ID, "active"); err != nil {
				return err
			}
			if err := o.decide(ctx, tx, "session", s.ID, "closed", "SESSION_CLOSED", map[string]any{"reason": "manual", "by": by}); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}
