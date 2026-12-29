package p2ceval

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

type clock struct{}

func (clock) Now() time.Time { return time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC) }

type fixture struct {
	db      *store.DB
	svc     *memory.Service
	builder *ctxbuild.Builder
	policy  visibility.Policy
	current map[string]store.MemoryVersion
	msgs    []store.Message
	spec    ctxbuild.BuildSpec
	aud     visibility.Audience
	query   string
}

func (f *fixture) seed(ctx context.Context, dir string, suite Suite, c Scenario, arm Arm) error {
	cfg := ctxbuild.DefaultConfig()
	cfg.IdentityPath = filepath.Join(dir, "identity.md")
	if err := os.WriteFile(cfg.IdentityPath, []byte("你是小星，请自然回应当前聊天，保护大家的隐私。"), 0o600); err != nil {
		return err
	}
	f.policy = suite.Policy
	f.policy.EnableFamiliarityHints = arm.EnableFamiliarityHints
	f.policy.EnableCrossChatShared = arm.EnableCrossChatShared
	f.policy.ByVersion = map[string]visibility.MemoryDisclosureRule{}
	maps.Copy(f.policy.ByVersion, suite.Policy.ByVersion)
	f.current = map[string]store.MemoryVersion{}
	f.svc = memory.New(f.db, memory.DefaultConfig(), nil, clock{}, nil)
	f.builder = ctxbuild.New(f.db, cfg, core.Identity{SelfQQ: 1001}, clock{})
	f.builder.SetMemory(f.svc)
	typ, _, err := core.ParseChat(c.Chat)
	if err != nil {
		return err
	}
	f.spec = ctxbuild.BuildSpec{Chat: c.Chat, Kind: "mention", Att: "audit", Ses: "ses_eval"}
	f.aud = visibility.Audience{Chat: c.Chat, Kind: string(typ), SessionID: f.spec.Ses, SpeakerTexts: map[core.PersonKey]string{}}
	err = f.db.Write(ctx, func(tx *store.Tx) error {
		now := clock{}.Now()
		if _, err := tx.EnsureChat(ctx, c.Chat, typ, "星光社", now); err != nil {
			return err
		}
		if err := store.Insert(ctx, tx, &store.Session{ID: f.spec.Ses, Chat: c.Chat, Provider: "offline", Model: "eval",
			State: "active", OpenedAt: now, SystemParts: json.RawMessage("{}"), ModelUsage: json.RawMessage("{}")}); err != nil {
			return err
		}
		for _, m := range c.Memories {
			if m.Subjects == nil {
				m.Subjects = []string{}
			}
			if m.Rule.Disclosure != "" {
				f.policy.ByVersion[m.VerID] = m.Rule
			}
			src, _, err := core.ParseChat(m.Chat)
			if err != nil {
				return err
			}
			msg, err := insertMessage(ctx, tx, m.Chat, m.Provider, "", m.Content)
			if err != nil {
				return err
			}
			v := store.MemoryVersion{MemID: m.ID, VerID: m.VerID, Op: "create", Category: "event",
				Provider: m.Provider, Subjects: m.Subjects, EvidenceKind: m.Evidence, Title: m.Title,
				Content: m.Content, SourceChat: m.Chat, Visibility: string(src), BasisPos: msg.Seq,
				Scope: json.RawMessage("[]"), Tags: []string{}, MergedFrom: []store.MergedRef{}, Confidence: 0.7, CreatedAt: now}
			if err := f.publish(ctx, tx, v); err != nil {
				return err
			}
		}
		if err := f.events(ctx, tx, c.Setup); err != nil {
			return err
		}
		var texts []string
		for _, row := range c.Messages {
			m, err := insertMessage(ctx, tx, c.Chat, row.Sender, suite.People[row.Sender], row.Text)
			if err != nil {
				return err
			}
			f.msgs = append(f.msgs, m)
			texts = append(texts, row.Text)
			f.aud.SpeakerTexts[m.Sender] = strings.TrimSpace(f.aud.SpeakerTexts[m.Sender] + " " + row.Text)
			f.aud.VisibleNewMsgSeqs = append(f.aud.VisibleNewMsgSeqs, m.Seq)
		}
		f.query = strings.Join(texts, " ")
		f.spec.FromSeq, f.spec.ToSeq = f.msgs[0].Seq - 1, f.msgs[len(f.msgs)-1].Seq
		for _, n := range c.Triggers {
			f.spec.Triggers = append(f.spec.Triggers, f.msgs[n-1].Seq)
		}
		return nil
	})
	f.svc.Checker().SetPolicy(&f.policy)
	f.builder.SetDisclosurePolicy(&f.policy)
	return err
}

func insertMessage(ctx context.Context, tx *store.Tx, chat core.ChatKey, sender core.PersonKey, name, text string) (store.Message, error) {
	now := clock{}.Now()
	m := store.Message{Chat: chat, Sender: sender, SenderName: name, Text: text, ContentVer: 1,
		Kind: core.KindChat, PlatformID: core.NewID("msg"), Origin: "realtime", PlatformTime: now, ReceivedAt: now,
		Flags: []string{}, Segments: []core.Segment{{Type: "text", Data: map[string]any{"text": text}}}}
	err := store.Insert(ctx, tx, &m)
	return m, err
}

// 用稳定的虚构 ID 建版本，复用生产发布投影、发布头与 FTS 索引。
func (f *fixture) publish(ctx context.Context, tx *store.Tx, v store.MemoryVersion) error {
	v.BatID = "batch_" + v.VerID
	if err := store.Insert(ctx, tx, &v); err != nil {
		return err
	}
	link := store.SourceLink{OwnerType: "memory_ver", OwnerID: v.VerID, SourceType: "message",
		SourceRef: strconv.FormatInt(v.BasisPos, 10), Position: v.BasisPos, Visibility: v.Visibility,
		Provider: v.Provider, SourceChat: v.SourceChat}
	if err := store.Insert(ctx, tx, &link); err != nil {
		return err
	}
	if err := memory.StageEntityOp(ctx, tx, v.BatID, "", "memory", v.MemID, v.BaseVerID, v.VerID, v.Op, v.CreatedAt); err != nil {
		return err
	}
	if _, err := f.svc.PublishBatchTx(ctx, tx, v.BatID, v.CreatedAt); err != nil {
		return err
	}
	f.current[v.MemID] = v
	return nil
}

func (f *fixture) events(ctx context.Context, tx *store.Tx, events []Event) error {
	for _, e := range events {
		v, ok := f.current[e.MemID]
		if !ok {
			return fmt.Errorf("未知记忆 %q", e.MemID)
		}
		now := clock{}.Now()
		switch e.Action {
		case "inject":
			if err := store.Insert(ctx, tx, &store.Injection{SesID: f.spec.Ses, Kind: "private_memory",
				Key: v.MemID, Ref: v.VerID, Outcome: "included", At: now}); err != nil {
				return err
			}
		case "recall":
			if _, err := store.Update[store.Message](ctx, tx, map[string]any{"recalled_at": store.Ms(now)}, "msg_seq=?", v.BasisPos); err != nil {
				return err
			}
		case "update":
			if e.VerID == "" || e.Content == "" {
				return fmt.Errorf("更新 %s 需要版本和正文", v.MemID)
			}
			v.BaseVerID, v.VerID, v.Op, v.Content = v.VerID, e.VerID, "update", e.Content
			if err := f.publish(ctx, tx, v); err != nil {
				return err
			}
		case "allow", "revoke":
			msg, err := insertMessage(ctx, tx, v.SourceChat, v.Provider, "", e.Action)
			if err != nil {
				return err
			}
			scope := "all"
			if e.Target != "" {
				scope = "chat"
			}
			if err := store.Insert(ctx, tx, &store.Grant{GrantID: core.NewID("grt"), Action: e.Action,
				MemID: v.MemID, MemVerID: v.VerID, Provider: v.Provider, TargetScope: scope, TargetChat: e.Target,
				EvidenceSeq: msg.Seq, EvidenceChat: msg.Chat, CreatedAt: now,
				CoveredSources: []string{strconv.FormatInt(v.BasisPos, 10)}}); err != nil {
				return err
			}
		default:
			return fmt.Errorf("未知事件 %q", e.Action)
		}
	}
	return nil
}
