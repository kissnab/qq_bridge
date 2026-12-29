package memory

import (
	"errors"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
)

const (
	TierPermanent = "permanent"
	TierTemporary = "temporary"
	TierArchive   = "archive"
)

func NormalizeTier(tier string) (string, bool) {
	switch tier {
	case "":
		return TierPermanent, true
	case TierPermanent, TierTemporary, TierArchive:
		return tier, true
	default:
		return "", false
	}
}

// EffectiveTier 在读取时判定到期，保留原始时效和截止时间供维护者查询。
func EffectiveTier(tier string, expiresAt int64, now time.Time) string {
	if tier == TierTemporary && expiresAt > 0 && core.Millis(now) >= expiresAt {
		return TierArchive
	}
	normalized, _ := NormalizeTier(tier)
	return normalized
}

func resolveTier(tier string, days int, now time.Time) (string, int64, error) {
	tier, ok := NormalizeTier(tier)
	if !ok {
		return "", 0, errors.New("tier 必须为 permanent、temporary 或 archive")
	}
	if days < 0 || days > 365 {
		return "", 0, errors.New("ttl_days 超出 0..365 范围")
	}
	if tier != TierTemporary {
		return tier, 0, nil
	}
	if days == 0 {
		days = 14
	}
	return tier, core.Millis(now.Add(time.Duration(days) * 24 * time.Hour)), nil
}
