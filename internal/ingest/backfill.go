package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/kissnab/claude_bridge/internal/channel/onebot"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// BackfillAll 对每个 active 的会话补齐一次（01 §6.1：每次进入 online）。按会话依次进行，不挡住实时事件。
func (p *Processor) BackfillAll(ctx context.Context) {
	chats, err := p.d.DB.ListChats(ctx, store.ChatActive)
	if err != nil {
		p.d.Log.Error("列出会话失败", "err", err)
		return
	}
	for _, c := range chats {
		if ctx.Err() != nil {
			return
		}
		p.Backfill(ctx, c.Key)
	}
}

// RunResync 定期检查写库失败后需要单独补齐的会话（01 §6.1）。
func (p *Processor) RunResync(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			due, err := p.d.DB.DueResyncs(ctx, p.d.Clock.Now())
			if err != nil {
				continue
			}
			for _, k := range due {
				p.decideNow(ctx, "chat", string(k), "resync", "BACKFILL_RESYNC", nil)
				p.Backfill(ctx, k)
			}
		}
	}
}

type histMsg struct {
	ev   onebot.Event
	id   int64
	time int64 // 平台时间，毫秒
}

// Backfill 补齐一个会话（01 §6.2）。
func (p *Processor) Backfill(ctx context.Context, k core.ChatKey) {
	p.syncMu.Lock()
	if p.syncing[k] {
		p.syncMu.Unlock()
		return
	}
	p.syncing[k] = true
	p.syncMu.Unlock()
	defer func() { p.syncMu.Lock(); delete(p.syncing, k); p.syncMu.Unlock() }()

	typ, id, err := core.ParseChat(k)
	if err != nil {
		return
	}
	var (
		epoch    int64
		verified time.Time
	)
	err = p.d.DB.Write(ctx, func(tx *store.Tx) error {
		c, ok, err := tx.GetChat(ctx, k)
		if err != nil || !ok {
			return errors.New("会话不存在")
		}
		if c.Status != store.ChatActive {
			return errors.New("会话不是 active")
		}
		epoch = c.Epoch
		s, ok, err := tx.GetSync(ctx, k)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("没有补齐进度")
		}
		verified = s.VerifiedTime
		return nil
	})
	if err != nil {
		return
	}

	cfg := p.d.Config.Backfill
	now := p.d.Clock.Now()
	minTime := now.Add(-cfg.MaxAge.Duration).UnixMilli()
	vms := core.Millis(verified)

	action, idKey := "get_friend_msg_history", "user_id"
	if typ == core.ChatGroup {
		action, idKey = "get_group_msg_history", "group_id"
	}
	seen := map[int64]bool{}
	var collected []histMsg // 从新到旧
	var cursor int64        // 0 表示从最新开始（第 1 步：固定上界）
	passed := 0             // 翻过已核对位置之后又取到的条数
	reachedEnd := false
	hitLimit := false
	for {
		resp, err := p.d.Channel.Do(ctx, action, map[string]any{idKey: id, "message_seq": cursor, "count": cfg.Page})
		if err != nil || !resp.OK() {
			p.backfillFailed(ctx, k, err, resp)
			return
		}
		var d struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if json.Unmarshal(resp.Data, &d) != nil {
			p.backfillFailed(ctx, k, errors.New("无法解析历史记录"), resp)
			return
		}
		added := 0
		for i := len(d.Messages) - 1; i >= 0; i-- { // 从新到旧
			e, err := onebot.DecodeEvent(d.Messages[i])
			if err != nil {
				continue
			}
			mid, _ := e.MessageID.Int64()
			if seen[mid] {
				continue
			}
			seen[mid] = true
			added++
			hm := histMsg{ev: e, id: mid, time: e.Time * 1000}
			collected = append(collected, hm)
			if hm.time < vms {
				passed++
			}
		}
		if added == 0 {
			reachedEnd = true
			break
		}
		oldest := collected[len(collected)-1]
		if passed >= cfg.Overlap && oldest.time < vms {
			break
		}
		if len(collected) >= cfg.MaxMessages || oldest.time < minTime {
			hitLimit = true
			break
		}
		cursor = oldest.id
	}
	if len(collected) > cfg.MaxMessages {
		collected = collected[:cfg.MaxMessages]
	}
	if len(collected) == 0 {
		p.backfillDone(ctx, k, epoch, verified, "", false, time.Time{})
		return
	}
	upper := collected[0]
	// 第 3 步：按平台时间从早到晚写入，每条复查准入（准入区间和代次）
	for i := len(collected) - 1; i >= 0; i-- {
		h := collected[i]
		if h.ev.PostType == "" {
			h.ev.PostType = "message"
		}
		if err := p.handleMessage(ctx, h.ev, "backfill", epoch, true); err != nil {
			if errors.Is(err, errStale) {
				p.decideNow(ctx, "chat", string(k), "stale", "BACKFILL_STALE_EPOCH", nil)
				return
			}
			p.backfillFailed(ctx, k, err, onebot.Response{})
			return
		}
	}
	oldest := collected[len(collected)-1]
	incomplete := hitLimit && !reachedEnd && oldest.time >= vms
	p.backfillDone(ctx, k, epoch, time.UnixMilli(upper.time), strconv.FormatInt(upper.id, 10), incomplete, time.UnixMilli(oldest.time))
}

func (p *Processor) backfillDone(ctx context.Context, k core.ChatKey, epoch int64, upper time.Time, upperID string, incomplete bool, oldest time.Time) {
	now := p.d.Clock.Now()
	err := p.d.DB.Write(ctx, func(tx *store.Tx) error {
		c, ok, err := tx.GetChat(ctx, k)
		if err != nil || !ok {
			return err
		}
		if c.Epoch != epoch {
			return errStale
		}
		s, _, err := tx.GetSync(ctx, k)
		if err != nil {
			return err
		}
		reason := core.ReasonCode("BACKFILL_DONE")
		if incomplete {
			reason = "BACKFILL_INCOMPLETE"
			if err := tx.InsertGap(ctx, k, s.VerifiedTime, oldest, reason, now); err != nil {
				return err
			}
		}
		if upper.IsZero() {
			upper = s.VerifiedTime
		}
		if err := tx.AdvanceSync(ctx, k, upper, upperID, string(reason), now); err != nil {
			return err
		}
		return p.decide(ctx, tx, "chat", string(k), "backfill", reason, nil)
	})
	if errors.Is(err, errStale) {
		p.decideNow(ctx, "chat", string(k), "stale", "BACKFILL_STALE_EPOCH", nil)
		return
	}
	if err != nil {
		p.d.Log.Error("记录补齐结果失败", "chat", k, "err", err)
	}
}

// backfillFailed：已核对位置不动（01 §6.2 第 6 步）。
func (p *Processor) backfillFailed(ctx context.Context, k core.ChatKey, cause error, resp onebot.Response) {
	now := p.d.Clock.Now()
	detail := map[string]any{"retcode": resp.Retcode}
	if cause != nil {
		detail["error"] = cause.Error()
	}
	_ = p.d.DB.Write(ctx, func(tx *store.Tx) error {
		if err := tx.MarkSyncResult(ctx, k, "BACKFILL_FAILED", now); err != nil {
			return err
		}
		return p.decide(ctx, tx, "chat", string(k), "failed", "BACKFILL_FAILED", detail)
	})
}
