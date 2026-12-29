package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// AllowedCategories 是合法的记忆分类（07 §2.2）。
var AllowedCategories = map[string]bool{
	"fact":         true,
	"preference":   true,
	"event":        true,
	"impression":   true,
	"relationship": true,
	"habit":        true,
}

// EvidenceConfidenceCap 是各证据类型的置信度硬上限（07 §3.1）。
var EvidenceConfidenceCap = map[string]float64{
	"self_report": 0.90,
	"third_party": 0.65,
	"impression":  0.55,
	"event":       0.95,
	"playful":     0.50,
}

// SaveMemoryRequest 是 memory_save 的输入参数（07 §5.2）。
type SaveMemoryRequest struct {
	BatID           string
	TcID            string
	Audience        visibility.Audience
	Fence           WriteFence
	Op              string              // "create" | "update" | "delete"
	MemID           string              // update / delete 必填
	Tier            string
	TTLDays         int
	DisclosureLevel string
	MergeFrom       []store.MergedRef
	Category        string
	EvidenceKind    string
	Subjects        []string
	Title           string
	Content         string
	Tags            []string
	Confidence      float64
	SourceRefs      []string            // 如 "m1234" 或 "1234"
}

// SaveMemoryResult 是 memory_save 的返回结果。
type SaveMemoryResult struct {
	MemID string
	VerID string
	Op    string
}

// SaveMemory 校验权限与来源，在单写事务内通过 WriteFence 暂存记忆变更（07 §5.1、§5.2）。
func (s *Service) SaveMemory(ctx context.Context, req SaveMemoryRequest) (SaveMemoryResult, error) {
	op := strings.TrimSpace(req.Op)
	if op != "create" && op != "update" && op != "delete" {
		return SaveMemoryResult{}, errors.New("op 必须是 create、update 或 delete")
	}
	switch visibility.DisclosureLevel(req.DisclosureLevel) {
	case visibility.DisclosureDefault, visibility.DisclosureChatLocal, visibility.DisclosureStrictPrivate:
	default:
		return SaveMemoryResult{}, errors.New("disclosure_level 仅允许 chat_local 或 strict_private")
	}
	if req.Fence == nil {
		req.Fence = DefaultWriteFence(req.BatID)
	}
	if op != "delete" {
		if !AllowedCategories[req.Category] {
			return SaveMemoryResult{}, fmt.Errorf("缺少或不支持的 category：%q（必填，可选：fact|preference|event|impression|relationship|habit）", req.Category)
		}
		if _, ok := EvidenceConfidenceCap[req.EvidenceKind]; !ok {
			return SaveMemoryResult{}, fmt.Errorf("缺少或不支持的 evidence_kind：%q（必填，可选：self_report|third_party|impression|event|playful）", req.EvidenceKind)
		}
		req.Title = strings.TrimSpace(req.Title)
		req.Content = strings.TrimSpace(req.Content)
		if len([]rune(req.Title)) > 60 {
			return SaveMemoryResult{}, errors.New("title 不能超过 60 字")
		}
		if req.Content == "" || len([]rune(req.Content)) > 500 {
			return SaveMemoryResult{}, errors.New("content 必填且不能超过 500 字")
		}
	}
	if (op == "update" || op == "delete") && strings.TrimSpace(req.MemID) == "" {
		return SaveMemoryResult{}, errors.New("update/delete 必须提供 mem_id")
	}
	if len(req.MergeFrom) > 0 && req.Audience.Kind != "reflection" {
		return SaveMemoryResult{}, fmt.Errorf("%w: 仅复盘阶段允许 merge_from", ErrTargetForbidden)
	}

	var out SaveMemoryResult
	now := s.clock.Now()
	tier, expiresAt, err := resolveTier(req.Tier, req.TTLDays, now)
	if err != nil {
		return SaveMemoryResult{}, err
	}
	err = s.db.Write(ctx, func(tx *store.Tx) error {
		// 1. 事务内首行执行 WriteFence（MR-03）
		if err := req.Fence(ctx, tx, req.TcID); err != nil {
			return err
		}

		// 2. 解析并校验新传入的消息来源（每条必须存在、未撤回且对当前 Audience 可见）
		newLinks, maxMsgPos, firstSender, err := s.resolveMessageSourcesTx(ctx, tx, req.SourceRefs, req.Audience)
		if err != nil {
			return err
		}

		// 3. 若为 update / delete，校验目标记忆存在且当前场景有权修改（MR-03）
		var curView visibility.MemoryView
		var curLinks []store.SourceLink
		var baseVerID string
		if op == "update" || op == "delete" {
			mv, lks, headVer, ok, err := s.loadEffectiveMemoryTx(ctx, tx, req.BatID, req.MemID, req.Audience.CutoffPublishedAt)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: 目标记忆不存在或已删除", ErrTargetForbidden)
			}
			if !s.canModifyMemory(ctx, tx, mv, lks, req.Audience) {
				return fmt.Errorf("%w: 无权修改或删除该记忆", ErrTargetForbidden)
			}
			// 全视角输入可以包含任意私聊。保留原记忆及其授权，另建仅复盘可读的版本。
			if op == "update" && req.Audience.Kind == "reflection" && mv.Visibility != "reflection_only" {
				return fmt.Errorf("%w: 复盘不得改写聊天可见记忆", ErrTargetForbidden)
			}
			curView = mv
			if req.Tier == "" {
				tier, expiresAt = curView.Tier, curView.ExpiresAt
			}
			curLinks = lks
			baseVerID = headVer
		}

		// 4. 若有 merge_from（仅复盘），校验每个源的 ver_id 等于其当前版本并继承全部底层来源
		var mergedLinks []store.SourceLink
		var mergeBases []struct {
			memID string
			verID string
			view  visibility.MemoryView
		}
		maxMergedConf := 0.0
		if len(req.MergeFrom) > 0 {
			for _, mr := range req.MergeFrom {
				mv, lks, headVer, ok, err := s.loadEffectiveMemoryTx(ctx, tx, req.BatID, mr.MemID, req.Audience.CutoffPublishedAt)
				if err != nil {
					return err
				}
				if !ok || mv.VerID != mr.VerID {
					return &ConflictError{Items: []ConflictItem{{
						EntityType: "memory", EntityID: mr.MemID, Expected: mr.VerID, Actual: mv.VerID,
					}}}
				}
				if mv.Confidence > maxMergedConf {
					maxMergedConf = mv.Confidence
				}
				mergedLinks = append(mergedLinks, lks...)
				mergeBases = append(mergeBases, struct {
					memID string
					verID string
					view  visibility.MemoryView
				}{memID: mr.MemID, verID: headVer, view: mv})
			}
		}

		// 5. 汇总底层来源
		allLinks := mergeSourceLinks(curLinks, mergedLinks, newLinks)
		if op == "create" && len(allLinks) == 0 {
			return errors.New("create 必须提供至少一条有效的 source_refs")
		}

		// 6. 计算字段与置信度上限
		memID := req.MemID
		if op == "create" {
			memID = core.NewID("mem")
		}
		verID := core.NewID("ver")
		basisPos := maxMsgPos
		for _, lk := range allLinks {
			if lk.Position > basisPos {
				basisPos = lk.Position
			}
		}
		if op == "delete" {
			mv := store.MemoryVersion{
				VerID:              verID,
				MemID:              memID,
				BatID:              req.BatID,
				TcID:               req.TcID,
				BaseVerID:          baseVerID,
				Op:                 "delete",
				Category:           curView.Category,
				EvidenceKind:       curView.EvidenceKind,
				Provider:           curView.Provider,
				Subjects:           nonNilStrings(curView.Subjects),
				SourceChat:         curView.SourceChat,
				Visibility:         curView.Visibility,
				Tier:               curView.Tier,
				ExpiresAt:          curView.ExpiresAt,
				DisclosureLevel:    string(curView.DisclosureLevel),
				SharedContent:      curView.SharedContent,
				ApprovedByProvider: curView.ApprovedByProvider,
				Scope:              json.RawMessage(`[]`),
				BasisPos:           curView.BasisPos,
				Title:              curView.Title,
				Content:            curView.Content,
				Tags:               nonNilStrings(curView.Tags),
				Confidence:         curView.Confidence,
				MergedFrom:         []store.MergedRef{},
				CreatedAt:          now,
			}
			if err := store.Insert(ctx, tx, &mv); err != nil {
				return err
			}
			if err := StageEntityOp(ctx, tx, req.BatID, req.TcID, "memory", memID, baseVerID, verID, "delete", now); err != nil {
				return err
			}
			out = SaveMemoryResult{MemID: memID, VerID: verID, Op: "delete"}
			return nil
		}

		// 确定 provider / source_chat / visibility
		provider := curView.Provider
		sourceChat := curView.SourceChat
		vis := curView.Visibility
		if op == "create" {
			sourceChat = req.Audience.Chat
			if req.Audience.Kind == "reflection" && len(allLinks) > 0 {
				sourceChat = allLinks[0].SourceChat
			}
			if sourceChat == "" {
				sourceChat = "self"
			}
			if firstSender != "" {
				provider = firstSender
			} else if len(allLinks) > 0 && allLinks[0].Provider != "" {
				provider = allLinks[0].Provider
			} else {
				provider = "self"
			}
			vis = defaultVisibility(req.EvidenceKind, sourceChat)
		} else if vis == "" {
			vis = defaultVisibility(req.EvidenceKind, sourceChat)
		}
		// 派生合并记忆若有 private 来源，其顶层 visibility 不低于 private（底层逐源检查仍会兜底）
		for _, lk := range allLinks {
			if lk.Visibility == "private" && vis != "self_only" {
				vis = "private"
			}
		}

		if req.Audience.Kind == "reflection" {
			vis = "reflection_only"
		}

		// 置信度按 evidence_kind 硬上限截断；复盘合并不得提升置信度
		capConf := EvidenceConfidenceCap[req.EvidenceKind]
		conf := req.Confidence
		if conf <= 0 {
			conf = min(0.7, capConf)
		}
		if conf > capConf {
			conf = capConf
		}
		if len(req.MergeFrom) > 0 && maxMergedConf > 0 && conf > maxMergedConf {
			conf = maxMergedConf
		}

		// 脱敏文案和确认只适用于受审版本，新版本一律不继承；允许更新时直接收紧为 strict_private。
		level := req.DisclosureLevel
		if curView.DisclosureLevel == visibility.DisclosureStrictPrivate {
			level = string(visibility.DisclosureStrictPrivate)
		} else if curView.DisclosureLevel == visibility.DisclosureSharedOpen && level != string(visibility.DisclosureStrictPrivate) {
			level = ""
		}
		subjects := dedupSorted(req.Subjects)
		tags := dedupSorted(req.Tags)
		mergedRefs := req.MergeFrom
		if mergedRefs == nil {
			mergedRefs = []store.MergedRef{}
		}
		mv := store.MemoryVersion{
			VerID:           verID,
			MemID:           memID,
			BatID:           req.BatID,
			TcID:            req.TcID,
			BaseVerID:       baseVerID,
			Op:              op,
			Category:        req.Category,
			EvidenceKind:    req.EvidenceKind,
			Provider:        provider,
			Subjects:        subjects,
			SourceChat:      sourceChat,
			Visibility:      vis,
			Tier:            tier,
			ExpiresAt:       expiresAt,
			DisclosureLevel: level,
			Scope:           json.RawMessage(`[]`),
			BasisPos:        basisPos,
			Title:           req.Title,
			Content:         req.Content,
			Tags:            tags,
			Confidence:      conf,
			MergedFrom:      mergedRefs,
			CreatedAt:       now,
		}
		if err := store.Insert(ctx, tx, &mv); err != nil {
			return err
		}
		for _, lk := range allLinks {
			lk.OwnerType = "memory_ver"
			lk.OwnerID = verID
			if _, err := store.InsertIgnore(ctx, tx, &lk); err != nil {
				return err
			}
		}
		if err := StageEntityOp(ctx, tx, req.BatID, req.TcID, "memory", memID, baseVerID, verID, op, now); err != nil {
			return err
		}

		// 7. 复盘派生仅替代复盘专用源，聊天可见源保留原版本及检索入口。
		for _, mb := range mergeBases {
			if mb.memID == memID || mb.view.Visibility != "reflection_only" {
				continue
			}
			delVerID := core.NewID("ver")
			delMV := store.MemoryVersion{
				VerID:              delVerID,
				MemID:              mb.memID,
				BatID:              req.BatID,
				TcID:               req.TcID,
				BaseVerID:          mb.verID,
				Op:                 "delete",
				Category:           mb.view.Category,
				EvidenceKind:       mb.view.EvidenceKind,
				Provider:           mb.view.Provider,
				Subjects:           nonNilStrings(mb.view.Subjects),
				SourceChat:         mb.view.SourceChat,
				Visibility:         mb.view.Visibility,
				Tier:               mb.view.Tier,
				ExpiresAt:          mb.view.ExpiresAt,
				DisclosureLevel:    string(mb.view.DisclosureLevel),
				SharedContent:      mb.view.SharedContent,
				ApprovedByProvider: mb.view.ApprovedByProvider,
				Scope:              json.RawMessage(`[]`),
				BasisPos:           mb.view.BasisPos,
				Title:              mb.view.Title,
				Content:            mb.view.Content,
				Tags:               nonNilStrings(mb.view.Tags),
				Confidence:         mb.view.Confidence,
				MergedFrom:         []store.MergedRef{},
				RevokeReason:       "merged_into:"                   + memID,
				CreatedAt:          now,
			}
			if err := store.Insert(ctx, tx, &delMV); err != nil {
				return err
			}
			if err := StageEntityOp(ctx, tx, req.BatID, req.TcID, "memory", mb.memID, mb.verID, delVerID, "delete", now); err != nil {
				return err
			}
		}

		out = SaveMemoryResult{MemID: memID, VerID: verID, Op: op}
		return nil
	})
	return out, err
}

func (s *Service) resolveMessageSourcesTx(ctx context.Context, tx *store.Tx, refs []string, aud visibility.Audience) ([]store.SourceLink, int64, core.PersonKey, error) {
	if len(refs) == 0 {
		return nil, 0, "", nil
	}
	var links []store.SourceLink
	var maxPos int64
	var firstSender core.PersonKey
	for _, raw := range refs {
		if strings.Contains(raw, "..") {
			return nil, 0, "", fmt.Errorf("来源消息编号不能是区间 %q，必须提供单条消息编号（如 m1234）；可先用 history_search 查证", raw)
		}
		seq, err := parseMsgRef(raw)
		if err != nil {
			return nil, 0, "", fmt.Errorf("来源消息编号无效：%q（格式应为 m1234）", raw)
		}
		m, ok, err := store.Get[store.Message](ctx, tx, "msg_seq = ?", seq)
		if err != nil {
			return nil, 0, "", err
		}
		if !ok || m.Kind != core.KindChat || !m.RecalledAt.IsZero() {
			return nil, 0, "", fmt.Errorf("来源消息 m%d 不存在或已撤回", seq)
		}
		// 回放的判断点消息可作为来源。只有复盘的业务日窗口严格排除截止时刻。
		afterSeq := aud.HasMessageCutoff() && m.Seq > aud.Cutoff
		afterTime := aud.FrozenReflection() && store.Ms(m.ReceivedAt) >= aud.CutoffPublishedAt
		if afterSeq || afterTime {
			return nil, 0, "", fmt.Errorf("来源消息 m%d 超过截止位置", seq)
		}
		// 非复盘/自省场景下，来源消息必须属于当前会话
		if aud.Kind != "reflection" && aud.Kind != "self" && m.Chat != aud.Chat {
			return nil, 0, "", fmt.Errorf("%w: 来源消息 m%d 不属于当前会话", ErrTargetForbidden, seq)
		}
		if m.Seq > maxPos {
			maxPos = m.Seq
		}
		if firstSender == "" && m.Sender != "" {
			firstSender = m.Sender
		}
		vis := "group"
		if typ, _, err := core.ParseChat(m.Chat); err == nil && typ == core.ChatPrivate {
			vis = "private"
		}
		links = append(links, store.SourceLink{
			SourceType: "message",
			SourceRef:  strconv.FormatInt(m.Seq, 10),
			Provider:   m.Sender,
			SourceChat: m.Chat,
			Visibility: vis,
			Position:   m.Seq,
		})
	}
	return links, maxPos, firstSender, nil
}

func (s *Service) loadEffectiveMemoryTx(ctx context.Context, q store.Querier, batID, memID string, cutoff ...int64) (visibility.MemoryView, []store.SourceLink, string, bool, error) {
	// 1. 优先看本批次暂存
	if batID != "" {
		be, ok, err := store.Get[store.BatchEntity](ctx, q, "bat_id = ? AND entity_type = ? AND entity_id = ?", batID, "memory", memID)
		if err != nil {
			return visibility.MemoryView{}, nil, "", false, err
		}
		if ok {
			if be.Op == "delete" {
				return visibility.MemoryView{}, nil, be.BaseVerID, false, nil
			}
			mv, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id = ?", be.StagedVerID)
			if err != nil || !ok {
				return visibility.MemoryView{}, nil, be.BaseVerID, false, err
			}
			lks, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", mv.VerID)
			return visibility.MemoryViewFromVersion(mv), lks, be.BaseVerID, true, err
		}
	}
	// 复盘必须在截止版本上修改，截止后前移由发布冲突检查拦截。
	if len(cutoff) > 0 && cutoff[0] > 0 {
		pubs, err := store.List[store.EntityPublish](ctx, q, "published_at DESC, pub_seq DESC", 1,
			"entity_type='memory' AND entity_id=? AND published_at<?", memID, cutoff[0])
		if err != nil || len(pubs) == 0 || pubs[0].Op == "delete" {
			return visibility.MemoryView{}, nil, "", false, err
		}
		v, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id=?", pubs[0].VerID)
		if err != nil || !ok {
			return visibility.MemoryView{}, nil, "", false, err
		}
		links, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type='memory_ver' AND owner_id=?", v.VerID)
		return visibility.MemoryViewFromVersion(v), links, v.VerID, true, err
	}
	// 2. 查已发布当前快照
	m, ok, err := store.Get[store.Memory](ctx, q, "mem_id = ? AND deleted = 0", memID)
	if err != nil || !ok {
		return visibility.MemoryView{}, nil, "", false, err
	}
	lks, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type = ? AND owner_id = ?", "memory_ver", m.VerID)
	return visibility.MemoryViewFromPublished(m), lks, m.VerID, true, err
}

// canModifyMemory 判断当前 Audience 是否有权更新/删除目标记忆（MR-03）。
func (s *Service) canModifyMemory(ctx context.Context, q store.Querier, mv visibility.MemoryView, lks []store.SourceLink, aud visibility.Audience) bool {
	if aud.Kind == "reflection" || aud.Kind == "self" {
		return true
	}
	// 1. 目标记忆必须对当前 Audience 可见
	res, err := s.vis.Check(ctx, q, mv, lks, aud)
	if err != nil || !res.Allowed {
		return false
	}
	// 2. 普通聊天禁止修改其他会话的私密记忆（即使通过临时话题提起或授权看到，也不得在群里篡改私聊记忆）
	if mv.Visibility == "private" && mv.SourceChat != aud.Chat {
		return false
	}
	if mv.Visibility == "group" && mv.SourceChat != aud.Chat {
		return false
	}
	return true
}

func defaultVisibility(evidenceKind string, sourceChat core.ChatKey) string {
	if evidenceKind == "impression" {
		return "self_only"
	}
	typ, _, err := core.ParseChat(sourceChat)
	if err == nil && typ == core.ChatPrivate {
		return "private"
	}
	if err == nil && typ == core.ChatGroup {
		return "group"
	}
	return "self_only"
}

func parseMsgRef(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "m")
	s = strings.TrimPrefix(s, "msg:")
	seq, err := strconv.ParseInt(s, 10, 64)
	if err != nil || seq <= 0 {
		return 0, errors.New("invalid msg ref")
	}
	return seq, nil
}

func mergeSourceLinks(groups ...[]store.SourceLink) []store.SourceLink {
	seen := map[string]bool{}
	var out []store.SourceLink
	for _, g := range groups {
		for _, lk := range g {
			k := lk.SourceType + ":" + lk.SourceRef
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, lk)
		}
	}
	return out
}

func dedupSorted(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, x := range in {
		x = strings.TrimSpace(x)
		if x == "" || seen[x] {
			continue
		}
		seen[x] = true
		out = append(out, x)
	}
	sort.Strings(out)
	return out
}

// SaveNoteRequest 是 note_save 的输入参数（07 §5.2）。
type SaveNoteRequest struct {
	BatID      string
	TcID       string
	SourceChat core.ChatKey
	BasisPos   int64
	Content    string
	Fence      WriteFence
}

// SaveNoteResult 是 note_save 的返回结果。
type SaveNoteResult struct {
	NoteID string
	VerID  string
}

// SaveNote 通过 WriteFence 暂存她的想法便签到 self_note_versions（07 §5.2）。
func (s *Service) SaveNote(ctx context.Context, req SaveNoteRequest) (SaveNoteResult, error) {
	req.Content = strings.TrimSpace(req.Content)
	if req.Content == "" || len([]rune(req.Content)) > 400 {
		return SaveNoteResult{}, errors.New("content 必填且不能超过 400 字")
	}
	if req.Fence == nil {
		req.Fence = DefaultWriteFence(req.BatID)
	}
	now := s.clock.Now()
	noteID := core.NewID("note")
	verID := core.NewID("ver")
	err := s.db.Write(ctx, func(tx *store.Tx) error {
		if err := req.Fence(ctx, tx, req.TcID); err != nil {
			return err
		}
		nv := store.SelfNoteVersion{
			VerID:      verID,
			NoteID:     noteID,
			BatID:      req.BatID,
			TcID:       req.TcID,
			BaseVerID:  "",
			Op:         "create",
			SourceChat: req.SourceChat,
			BasisPos:   req.BasisPos,
			Content:    req.Content,
			Status:     "open",
			CreatedAt:  now,
		}
		if err := store.Insert(ctx, tx, &nv); err != nil {
			return err
		}
		return StageEntityOp(ctx, tx, req.BatID, req.TcID, "self_note", noteID, "", verID, "create", now)
	})
	if err != nil {
		return SaveNoteResult{}, err
	}
	return SaveNoteResult{NoteID: noteID, VerID: verID}, nil
}

// filterMatchesSubjects 判断记忆是否命中 subjects 过滤条件。
func filterMatchesSubjects(memSubjects []string, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		if slices.Contains(memSubjects, w) {
			return true
		}
	}
	return false
}
