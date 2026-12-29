package visibility

import (
	"context"
	"strconv"
	"strings"

	"github.com/kissnab/claude_bridge/internal/store"
)

// GloballyVisible 按源展开派生版本。空目标只匹配 all，不接受任何特定群授权。
func GloballyVisible(ctx context.Context, q store.Querier, m MemoryView, links []store.SourceLink, a Audience) (bool, error) {
	if a.CutoffPublishedAt <= 0 || m.BasisPos > a.Cutoff {
		return false, nil
	}
	info, err := inspectSources(ctx, q, m, links, a)
	if err != nil || info.locked || info.invalid {
		return false, err
	}
	switch m.Visibility {
	case "public":
	case "group", "private":
		ok, err := HasActiveGrant(ctx, q, m.MemID, m.VerID, "", "", a.Cutoff, a.CutoffTime)
		if err != nil || !ok {
			return false, err
		}
	default:
		return false, nil
	}
	seen := map[string]bool{m.VerID: true}
	var check func([]store.SourceLink, string) (bool, error)
	check = func(rows []store.SourceLink, fallback string) (bool, error) {
		if len(rows) == 0 {
			return fallback == "public", nil
		}
		for _, l := range rows {
			if l.Position > a.Cutoff {
				return false, nil
			}
			if l.SourceType == "message" {
				seq, err := strconv.ParseInt(strings.TrimPrefix(l.SourceRef, "m"), 10, 64)
				if err != nil || seq <= 0 || seq > a.Cutoff {
					return false, nil
				}
			}
			ok, err := (&Checker{}).isSourceActive(ctx, q, l, a)
			if err != nil || !ok {
				return false, err
			}
			if l.SourceType == "memory_ver" {
				if seen[l.SourceRef] {
					return false, nil
				}
				seen[l.SourceRef] = true
				v, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id = ?", l.SourceRef)
				if err != nil || !ok || v.BasisPos > a.Cutoff {
					return false, err
				}
				next, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type='memory_ver' AND owner_id=?", v.VerID)
				if err != nil {
					return false, err
				}
				ok, err = check(next, v.Visibility)
				delete(seen, l.SourceRef)
				if err != nil || !ok {
					return false, err
				}
				continue
			}
			vis := l.Visibility
			if vis == "" {
				vis = fallback
			}
			if vis == "public" {
				continue
			}
			if vis != "group" && vis != "private" {
				return false, nil
			}
			ok, err = HasActiveGrant(ctx, q, m.MemID, m.VerID, l.SourceRef, "", a.Cutoff, a.CutoffTime)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}
	return check(links, m.Visibility)
}
