package store

import (
	"context"

	"github.com/kissnab/claude_bridge/internal/core"
)

// LastRouteTurn 只供写清单的事务分配下一轮次，失败清单也占用轮次。
func (t *Tx) LastRouteTurn(ctx context.Context, chat core.ChatKey, epoch string) (int64, error) {
	var turn int64
	err := t.q(ctx).Raw(`SELECT COALESCE(MAX(CAST(ci.item_ref AS INTEGER)), 0)
		FROM context_items ci JOIN context_manifests cm ON cm.manifest_id=ci.manifest_id
		WHERE cm.chat=? AND ci.idx=-1 AND ci.item_kind='route' AND ci.item_key=?
		AND ci.item_ref=CAST(CAST(ci.item_ref AS INTEGER) AS TEXT)`, chat, epoch).Scan(&turn).Error
	return turn, err
}
