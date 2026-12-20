package ctxbuild

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func (b *Builder) recordExposure(ctx context.Context, tx *store.Tx, m store.Manifest, at time.Time) error {
	log := visibility.ExposureLog{Ctx: ctx, Tx: tx, Ses: m.SesID, Att: m.AttID, At: at}
	if m.Mode == "new" {
		// 只有创建会话的尝试可以初始化完整性，恢复旧会话时不提升标记。
		a, ok, err := store.Get[store.Attempt](ctx, tx, "att_id=? AND ses_id=?", m.AttID, m.SesID)
		if err != nil || !ok || !strings.HasPrefix(a.SessionDecision, "new:") {
			log.Incomplete = true
		}
		if !log.Incomplete {
			_, err = store.Update[store.Session](ctx, tx, map[string]any{"exposure_complete": true}, "ses_id=?", m.SesID)
			log.Incomplete = err != nil
		}
		s, ok, err := store.Get[store.Session](ctx, tx, "ses_id=?", m.SesID)
		var parts map[string]string
		if err != nil || !ok || json.Unmarshal(s.SystemParts, &parts) != nil {
			log.Incomplete = true
		}
		if want := parts["self_awareness"]; want != "" {
			doc, ok, err := store.Get[store.MindDoc](ctx, tx, "doc_id='self'")
			body := strings.TrimSpace(doc.Content)
			if Tokens(body) > selfAwarenessBudgetTokens {
				body = truncateTokens(body, selfAwarenessBudgetTokens)
			}
			if err != nil || !ok || hash([]byte(body)) != want {
				log.Incomplete = true
			}
			log.Add("mind_doc", "self", doc.VerID)
		}
	}
	items, err := store.List[store.ManifestItem](ctx, tx, "idx", 0, "manifest_id=? AND outcome IN ?", m.ID, []string{"included", "partial", "stub"})
	if err != nil {
		log.Incomplete = true
	}
	for _, it := range items {
		switch it.Kind {
		case "msg", "backfill":
			log.Add("message", it.Key, it.Ref)
		case "private_memory", "memory":
			log.Add("memory", it.Key, it.Ref)
		case "person", "group", "relation":
			log.Add("relation", it.Key, it.Ref)
		case "plan":
			if !b.id.IsMaintainerChat(m.Chat) {
				p, ok, err := store.Get[store.Plan](ctx, tx, "plan_id=? AND ver_id=? AND target_chat=? AND state='scheduled'", it.Key, it.Ref, m.Chat)
				if err != nil || !ok || !visibility.PlanVisible(ctx, tx, p.PlanID, p.VerID, p.ExposureComplete, m.Chat) {
					return errors.New("PLAN_NOTE_WITHHELD")
				}
			}
			log.Add("plan", it.Key, it.Ref)
		case "episode", "digest", "mind_doc", "note":
			log.Add(it.Kind, it.Key, it.Ref)
		}
	}
	return log.Finish()
}
