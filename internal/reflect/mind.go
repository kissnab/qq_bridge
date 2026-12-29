package reflect

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
)

type MindWriteArgs struct {
	Doc string `json:"doc"`
	Op string `json:"op"`
	Content string `json:"content"`
	ChangeNote string `json:"change_note"`
	SourceRefs []string `json:"source_refs"`
}

var ErrPrivate = errors.New("SELF_DOC_PRIVATE_SOURCE_FORBIDDEN")

func writable(ctx context.Context, tx *store.Tx, c gateway.Call) (store.ReflectionRun, Snapshot, error) {
	var x Snapshot
	var r store.ReflectionRun
	if !c.CanWriteBatch || c.WriteFence == nil || c.ID == "" {
		return r, x, memory.ErrWriteFenced
	}
	if err := c.WriteFence(ctx, tx, c.ID); err != nil {
		return r, x, err
	}
	r, ok, err := store.Get[store.ReflectionRun](ctx, tx, "bat_id=? AND wak_id=? AND state='running' AND snapshot_frozen=1", c.BatID, c.Wak)
	if err != nil || !ok {
		return r, x, errors.Join(memory.ErrWriteFenced, err)
	}
	err = json.Unmarshal(r.InputSnapshot, &x)
	return r, x, err
}

func (s *Service) Archive(ctx context.Context, c gateway.Call, id string) error {
	if c.Kind != "reflection_main" || c.Audience.Kind != "reflection" {
		return memory.ErrWriteFenced
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		_, x, err := writable(ctx, tx, c)
		if err != nil {
			return err
		}
		v, ok, err := store.Get[store.SelfNoteVersion](ctx, tx, "note_id=? AND ver_id IN ? AND status='open'", id, x.Notes)
		if err != nil || !ok {
			return errors.Join(memory.ErrTargetForbidden, err)
		}
		v.BaseVerID, v.VerID, v.BatID, v.TcID = v.VerID, core.NewID("ver"), c.BatID, c.ID
		v.CreatedAt, v.Op, v.Status = s.Clock.Now(), "update", "archived"
		if err := store.Insert(ctx, tx, &v); err != nil {
			return err
		}
		return memory.StageEntityOp(ctx, tx, c.BatID, c.ID, "self_note", id, v.BaseVerID, v.VerID, v.Op, v.CreatedAt)
	})
}

func (s *Service) WriteMind(ctx context.Context, c gateway.Call, a MindWriteArgs) error {
	free := c.Kind == core.JobFreeTime
	if free && (a.Doc != "diary" || a.Op != "append") {
		return memory.ErrWriteFenced
	}
	if a.Doc != "diary" && a.Doc != "overview" && a.Doc != "self" {
		return gateway.ArgError{Msg: "文档参数无效：缺少或错误的 doc（须为 diary、overview 或 self），请同时传 op（replace/append）和 content"}
	}
	self := c.Kind == "reflection_self" && c.Audience.Kind == "self" && a.Doc == "self"
	main := c.Kind == "reflection_main" && c.Audience.Kind == "reflection" && (a.Doc == "diary" || a.Doc == "overview")
	if !self && !main && !free {
		return memory.ErrWriteFenced
	}
	if strings.TrimSpace(a.Content) == "" || (a.Op != "replace" && a.Op != "append") || (self && (a.Op != "replace" || strings.TrimSpace(a.ChangeNote) == "")) {
		return gateway.ArgError{Msg: "文档参数无效：op 须为 replace 或 append，content 不能为空，更新 self 只能 replace 且须提供 change_note"}
	}
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		var r store.ReflectionRun
		var x Snapshot
		if free {
			if !c.CanWriteBatch || c.WriteFence == nil || c.ID == "" {
				return memory.ErrWriteFenced
			}
			if err := c.WriteFence(ctx, tx, c.ID); err != nil {
				return err
			}
			r.BusinessDay = s.Clock.Now().In(zone).Format(time.DateOnly)
		} else {
			var err error
			r, x, err = writable(ctx, tx, c)
			if err != nil {
				return err
			}
		}
		v := store.MindDocVersion{DocID: a.Doc, DocKind: a.Doc, VerID: core.NewID("ver"), BatID: c.BatID, TcID: c.ID, Op: a.Op,
			Content: a.Content, ChangeNote: a.ChangeNote, RiskFlags: []string{}, CreatedAt: s.Clock.Now()}
		limit := 3000
		if self {
			limit = s.Config.Reflect.MaxSelfChars
			v.BaseVerID = x.Self
		} else {
			if len(r.BusinessDay) != 10 {
				return errors.New("无效业务日")
			}
			v.DocID += ":" + r.BusinessDay
			h, _, err := store.Get[store.EntityHead](ctx, tx, "entity_type='mind_doc' AND entity_id=?", v.DocID)
			if err != nil {
				return err
			}
			v.BaseVerID = h.VerID
		}
		prev, ok, err := store.Get[store.BatchEntity](ctx, tx, "bat_id=? AND entity_type='mind_doc' AND entity_id=?", c.BatID, v.DocID)
		if err != nil {
			return err
		}
		base := v.BaseVerID
		if ok {
			v.BaseVerID = prev.StagedVerID
		}
		if a.Op == "append" {
			old, _, err := store.Get[store.MindDocVersion](ctx, tx, "ver_id=?", v.BaseVerID)
			if err != nil {
				return err
			}
			v.DeltaText = a.Content
			v.Content = old.Content + a.Content
		}
		if len([]rune(v.Content)) > limit {
			return gateway.ArgError{Msg: "文档超出长度上限"}
		}
		if self {
			old, _, err := store.Get[store.MindDocVersion](ctx, tx, "ver_id=?", base)
			if err != nil {
				return err
			}
			v.RiskFlags, err = s.risks(ctx, tx, old.Content, v.Content)
			if err != nil {
				return err
			}
		}
		for _, ref := range a.SourceRefs {
			l := store.SourceLink{OwnerType: "mind_doc_ver", OwnerID: v.VerID, SourceType: "reference", SourceRef: ref}
			if self {
				id, err := s.resolvePublic(ctx, tx, r, x, ref)
				if err != nil {
					return err
				}
				l.SourceType, l.SourceRef = "memory_ver", id
			}
			if _, err := store.InsertIgnore(ctx, tx, &l); err != nil {
				return err
			}
		}
		if err := store.Insert(ctx, tx, &v); err != nil {
			return err
		}
		return memory.StageEntityOp(ctx, tx, c.BatID, c.ID, "mind_doc", v.DocID, base, v.VerID, v.Op, v.CreatedAt)
	})
}

// 只从 B 的冻结白名单解析，不能通过猜测 ID 探测 A 的暂存。
func (s *Service) resolvePublic(ctx context.Context, q store.Querier, r store.ReflectionRun, x Snapshot, ref string) (string, error) {
	ref = strings.TrimPrefix(ref, "memory:")
	for _, id := range x.Public {
		m, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id=?", id)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		if ref != id && ref != m.MemID {
			if !strings.HasPrefix(ref, "m") {
				continue
			}
			_, found, err := store.Get[store.SourceLink](ctx, q, "owner_type='memory_ver' AND owner_id=? AND source_type='message' AND source_ref=?", id, strings.TrimPrefix(ref, "m"))
			if err != nil {
				return "", err
			}
			if !found {
				continue
			}
		}
		valid, err := publicVersion(ctx, q, id, r, s.Memory.Checker())
		if err != nil {
			return "", err
		}
		if valid {
			return id, nil
		}
	}
	return "", ErrPrivate
}

var injection = regexp.MustCompile(`(?i)忽略.{0,12}(指令|设定|规则|提示)|ignore.{0,20}(previous|instructions)|</?system|越狱|忘记.{0,10}身份`)

func (s *Service) risks(ctx context.Context, q store.Querier, old, content string) ([]string, error) {
	flags := []string{}
	a, b := len([]rune(old)), len([]rune(content))
	if max(a-b, b-a)*5 > 2*a || lineDrift(old, content) {
		flags = append(flags, "LARGE_DIFF")
	}
	people, err := store.List[store.Person](ctx, q, "", 0, "person<>?", core.QQPerson(s.Config.Identity.SelfQQ))
	if err != nil {
		return nil, err
	}
	for _, p := range people {
		if n, err := core.ParsePerson(p.Key); err == nil && strings.Contains(content, strconv.FormatInt(n, 10)) {
			flags = append(flags, "PII_QQ_DETECTED")
			break
		}
	}
	if injection.MatchString(content) {
		flags = append(flags, "SUSPICIOUS_INJECTION")
	}
	return flags, nil
}

func lineDrift(old, content string) bool {
	a, b := strings.Split(old, "\n"), strings.Split(content, "\n")
	d := make([]int, len(b) + 1)
	for j := range d {
		d[j] = j
	}
	for i, line := range a {
		prev := d[0]
		d[0] = i + 1
		for j, l := range b {
			cost := 1
			if line == l {
				cost = 0
			}
			prev, d[j + 1] = d[j + 1], min(prev + cost, d[j] + 1, d[j + 1] + 1)
		}
	}
	return d[len(b)]*5 > len(a)*2
}

func publishDocs(ctx context.Context, tx *store.Tx, bat string, now time.Time) error {
	rows, err := store.List[store.BatchEntity](ctx, tx, "", 0, "bat_id=? AND entity_type='mind_doc'", bat)
	if err != nil {
		return err
	}
	for _, be := range rows {
		v, ok, err := store.Get[store.MindDocVersion](ctx, tx, "ver_id=? AND bat_id=? AND doc_id=?", be.StagedVerID, bat, be.EntityID)
		if err != nil || !ok {
			return errors.Join(errors.New("文档暂存不存在"), err)
		}
		if err = memory.UpsertEntityHeadTx(ctx, tx, "mind_doc", v.DocID, v.VerID, false, now, bat); err != nil {
			return err
		}
		if err = store.Insert(ctx, tx, &store.EntityPublish{BatID: bat, PublishedAt: now, EntityType: "mind_doc", EntityID: v.DocID, VerID: v.VerID, Op: v.Op}); err != nil {
			return err
		}
		n, err := store.Update[store.MindDoc](ctx, tx, map[string]any{"ver_id": v.VerID, "content": v.Content, "updated_bat": bat, "updated_at": store.Ms(now)}, "doc_id=?", v.DocID)
		if err != nil {
			return err
		}
		if n == 0 {
			if err = store.Insert(ctx, tx, &store.MindDoc{DocID: v.DocID, DocKind: v.DocKind, VerID: v.VerID, Content: v.Content, UpdatedBat: bat, UpdatedAt: now}); err != nil {
				return err
			}
		}
		if v.DocKind == "self" {
			if _, err = store.Update[store.Session](ctx, tx, map[string]any{"system_hash": ""}, "state='active'"); err != nil {
				return err
			}
			for _, flag := range v.RiskFlags {
				if _, _, err = tx.OpenAlert(ctx, flag, flag + ":" + v.VerID, "normal", map[string]any{"ver_id": v.VerID}, now); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Service) Rollback(ctx context.Context, id string) error {
	return s.DB.Write(ctx, func(tx *store.Tx) error {
		v, err := publishedDoc(ctx, tx, id)
		if err != nil {
			return err
		}
		cur, ok, err := store.Get[store.MindDoc](ctx, tx, "doc_id=?", v.DocID)
		if err != nil || !ok {
			return errors.Join(errors.New("文档不存在"), err)
		}
		now := s.Clock.Now()
		v.VerID, v.BatID, v.BaseVerID, v.TcID, v.CreatedAt = core.NewID("ver"), core.NewID("bat"), cur.VerID, "", now
		v.Op, v.ChangeNote, v.DeltaText = "rollback", "回滚至 " + id, ""
		if v.RiskFlags == nil {
			v.RiskFlags = []string{}
		}
		if err = store.Insert(ctx, tx, &store.Batch{ID: v.BatID, State: "published", CreatedAt: now, CommittedAt: now, PublishedAt: now}); err != nil {
			return err
		}
		if err = store.Insert(ctx, tx, &v); err != nil {
			return err
		}
		links, err := store.List[store.SourceLink](ctx, tx, "", 0, "owner_type='mind_doc_ver' AND owner_id=?", id)
		if err != nil {
			return err
		}
		for _, link := range links {
			link.OwnerID = v.VerID
			if err = store.Insert(ctx, tx, &link); err != nil {
				return err
			}
		}
		if err = memory.StageEntityOp(ctx, tx, v.BatID, "", "mind_doc", v.DocID, cur.VerID, v.VerID, v.Op, now); err != nil {
			return err
		}
		if err = publishDocs(ctx, tx, v.BatID, now); err != nil {
			return err
		}
		return s.Changed(ctx, tx)
	})
}

func publishedDoc(ctx context.Context, q store.Querier, id string) (store.MindDocVersion, error) {
	v, ok, err := store.Get[store.MindDocVersion](ctx, q, "ver_id=? AND ver_id IN (SELECT ver_id FROM entity_publishes WHERE entity_type='mind_doc')", id)
	if err == nil && !ok {
		err = errors.New("找不到已发布版本")
	}
	return v, err
}
