package ctxbuild

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// MemorySearcher 是 07 记忆服务的检索接口。
type MemorySearcher interface {
	Search(ctx context.Context, req memory.SearchRequest) (memory.SearchResult, error)
}

// MemoryCommitter 是可选的交付边界接触集登记接口（M-C03 / M-C04）。
type MemoryCommitter interface {
	CommitDeliveredMemoriesTx(ctx context.Context, tx *store.Tx, sesID, attID string, aud visibility.Audience, batchID string, delivered []memory.DeliveredMemory, now time.Time) error
}

// SelfAwarenessSource 返回 <self_awareness> 正文（07 §5.3、08 §4.4）；为空表示尚无自我认知文档。
type SelfAwarenessSource func() (string, error)

// SetMemory 接入 07 记忆检索服务，用于在上下文组装中按需自动召回 <memories>。
func (b *Builder) SetMemory(m MemorySearcher) { b.mem = m }

// SetSelfAwareness 接入 <self_awareness> 正文来源（变更时触发 system_hash 更新并新建会话）。
func (b *Builder) SetSelfAwareness(fn SelfAwarenessSource) { b.selfAwareness = fn }

const selfAwarenessBudgetTokens = 1200

func truncateTokens(s string, maxTokens int) string {
	if maxTokens <= 0 || Tokens(s) <= maxTokens {
		return s
	}
	rs := []rune(s)
	n := 0
	i := 0
	for ; i < len(rs); i++ {
		n += len(string(rs[i]))
		if (n+1)/2 > maxTokens {
			break
		}
	}
	return strings.TrimSpace(string(rs[:i])) + "…"
}

// recallMemories 根据本批新消息自动召回最多 5 条可见记忆，预算上限 b.cfg.Memories（07 §5.3）。
func (b *Builder) recallMemories(ctx context.Context, spec BuildSpec, msgs []store.Message) (string, []item, visibility.Audience, error) {
	if b.mem == nil || b.cfg.Memories <= 0 || len(msgs) == 0 {
		return "", nil, visibility.Audience{}, nil
	}
	// 汇总本批非自己、未撤回消息的查询词与按发送者分组的纯文本（MR-01）
	speakerTexts := map[core.PersonKey]string{}
	var queryParts []string
	for _, m := range msgs {
		if m.FromSelf || !m.RecalledAt.IsZero() {
			continue
		}
		txt := strings.TrimSpace(m.Text)
		if txt == "" {
			continue
		}
		queryParts = append(queryParts, txt)
		if m.Sender != "" {
			if prev := speakerTexts[m.Sender]; prev != "" {
				speakerTexts[m.Sender] = prev + " " + txt
			} else {
				speakerTexts[m.Sender] = txt
			}
		}
	}
	if len(queryParts) == 0 {
		return "", nil, visibility.Audience{}, nil
	}
	query := strings.Join(queryParts, " ")
	kind := "group"
	if b.id.IsMaintainerChat(spec.Chat) {
		kind = "maintainer"
	} else if typ, _, err := core.ParseChat(spec.Chat); err == nil && typ == core.ChatPrivate {
		kind = "private"
	}
	targets, count := visibility.ResolveTargetSpeakers(spec.Chat, msgs, spec.Triggers)
	aud := visibility.Audience{
		TargetSpeakers:    targets,
		SpeakerCount:      count,
		Chat:              spec.Chat,
		Kind:              kind,
		SessionID:         spec.Ses,
		SpeakerTexts:      speakerTexts,
		Cutoff:            spec.Cutoff,
		CutoffTime:        spec.CutoffTime,
		CutoffPublishedAt: spec.CutoffPublishedAt,
	}
	res, err := b.mem.Search(ctx, memory.SearchRequest{
		AttID:    spec.Att,
		TcID:     "", // 空表示上下文自动召回
		Audience: aud,
		Query:    query,
		Limit:    5,
	})
	if err != nil {
		return "", nil, aud, err
	}
	if len(res.Hits) == 0 {
		return "", nil, aud, nil
	}
	var bld strings.Builder
	var items []item
	budget := b.cfg.Memories
	for _, h := range res.Hits {
		var line strings.Builder
		fmt.Fprintf(&line, `<mem id="%s" kind="%s" evidence="%s"`, esc(h.Memory.MemID), esc(h.Memory.Category), esc(h.Memory.EvidenceKind))
		if h.Memory.Tier == memory.TierTemporary {
			line.WriteString(` tier="temporary"`)
		}
		if h.HideSourceChat {
			line.WriteString(` disclosure="shared">` + esc(h.DisclosedContent))
		} else {
			if h.Memory.SourceChat != "" {
				fmt.Fprintf(&line, ` source="%s"`, esc(string(h.Memory.SourceChat)))
			}
			if h.Annotation != "" {
				fmt.Fprintf(&line, ` note="%s"`, esc(h.Annotation))
			}
			line.WriteString(">")
			if h.Memory.Title != "" {
				line.WriteString(esc(h.Memory.Title) + "：")
			}
			line.WriteString(esc(h.Memory.Content))
			if h.Memory.EvidenceKind == "playful" {
				line.WriteString("（玩笑/设定）")
			}
		}
		line.WriteString("</mem>")
		t := line.String()
		tok := Tokens(t)
		itemKind := "memory"
		if h.IsPrivateInjection {
			itemKind = "private_memory"
		}
		if tok > budget {
			items = append(items, item{
				section: "memories", kind: itemKind, key: h.Memory.MemID, ref: h.Memory.VerID,
				outcome: "omitted", reason: "MEM_BUDGET_SKIPPED", tokens: tok,
			})
			continue
		}
		budget -= tok
		bld.WriteString(t + "\n")
		items = append(items, item{
			section: "memories", kind: itemKind, key: h.Memory.MemID, ref: h.Memory.VerID,
			outcome: "included", reason: string(h.Reason), tokens: tok,
		})
	}
	return bld.String(), items, aud, nil
}
