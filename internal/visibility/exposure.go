package visibility

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// ExposureLog 在交付事务内登记。任一来源缺失后，同一会话不能重新变为完整。
type ExposureLog struct {
	Ctx        context.Context
	Tx         *store.Tx
	Ses, Att   string
	At         time.Time
	Incomplete bool
	seen       map[int64]bool
}

func ExposureKey(kind, ses, att string) string {
	if kind == "reflection_main" || kind == "free_time" {
		return "att:" + att
	}
	return ses
}

func (l *ExposureLog) BeginAttempt() error {
	l.Ses = "att:" + l.Att
	_, err := store.InsertIgnore(l.Ctx, l.Tx, &store.AttemptExposure{AttID: l.Att, ExposureComplete: true, UpdatedAt: l.At})
	return err
}

func (l *ExposureLog) Finish() error {
	if !l.Incomplete {
		return nil
	}
	if l.Ses == "att:"+l.Att {
		_, err := store.Update[store.AttemptExposure](l.Ctx, l.Tx, map[string]any{"exposure_complete": false, "updated_at": store.Ms(l.At)}, "att_id=?", l.Att)
		return err
	}
	_, err := store.Update[store.Session](l.Ctx, l.Tx, map[string]any{"exposure_complete": false}, "ses_id=?", l.Ses)
	return err
}

func (l *ExposureLog) insert(e store.SessionExposure) {
	e.SesID, e.AttID, e.CreatedAt = l.Ses, l.Att, l.At
	if _, err := store.InsertIgnore(l.Ctx, l.Tx, &e); err != nil {
		l.Incomplete = true
	}
}

func (l *ExposureLog) Add(kind, ref, ver string) {
	ctx, tx := l.Ctx, l.Tx
	e := store.SessionExposure{SourceType: kind, SourceRef: ref, SourceVer: ver}
	switch kind {
	case "message", "image", "media":
		m, ok, err := store.Get[store.Message](ctx, tx, "msg_seq=?", strings.TrimPrefix(ref, "m"))
		if !ok || err != nil {
			l.Incomplete = true
			return
		}
		if kind == "message" && m.ReplyToSeq > 0 && !l.seen[m.Seq] {
			// 引用摘录可能已内联在本条消息中，即使没有独立的 quoted 项。
			if l.seen == nil {
				l.seen = make(map[int64]bool)
			}
			l.seen[m.Seq] = true
			if m.ReplyToSeq < m.Seq {
				l.Add("message", strconv.FormatInt(m.ReplyToSeq, 10), "")
			} else {
				l.Incomplete = true
			}
		}
		e.SourceRef = strconv.FormatInt(m.Seq, 10)
		e.SourceVer = strconv.Itoa(m.ContentVer)
		if ver != "" && ver != e.SourceVer && ver != "m"+e.SourceRef+"@"+e.SourceVer {
			l.Incomplete = true
		}
		typ, _, err := core.ParseChat(m.Chat)
		if err != nil {
			l.Incomplete = true
		}
		e.SourceChat, e.Visibility, e.Provider = m.Chat, string(typ), string(m.Sender)
	case "memory":
		v, ok, err := store.Get[store.MemoryVersion](ctx, tx, "ver_id=?", ver)
		if !ok || err != nil || ref != "" && ref != v.MemID {
			l.Incomplete = true
			return
		}
		e.SourceRef, e.SourceChat, e.Visibility, e.Provider = v.MemID, v.SourceChat, v.Visibility, string(v.Provider)
	case "episode":
		v, ok, err := store.Get[store.EpisodeVersion](ctx, tx, "ver_id=?", ver)
		if !ok || err != nil || ref != "" && ref != v.EpID {
			l.Incomplete = true
			return
		}
		e.SourceRef, e.SourceChat = v.EpID, v.Chat
	case "mind_doc":
		v, ok, err := store.Get[store.MindDocVersion](ctx, tx, "ver_id=?", ver)
		if !ok || err != nil || ref != "" && ref != v.DocID {
			l.Incomplete = true
			return
		}
		e.SourceRef = v.DocID
	case "note":
		v, ok, err := store.Get[store.SelfNoteVersion](ctx, tx, "ver_id=?", ver)
		if !ok || err != nil || ref != "" && ref != v.NoteID {
			l.Incomplete = true
			return
		}
		e.SourceRef = v.NoteID
	case "attention":
		e.SourceChat = core.ChatKey(ref)
		e.Visibility = "internal"
		if _, ok, err := store.Get[store.AttentionVersion](ctx, tx, "chat=? AND ver_id=?", ref, ver); err != nil || !ok || ver == "" {
			l.Incomplete = true
		}
	case "relation":
		if _, ok, err := store.Get[store.RelationSnapshot](ctx, tx, "snap_id=?", ver); !ok || err != nil {
			l.Incomplete = true
			return
		}
	case "digest":
		d, ok, err := store.Get[store.ChatDigest](ctx, tx, "dig_id=?", ver)
		var pairs [][2]int64
		if !ok || err != nil || json.Unmarshal(d.Sources, &pairs) != nil || len(pairs) == 0 {
			l.Incomplete = true
			return
		}
		for _, p := range pairs {
			l.Add("message", strconv.FormatInt(p[0], 10), strconv.FormatInt(p[1], 10))
		}
		return
	case "plan":
		v, ok, err := store.Get[store.PlanVersion](ctx, tx, "plan_id=? AND ver_id=?", ref, ver)
		if err != nil || !ok || !v.ExposureComplete {
			l.Incomplete = true
		}
		rows, err := store.List[store.PlanContactItem](ctx, tx, "", 0, "plan_id=? AND ver_id=?", ref, ver)
		if err != nil || len(rows) == 0 {
			l.Incomplete = true
		}
		for _, r := range rows {
			l.insert(store.SessionExposure{SourceType: r.SourceType, SourceRef: r.SourceRef, SourceVer: r.SourceVer,
				SourceChat: r.SourceChat, Visibility: r.Visibility, Provider: r.Provider})
		}
		return
	default:
		l.Incomplete = true
		return
	}
	l.insert(e)
}

func PlanVisible(ctx context.Context, q store.Querier, id, ver string, complete bool, chat core.ChatKey) bool {
	if !complete {
		return false
	}
	typ, _, err := core.ParseChat(chat)
	if err != nil {
		return false
	}
	a := Audience{Chat: chat, Kind: string(typ)}
	items, err := store.List[store.PlanContactItem](ctx, q, "", 0, "plan_id=? AND ver_id=?", id, ver)
	if err != nil || len(items) == 0 {
		return false
	}
	c := NewChecker(DefaultConfig(), nil)
	for _, i := range items {
		switch i.SourceType {
		case "message", "image", "media":
			if !c.visibleMessage(ctx, q, a, i.SourceRef, i.SourceVer) {
				return false
			}
		case "episode":
			if _, ok, err := store.Get[store.Episode](ctx, q, "ep_id=? AND ver_id=? AND deleted=0", i.SourceRef, i.SourceVer); err != nil || !ok {
				return false
			}
			v, ok, err := store.Get[store.EpisodeVersion](ctx, q, "ep_id=? AND ver_id=?", i.SourceRef, i.SourceVer)
			if err != nil || !ok || v.Op == "delete" {
				return false
			}
			links, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type='episode_ver' AND owner_id=?", v.VerID)
			if err != nil || len(links) == 0 {
				return false
			}
			for _, lk := range links {
				if lk.SourceType != "message" || !c.visibleMessage(ctx, q, a, lk.SourceRef, "") {
					return false
				}
			}
		case "memory":
			v, ok, err := store.Get[store.MemoryVersion](ctx, q, "mem_id=? AND ver_id=?", i.SourceRef, i.SourceVer)
			if err != nil || !ok || v.Op == "delete" {
				return false
			}
			h, ok, err := store.Get[store.EntityHead](ctx, q, "entity_type='memory' AND entity_id=?", v.MemID)
			if err != nil || !ok || h.Deleted || h.VerID != v.VerID {
				return false
			}
			links, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type='memory_ver' AND owner_id=?", v.VerID)
			if err != nil || len(links) == 0 {
				return false
			}
			for _, lk := range links {
				if lk.SourceType != "message" && lk.SourceType != "memory_ver" {
					return false
				}
			}
			r, err := c.Check(ctx, q, MemoryViewFromVersion(v), links, a)
			if err != nil || !r.Allowed {
				return false
			}
		case "mind_doc":
			if i.SourceRef != "self" {
				return false
			}
			if _, ok, err := store.Get[store.MindDocVersion](ctx, q, "doc_id='self' AND ver_id=?", i.SourceVer); err != nil || !ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (c *Checker) visibleMessage(ctx context.Context, q store.Querier, a Audience, ref, ver string) bool {
	m, ok, err := store.Get[store.Message](ctx, q, "msg_seq=?", strings.TrimPrefix(ref, "m"))
	if err != nil || !ok || !m.RecalledAt.IsZero() || m.Chat != a.Chat || ver != "" && ver != strconv.Itoa(m.ContentVer) {
		return false
	}
	provider := m.Sender
	if m.FromSelf && a.Kind == "private" {
		_, qq, _ := core.ParseChat(a.Chat)
		provider = core.QQPerson(qq)
	}
	r, err := c.checkSingleSource(ctx, q, MemoryView{}, ref, a.Kind, provider, m.Chat, a)
	return err == nil && r.Allowed
}
