package store

import (
	"context"
	"time"

	"gorm.io/gorm"
)

// View 把多次读取固定在同一个 SQLite 快照中。
func (db *DB) View(ctx context.Context, fn func(Querier) error) error {
	return db.read(ctx).Transaction(func(g *gorm.DB) error { return fn(&Tx{g: g}) })
}

type EpisodeSource struct {
	Seq, Received int64
	Chat, Sender, Kind, Outcome, Body string
	FromSelf bool
}

// EpisodeSources 不把 partial 的原文带出 SQL。先选主上下文，再选完整或最长交付。
func EpisodeSources(ctx context.Context, q Querier, ses string) ([]EpisodeSource, error) {
	var rows []EpisodeSource
	err := q.gormDB(ctx).Raw(`
		WITH delivered AS (
			SELECT m.msg_seq AS seq, m.received_at AS received, m.chat, m.sender, m.from_self,
				ci.item_kind AS kind, ci.outcome,
				CASE WHEN ci.outcome='included' THEN m.text ELSE ci.rendered_excerpt END AS body,
				row_number() OVER (PARTITION BY m.msg_seq ORDER BY
					ci.item_kind='msg' DESC, ci.outcome='included' DESC, length(ci.rendered_excerpt) DESC,
					cm.created_at, ci.idx, cm.manifest_id) AS rn
			FROM context_manifests cm JOIN context_items ci ON ci.manifest_id=cm.manifest_id
			JOIN messages m ON m.msg_seq=CAST(ci.item_key AS INTEGER) AND m.chat=cm.chat
			WHERE cm.ses_id=? AND cm.delivery='succeeded'
				AND (ci.item_kind='msg' OR (ci.item_kind='backfill' AND ci.delivery_verified=1)) AND ci.outcome IN ('included','partial')
				AND m.kind='chat' AND m.recalled_at=0
				AND (ci.delivery_verified=1 OR ci.outcome='partial' OR NOT EXISTS (
					SELECT 1 FROM json_each(m.segments_json) seg
					WHERE json_extract(seg.value,'$.type') IN ('long','forward','reply')
				))
		), replies AS (
			SELECT DISTINCT m.msg_seq AS seq, m.received_at AS received, m.chat, m.sender, m.from_self,
				'msg' AS kind, 'included' AS outcome, m.text AS body
			FROM outbox o JOIN messages m ON m.out_id=o.out_id AND m.platform_msg_id=o.platform_message_id
			WHERE o.ses_id=? AND o.source='reply' AND o.state='sent' AND m.chat=o.chat
				AND m.from_self=1 AND m.kind='chat' AND m.recalled_at=0
		)
		SELECT * FROM replies
		UNION ALL
		SELECT seq, received, chat, sender, from_self, kind, outcome, body FROM delivered
		WHERE rn=1 AND NOT EXISTS (SELECT 1 FROM replies r WHERE r.seq=delivered.seq)
		ORDER BY seq`, ses, ses).Scan(&rows).Error
	return rows, err
}

func LatestPublishes(ctx context.Context, q Querier, kind string, cut time.Time) ([]EntityPublish, error) {
	return List[EntityPublish](ctx, q, "entity_id", 0, `pub_seq IN (
		SELECT pub_seq FROM (SELECT pub_seq, row_number() OVER (
			PARTITION BY entity_id ORDER BY published_at DESC, pub_seq DESC) AS rn
			FROM entity_publishes WHERE entity_type=? AND published_at<?) WHERE rn=1)`, kind, Ms(cut))
}

func UsageTotals(ctx context.Context, q Querier, from, to time.Time) (int64, int64, error) {
	// 旧记录和直接入账的请求没有暂记阶段的结算时间，沿用 at。
	var totals struct{ InTokens, OutTokens int64 }
	err := q.gormDB(ctx).Raw(`SELECT coalesce(sum(input + cache_write + cache_read),0) AS in_tokens, coalesce(sum(output),0) AS out_tokens
		FROM usage_requests WHERE provisional=0 AND coalesce(nullif(settled_at,0),at)>=?
		AND coalesce(nullif(settled_at,0),at)<?`, Ms(from), Ms(to)).Scan(&totals).Error
	return totals.InTokens, totals.OutTokens, err
}
