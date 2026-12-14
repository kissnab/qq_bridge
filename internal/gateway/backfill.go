package gateway

import (
	"context"
	"strconv"

	"github.com/kissnab/claude_bridge/internal/store"
)

// CommitBackfill 与最终交付复查共用写事务，拒绝或截掉的条目不可引用。
func CommitBackfill(ctx context.Context, tx *store.Tx, att, manifest, tc string, rows []BackfillMeta) error {
	var idx int
	if manifest != "" {
		last, err := store.List[store.ManifestItem](ctx, tx, "idx DESC", 1, "manifest_id = ?", manifest)
		if err != nil {
			return err
		}
		if len(last) > 0 {
			idx = last[0].Idx + 1
		}
	}
	for _, m := range rows {
		if _, err := store.InsertIgnore(ctx, tx, &store.AttemptRef{AttID: att, MsgSeq: m.MsgSeq, TcID: tc}); err != nil {
			return err
		}
		if manifest == "" {
			continue
		}
		row := store.ManifestItem{DeliveryVerified: true, ManifestID: manifest, Idx: idx, Section: "tool:" + tc, Kind: "backfill",
			Key: strconv.FormatInt(m.MsgSeq, 10), Ref: m.MsgRef, Outcome: "included", Tokens: tokens(m.FullText)}
		if m.Partial {
			row.Outcome, row.RenderedExcerpt = "partial", m.FullText
		}
		if err := store.Insert(ctx, tx, &row); err != nil {
			return err
		}
		idx++
	}
	return nil
}
