package visibility

import (
	"context"
	"slices"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// SetPolicy 原子发布只读策略。修改配置时构造新快照后替换。
func (c *Checker) SetPolicy(p *Policy) { c.policy.Store(p.Clone()) }

func (c *Checker) IsStrictPrivate(ctx context.Context, q store.Querier, m MemoryView) bool {
	var p *Policy
	if c != nil {
		p = c.policy.Load()
	}
	if effectiveRule(m, p).Disclosure == DisclosureStrictPrivate {
		return true
	}
	links, err := versionLinks(ctx, q, m.VerID)
	if err != nil {
		return true
	}
	info, err := inspectSources(ctx, q, m, links, Audience{Policy: p})
	return err != nil || info.locked || info.invalid
}

func versionLinks(ctx context.Context, q store.Querier, ver string) ([]store.SourceLink, error) {
	return store.List[store.SourceLink](ctx, q, "", 0, "owner_type='memory_ver' AND owner_id=?", ver)
}

type sourceInfo struct {
	locked, outside, private, invalid, reflectionOnly bool
	nested                                           []store.SourceLink
}

// 沿版本引用检查所有硬锁，保留各自的原会话约束，防止改写派生记忆的来源绕过硬锁。
func inspectSources(ctx context.Context, q store.Querier, m MemoryView, links []store.SourceLink, a Audience) (sourceInfo, error) {
	var info sourceInfo
	path := map[string]bool{}
	var visit func(MemoryView, []store.SourceLink) error
	visit = func(v MemoryView, rows []store.SourceLink) error {
		path[v.VerID] = true
		defer delete(path, v.VerID)
		if effectiveRule(v, a.Policy).Disclosure == DisclosureStrictPrivate {
			info.locked = true
			typ, id, err := core.ParseChat(a.Chat)
			if err != nil || a.Chat != v.SourceChat || (typ == core.ChatPrivate || v.Visibility == "private") &&
				(typ != core.ChatPrivate || core.QQPerson(id) != v.Provider) {
				info.outside = true
			}
		}
		info.private = info.private || v.Visibility == "private"
		info.reflectionOnly = info.reflectionOnly || v.Visibility == "reflection_only"
		for _, l := range rows {
			info.private = info.private || l.Visibility == "private"
			info.reflectionOnly = info.reflectionOnly || l.Visibility == "reflection_only"
			if l.SourceType != "memory_ver" {
				continue
			}
			if path[l.SourceRef] {
				info.invalid = true
				continue
			}
			src, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id=?", l.SourceRef)
			if err != nil {
				return err
			}
			if !ok || src.Op == "delete" || a.HasMessageCutoff() && src.BasisPos > a.Cutoff {
				info.invalid = true
				continue
			}
			next, err := versionLinks(ctx, q, src.VerID)
			if err != nil {
				return err
			}
			info.nested = append(info.nested, next...)
			if err := visit(MemoryViewFromVersion(src), next); err != nil {
				return err
			}
		}
		return nil
	}
	err := visit(m, links)
	return info, err
}

func shared(ctx context.Context, q store.Querier, m MemoryView, a Audience, info sourceInfo, denied Result) (Result, error) {
	if info.locked || info.reflectionOnly || a.Chat == m.SourceChat || a.Chat == "" ||
		(a.Kind != "group" && a.Kind != "private" && a.Kind != "maintainer") {
		return denied, nil
	}
	r := effectiveRule(m, a.Policy)
	if a.Policy == nil || !a.Policy.EnableCrossChatShared || r.Disclosure != DisclosureSharedOpen || strings.TrimSpace(r.SharedContent) == "" {
		return denied, nil
	}
	grant, err := latestGrant(ctx, q, m.MemID, a.Chat, a.Cutoff, a.CutoffTime, true)
	if err != nil || grant.Action == "revoke" {
		return denied, err
	}
	allow := Result{Allowed: true, Reason: "VIS_SHARED_OPEN", DisclosedContent: r.SharedContent, HideSourceChat: true}
	if m.Provider == "self" && len(m.Subjects) == 0 && !info.private {
		return allow, nil
	}
	if m.Visibility == "self_only" {
		return denied, nil
	}
	if len(m.Subjects) != 1 || m.Subjects[0] == "" || !slices.Contains(a.EffectiveTargetSpeakers(), core.PersonKey(m.Subjects[0])) {
		return Result{Reason: "VIS_SPEAKER_AMBIGUOUS"}, nil
	}
	level := a.Policy.EffectiveLevel(core.PersonKey(m.Subjects[0]), a.Chat)
	if level == FamiliarityL1 || info.private && (level != FamiliarityL3 || !r.ApprovedByProvider) {
		return Result{Reason: "VIS_LEVEL_TOO_LOW"}, nil
	}
	return allow, nil
}
