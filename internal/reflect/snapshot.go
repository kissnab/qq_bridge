package reflect

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

var zone = time.FixedZone("Asia/Shanghai", 8*3600)

type Snapshot struct {
	Plans []store.PlanVersion `json:"plans"`
	Attention []store.AttentionState `json:"attention"`
	// 冻结两段各自的可变资料上限，降级重试只可收紧。
	InputBytes int `json:"input_bytes"`
	Episodes []string `json:"episode_vers"`
	Memories []string `json:"memory_vers"`
	Notes []string `json:"note_vers"`
	Self string `json:"self_ver"`
	Diaries []string `json:"recent_diary_vers"`
	Public []string `json:"public_memory_vers"`
	Stats store.DailyStat `json:"daily_stats"`
}

func audience(r store.ReflectionRun) visibility.Audience {
	return visibility.Audience{Kind: "reflection", Cutoff: r.CutoffSeq, CutoffTime: r.CutoffAt, CutoffPublishedAt: store.Ms(r.CutoffAt)}
}

func inputBudget(scale string) int {
	if scale == "compact" {
		return 8000
	}
	return 48000
}

func (s *Service) prepare(ctx context.Context, r *store.ReflectionRun) (Snapshot, error) {
	var snap Snapshot
	if r.SnapshotFrozen {
		err := json.Unmarshal(r.InputSnapshot, &snap)
		snap.InputBytes = min(snap.InputBytes, inputBudget(r.Scale))
		return snap, err
	}
	err := s.DB.Write(ctx, func(tx *store.Tx) error {
		last, err := store.List[store.Message](ctx, tx, "msg_seq DESC", 1, "received_at<?", store.Ms(r.CutoffAt))
		if err != nil {
			return err
		}
		if len(last) > 0 {
			r.CutoffSeq = last[0].Seq
		}
		if _, err = store.Update[store.ReflectionRun](ctx, tx, map[string]any{"cutoff_seq": r.CutoffSeq}, "run_id=?", r.RunID); err != nil {
			return err
		}
		if r.TriggerKind == "manual" {
			return nil
		}
		idle, err := store.List[store.Session](ctx, tx, "", 0, `state='active' AND max(last_used_at,opened_at)<?
			AND NOT EXISTS (SELECT 1 FROM wakes w WHERE w.chat=sessions.chat AND w.state IN ('running','publish_pending'))`, store.Ms(r.CutoffAt))
		if err != nil {
			return err
		}
		for _, ses := range idle {
			if _, err = store.Update[store.Session](ctx, tx, map[string]any{"state": "closed", "closed_at": store.Ms(s.Clock.Now()), "close_reason": "reflection"}, "ses_id=?", ses.ID); err != nil {
				return err
			}
			if err = s.ScheduleSummary(ctx, tx, ses.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return snap, err
	}
	if r.TriggerKind != "manual" {
		if err := s.catchUp(ctx, r); err != nil {
			return snap, err
		}
	}
	err = s.DB.View(ctx, func(q store.Querier) error {
		var err error
		snap, err = freeze(ctx, q, *r, s.Memory.Checker())
		a := s.cfg().Autonomy
		if err == nil && a.Enabled && a.PlansEnabled {
			pubs, e := store.LatestPublishes(ctx, q, "plan", r.CutoffAt)
			if e != nil {
				return e
			}
			for _, p := range pubs {
				v, e := version[store.PlanVersion](ctx, q, p.VerID)
				if e != nil {
					return e
				}
				if v.State == "scheduled" {
					snap.Plans = append(snap.Plans, v)
				}
			}
		}
		if err == nil && a.Enabled && a.AttentionEnabled {
			snap.Attention, err = freezeAttention(ctx, q, r.CutoffAt, int64(a.CheckDefaultInterval.Duration/time.Minute), a.AttentionAllowChats)
		}
		return err
	})
	if err != nil {
		return snap, err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return snap, err
	}
	err = s.DB.Write(ctx, func(tx *store.Tx) error {
		n, err := store.Update[store.ReflectionRun](ctx, tx, map[string]any{"snapshot_frozen": true, "input_snapshot_json": string(raw)}, "run_id=? AND snapshot_frozen=0", r.RunID)
		if err == nil && n != 1 {
			return errors.New("复盘快照已前移")
		}
		return err
	})
	if err == nil {
		r.SnapshotFrozen, r.InputSnapshot = true, raw
	}
	return snap, err
}

// 当前投影可能已被截止后的发布覆盖。只保留截止前就已活跃且代次未变的群。
func freezeAttention(ctx context.Context, q store.Querier, cut time.Time, defaults int64, allow []string) ([]store.AttentionState, error) {
	rows, err := store.List[store.AttentionState](ctx, q, "chat", 0, `EXISTS (
		SELECT 1 FROM chats c WHERE c.chat = attention_state.chat AND c.chat_epoch = attention_state.chat_epoch
		AND c.status = 'active' AND c.type = 'group' AND c.status_at < ?)`, store.Ms(cut))
	if err != nil {
		return nil, err
	}
	pubs, err := store.LatestPublishes(ctx, q, "attention", cut)
	if err != nil {
		return nil, err
	}
	heads := make(map[string]string, len(pubs))
	for _, p := range pubs {
		heads[p.EntityID] = p.VerID
	}
	out := make([]store.AttentionState, 0, len(rows))
	for _, row := range rows {
		if len(allow) != 0 && !slices.Contains(allow, string(row.Chat)) {
			continue
		}
		st := store.AttentionState{Chat: row.Chat, ChatEpoch: row.ChatEpoch, VerID: heads[string(row.Chat)], IntervalMin: defaults}
		if st.VerID != "" {
			v, ok, err := store.Get[store.AttentionVersion](ctx, q, "ver_id = ? AND chat = ?", st.VerID, st.Chat)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errors.New("复盘注意力版本缺失")
			}
			if v.ChatEpoch == st.ChatEpoch {
				st.IntervalMin, st.Note = v.IntervalMin, v.Note
			}
		} else if row.VerID == "" && row.UpdatedAt.Before(cut) {
			st.IntervalMin = row.IntervalMin
		}
		out = append(out, st)
	}
	return out, nil
}

func freeze(ctx context.Context, q store.Querier, r store.ReflectionRun, checker ...*visibility.Checker) (Snapshot, error) {
	x := Snapshot{Episodes: []string{}, Memories: []string{}, Notes: []string{}, Diaries: []string{}, Public: []string{}}
	x.InputBytes = inputBudget(r.Scale)
	ep, err := store.List[store.Episode](ctx, q, "to_time,ep_id", 0, "deleted=0 AND reflected_day='' AND to_time<?", store.Ms(r.CutoffAt))
	if err != nil {
		return x, err
	}
	for _, e := range ep {
		x.Episodes = append(x.Episodes, e.VerID)
	}
	pubs, err := store.LatestPublishes(ctx, q, "memory", r.CutoffAt)
	if err != nil {
		return x, err
	}
	// 只补上次成功发布时未交付的后缀。与当前截止版本取交集，避免重放已被替换的正文。
	from := r.PrevCutoffAt
	pending := make(map[string]bool)
	if r.TriggerKind != "manual" {
		prev, err := store.List[store.ReflectionRun](ctx, q, "cutoff_at DESC", 1,
			"trigger_kind='daily' AND state='succeeded' AND cutoff_at<?", store.Ms(r.CutoffAt))
		if err != nil {
			return x, err
		}
		if len(prev) > 0 {
			last := prev[0]
			from = last.CutoffAt
			var old Snapshot
			if err := json.Unmarshal(last.InputSnapshot, &old); err != nil {
				return x, err
			}
			if last.MemoriesConsumed < 0 || last.MemoriesConsumed > len(old.Memories) {
				return x, errors.New("复盘记忆消费位置越界")
			}
			for _, id := range old.Memories[last.MemoriesConsumed:] {
				pending[id] = true
			}
		}
	}
	slices.SortFunc(pubs, func(a, b store.EntityPublish) int {
		if c := a.PublishedAt.Compare(b.PublishedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.PubSeq, b.PubSeq)
	})
	for _, p := range pubs {
		if pending[p.VerID] || !p.PublishedAt.Before(from) {
			x.Memories = append(x.Memories, p.VerID)
		}
		if p.Op == "delete" {
			continue
		}
		ok, err := publicVersion(ctx, q, p.VerID, r, checker...)
		if err != nil {
			return x, err
		}
		if ok {
			x.Public = append(x.Public, p.VerID)
		}
	}
	notes, err := store.LatestPublishes(ctx, q, "self_note", r.CutoffAt)
	if err != nil {
		return x, err
	}
	for _, p := range notes {
		_, ok, err := store.Get[store.SelfNoteVersion](ctx, q, "ver_id=? AND op!='delete' AND status='open'", p.VerID)
		if err != nil {
			return x, err
		}
		if ok {
			x.Notes = append(x.Notes, p.VerID)
		}
	}
	docs, err := store.LatestPublishes(ctx, q, "mind_doc", r.CutoffAt)
	if err != nil {
		return x, err
	}
	versions := map[string]string{}
	for _, p := range docs {
		versions[p.EntityID] = p.VerID
	}
	x.Self = versions["self"]
	for i := 1; i <= 3; i++ {
		key := "diary:" + r.PrevCutoffAt.In(zone).AddDate(0, 0, -i).Format(time.DateOnly)
		if v := versions[key]; v != "" {
			x.Diaries = append(x.Diaries, v)
		}
	}
	x.Stats, err = stats(ctx, q, r)
	return x, err
}

func publicVersion(ctx context.Context, q store.Querier, id string, r store.ReflectionRun, checker ...*visibility.Checker) (bool, error) {
	m, ok, err := store.Get[store.MemoryVersion](ctx, q, "ver_id=? AND op!='delete'", id)
	if err != nil || !ok {
		return false, err
	}
	links, err := store.List[store.SourceLink](ctx, q, "", 0, "owner_type='memory_ver' AND owner_id=?", id)
	if err != nil {
		return false, err
	}
	if len(checker) > 0 && checker[0].IsStrictPrivate(ctx, q, visibility.MemoryViewFromVersion(m)) {
		return false, nil
	}
	return visibility.GloballyVisible(ctx, q, visibility.MemoryViewFromVersion(m), links, audience(r))
}

func stats(ctx context.Context, q store.Querier, r store.ReflectionRun) (store.DailyStat, error) {
	d := store.DailyStat{Day: r.BusinessDay, GeneratedAt: r.CutoffAt}
	from, to := store.Ms(r.PrevCutoffAt), store.Ms(r.CutoffAt)
	counts := []struct{
		dst *int64
		count func(context.Context, store.Querier, string, ...any) (int64, error)
		where string
	}{
		{&d.MsgsReceived, store.Count[store.Message], "kind='chat' AND from_self=0 AND received_at>=? AND received_at<?"},
		{&d.MsgsSent, store.Count[store.Outbox], "state='sent' AND source='reply' AND sent_at>=? AND sent_at<?"},
		{&d.WakesSucceeded, store.Count[store.Wake], "state='succeeded' AND ended_at>=? AND ended_at<?"},
		{&d.WakesAbandoned, store.Count[store.Wake], "state='abandoned' AND ended_at>=? AND ended_at<?"},
		{&d.ImagesViewed, store.Count[store.Injection], "kind='tool_media' AND at>=? AND at<?"},
		{&d.AlertsOpened, store.Count[store.Alert], "first_at>=? AND first_at<?"},
		{&d.MemoriesCreated, store.Count[store.EntityPublish], "entity_type='memory' AND op='create' AND published_at>=? AND published_at<?"},
		{&d.MemoriesUpdated, store.Count[store.EntityPublish], "entity_type='memory' AND op='update' AND published_at>=? AND published_at<?"},
		{&d.MemoriesDeleted, store.Count[store.EntityPublish], "entity_type='memory' AND op='delete' AND published_at>=? AND published_at<?"},
		{&d.EpisodesCreated, store.Count[store.EntityPublish], "entity_type='episode' AND op='create' AND published_at>=? AND published_at<?"},
		{&d.SelfDocUpdated, store.Count[store.EntityPublish], "entity_type='mind_doc' AND entity_id='self' AND published_at>=? AND published_at<?"},
	}
	for _, c := range counts {
		n, err := c.count(ctx, q, c.where, from, to)
		if err != nil {
			return d, err
		}
		*c.dst = n
	}
	var err error
	d.InputTokens, d.OutputTokens, err = store.UsageTotals(ctx, q, r.PrevCutoffAt, r.CutoffAt)
	return d, err
}

const catchUpLimit = 8

func (s *Service) catchUp(ctx context.Context, r *store.ReflectionRun) error {
	pending, err := store.List[store.Session](ctx, s.DB, "last_used_at,ses_id", catchUpLimit, `state='closed' AND last_used_at<?
		AND (sessions.close_reason <> 'transient_chat_check' OR EXISTS (
			SELECT 1 FROM outbox o WHERE o.ses_id=sessions.ses_id AND o.source='reply' AND o.state='sent'))
		AND NOT EXISTS (SELECT 1 FROM episodes e WHERE e.ses_id=sessions.ses_id)
		AND NOT EXISTS (SELECT 1 FROM decisions d WHERE d.module='08' AND d.subject_id=sessions.ses_id AND d.reason_code IN ('EPISODE_TOO_SHORT','EPISODE_FAILED'))`, store.Ms(r.CutoffAt))
	if err != nil || len(pending) == 0 {
		return err
	}
	// 一次事务仅预排本批补偿，超时后无需逐会话写库。
	if err = s.DB.Write(ctx, func(tx *store.Tx) error {
		for _, ses := range pending {
			if err := s.ScheduleSummary(ctx, tx, ses.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	timed, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for _, ses := range pending {
		if timed.Err() != nil {
			break
		}
		if err := s.Scheduler.RunInline(timed, "summarize:"+ses.ID, s.SummaryHandler()); err != nil && timed.Err() == nil {
			return err
		}
	}
	return nil
}
