package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/config"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/ctxbuild"
	"github.com/kissnab/claude_bridge/internal/gateway"
	"github.com/kissnab/claude_bridge/internal/media"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// outcome 是一次尝试的结果，决定唤醒接下来怎么走（03 §8）。
type outcome int

const (
	outSucceeded outcome = iota
	outRetry             // 计入次数，退避后再试
	outRetryNow          // 计入次数，立即再试（session_lost）
	outDefer             // 不计次数，延期
	outAbandon           // 计入次数，不再试
)

// execute 执行一次唤醒：同一个范围上的若干次尝试（03 §5）。
func (o *Orchestrator) execute(ctx context.Context, w store.Wake, firstAtt string, firstSnap RuntimeSnapshot) {
	k := Kinds[w.Kind]
	max := k.MaxAttempts
	if max == 0 {
		max = o.d.Config.MaxAttempts
	}
	counted := w.AttemptsCounted
	for seq := 1; ; seq++ {
		attID := firstAtt
		snap := firstSnap
		if seq > 1 {
			attID = core.NewID("att") // 探测唤醒自己的重试也要重新取得租约（03 §4.3 第 6 步）
			snap = o.rt.Snapshot()
		}
		var g string
		if seq > 1 || snap.release == nil {
			err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
				snap, g = o.gate(ctx, tx, w, attID)
				if g == "" {
					snap.release = snap.retain(snap.Provider, ResolveDigestTarget(snap, snap.Config(), snap.Provider).Provider)
				}
				return nil
			})
			if err != nil {
				g = "WAKE_BRAIN_DOWN"
			}
		}
		if ctx.Err() != nil || g != "" {
			o.brain.endProbe(ctx, snap.Provider, attID, probeNone, snap)
			if snap.release != nil {
				snap.release()
			}
			if ctx.Err() != nil {
				o.requeue(context.WithoutCancel(ctx), w, "WAKE_SHUTDOWN", counted)
			} else {
				o.deferWake(ctx, w, g, counted, time.Time{})
			}
			return
		}
		out, class, delay := func() (outcome, string, time.Duration) {
			defer snap.release()
			out, class, delay := o.attempt(ctx, w, seq, attID, snap)
			o.brain.endProbe(ctx, snap.Provider, attID, probeResult(out, class), snap)
			return out, class, delay
		}()
		switch out {
		case outSucceeded:
			return
		case outDefer:
			if errors.Is(ctx.Err(), context.Canceled) {
				o.requeue(context.WithoutCancel(ctx), w, "WAKE_SHUTDOWN", counted)
				return
			}
			reason := "WAKE_DEFERRED:" + class
			switch class {
			case "CHECK_NO_NEW_MSG", "CHECK_EPOCH_STALE", "WAKE_DEFERRED", "WAKE_PRO_BRAKE", usage.ErrPriorityReserved.Error():
				reason = class
			}
			o.deferWake(ctx, w, reason, counted, o.d.Clock.Now().Add(delay))
			return
		}
		counted++
		if out == outAbandon || counted >= max {
			o.abandon(ctx, w, class, counted)
			return
		}
		_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
			_, err := store.Update[store.Wake](ctx, tx, map[string]any{"attempts_counted": counted}, "wak_id = ?", w.ID)
			if err != nil {
				return err
			}
			return o.decide(ctx, tx, "wake", w.ID, "retry", "WAKE_RETRY", map[string]any{"class": class})
		})
		if out == outRetry && delay > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(delay): // 退避期间唤醒仍是 running，占着槽位（03 §8）
			}
		}
	}
}

// classOutcome 是 03 §8 的表。
func (o *Orchestrator) classOutcome(c brain.ErrorClass) (outcome, string, time.Duration, time.Time) {
	switch c {
	case brain.ErrConfig, "model_error", brain.ErrSpawnFailed:
		return outDefer, BrainConfigError, 0, time.Time{}
	case brain.ErrDeliveryRecordFailed:
		return outDefer, "", o.d.Config.DeliveryRetry, time.Time{}
	case brain.ErrGated: // 03 §5.1：不计次数，回到 deferred
		return outDefer, "", 0, time.Time{}
	case brain.ErrMCPUnavailable:
		return outDefer, BrainGatewayDown, 0, time.Time{}
	case brain.ErrProxyUnavailable:
		return outDefer, BrainProxyDown, 0, time.Time{}
	case brain.ErrAuth:
		return outDefer, BrainAuthFailed, 0, time.Time{}
	case brain.ErrRateLimited:
		return outDefer, BrainLimited, 0, time.Time{}
	case brain.ErrSessionLost:
		return outRetryNow, "", 0, time.Time{}
	case brain.ErrContentBlocked:
		return outAbandon, "", 0, time.Time{}
	case brain.ErrServer:
		return outRetry, "", o.d.Config.BackoffServer, time.Time{}
	case brain.ErrOutputCap, brain.ErrTimeout, brain.ErrCrash:
		return outRetry, "", o.d.Config.BackoffDefault, time.Time{}
	}
	return outAbandon, "", 0, time.Time{} // invalid_output、max_turns、over_budget
}

// chooseSession 选择恢复还是新建（03 §6.2）。返回会话和关闭原因（新建时）。
func (o *Orchestrator) chooseSession(ctx context.Context, tx *store.Tx, chat core.ChatKey, provider, model, sysHash string, parts map[string]string, bound ...RuntimeSnapshot) (store.Session, bool, string, error) {
	return o.chooseSessionForWake(ctx, tx, chat, provider, model, sysHash, parts, false, bound...)
}

func (o *Orchestrator) chooseSessionForWake(ctx context.Context, tx *store.Tx, chat core.ChatKey, provider, model, sysHash string, parts map[string]string, independent bool, bound ...RuntimeSnapshot) (store.Session, bool, string, error) {
	now := o.d.Clock.Now()
	cur, ok, err := store.Get[store.Session](ctx, tx, "chat = ? AND state = ?", string(chat), "active")
	if err != nil {
		return store.Session{}, false, "", err
	}
	reason := ""
	var caps brain.Capabilities
	if len(bound) != 0 {
		caps = bound[0].Capabilities(provider)
		if id := bound[0].identity(provider); id != "" {
			sysHash = brain.TokenHash(sysHash + "|" + id)
		}
	} else {
		caps = o.rt.Capabilities(provider)
	}
	transient := independent && (len(bound) == 0 || bound[0].target() != bound[0].ForRole("chat").target())
	if ok && !transient {
		idle := now.Sub(cur.LastUsedAt)
		if cur.LastUsedAt.IsZero() {
			idle = now.Sub(cur.OpenedAt)
		}
		curProv := cur.Provider
		if curProv == "" {
			curProv = "claude"
		}
		switch {
		case curProv != provider:
			reason = "provider_changed"
		case !caps.SupportsResume:
			reason = "no_resume"
		case cur.Model != model:
			reason = "model_change"
		case cur.SystemHash != sysHash:
			reason = "system_changed"
		case !cur.FirstPrivateInjectionAt.IsZero() && (idle > 12*time.Minute || now.Sub(cur.FirstPrivateInjectionAt) > time.Hour):
			reason = "privacy"
		case idle > o.d.Config.IdleCache && cur.ContextTokens > o.d.Config.IdleCacheTokens:
			reason = "idle_cache"
		case idle > o.d.Config.IdleLong:
			reason = "idle_long"
		case cur.ContextTokens > o.d.Config.TooLongToken:
			reason = "too_long"
		case cur.ClaudeSessionID == "":
			reason = "no_claude_session"
		}
		if reason == "" { // 带过的关系网条目被删除或已不可见：只省略新内容不能让旧内容失效（03 §6.2、04 §4.5）
			revoked, _, err := o.d.Builder.RelationsRevoked(ctx, tx, cur.ID, chat)
			if err != nil {
				return store.Session{}, false, "", err
			}
			if revoked {
				reason = "relations_revoked"
			}
		}
		if reason == "" {
			return cur, false, "", nil
		}
		transient = independent
	}
	if ok && !transient {
		if _, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "closed", "closed_at": store.Ms(now), "close_reason": reason},
			"ses_id = ?", cur.ID); err != nil {
			return store.Session{}, false, "", err
		}
		if err := o.decide(ctx, tx, "session", cur.ID, "closed", "SESSION_CLOSED", map[string]any{"reason": reason}); err != nil {
			return store.Session{}, false, "", err
		}
	}
	pj, _ := json.Marshal(parts)
	s := store.Session{ID: core.NewID("ses"), Chat: chat, Provider: provider, Model: model, SystemHash: sysHash, SystemParts: pj, State: "active", OpenedAt: now, ModelUsage: json.RawMessage(`{}`)}
	if transient {
		s.State, reason = "transient", "transient_chat_check"
	}
	if err := store.Insert(ctx, tx, &s); err != nil {
		return store.Session{}, false, "", err
	}
	if reason == "" {
		reason = "none"
	}
	return s, true, reason, o.decide(ctx, tx, "session", s.ID, "new", "SESSION_NEW", map[string]any{"reason": reason, "provider": provider, "transient": transient})
}

// checkChatMessageSources 在交付前的写事务内复查会话状态、消息归属、撤回和有效媒体引用（V-C03）。
func checkChatMessageSources(ctx context.Context, tx *store.Tx, chat core.ChatKey, sources []string) error {
	if c, found, err := tx.GetChat(ctx, chat); err != nil {
		return err
	} else if found && c.Status != store.ChatActive {
		return fmt.Errorf("inactive chat %s", chat)
	}
	for _, src := range sources {
		if id, ok := strings.CutPrefix(src, "med:"); ok {
			if id == "" {
				return fmt.Errorf("empty media source")
			}
			ref, found, err := tx.VisibleFile(ctx, chat, id)
			if err != nil {
				return err
			}
			if !found || ref.State != "saved" {
				return fmt.Errorf("media not visible in %s", chat)
			}
			continue
		}
		raw, ok := strings.CutPrefix(src, "msg:")
		if !ok {
			continue
		}
		seq, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || seq <= 0 {
			return fmt.Errorf("invalid msg source %q", src)
		}
		m, err := tx.GetMessage(ctx, seq)
		if err != nil {
			return err
		}
		if m.Chat != chat || m.Kind != core.KindChat || !m.RecalledAt.IsZero() {
			return fmt.Errorf("msg:%d not visible in %s", seq, chat)
		}
	}
	return nil
}

// SupportsVision 按当前配置、驱动与实际调用模型判定是否开放看图工具与提示（10 §7.1、IMG-03）。
func SupportsVision(cfg config.Config, provider, model string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "", "claude":
		return brain.SupportsVision("claude", "", model, nil)
	case "antigravity", "agy":
		return brain.SupportsVision("antigravity", "", model, cfg.Brain.Antigravity.SupportsVision)
	}
	if name, ok := strings.CutPrefix(p, "api:"); ok && name != "" {
		ac, exists := cfg.Brain.API[name]
		if !exists {
			return false
		}
		return brain.SupportsVision(p, ac.Dialect, model, ac.Compat.SupportsVision)
	}
	return false
}

// attempt 执行一次尝试（03 §5 第 2–10 步）。返回结果、错误类别和延期或退避的时长。
func (o *Orchestrator) attempt(ctx context.Context, w store.Wake, seq int, attID string, snap RuntimeSnapshot) (outcome, string, time.Duration) {
	now := o.d.Clock.Now()
	k := Kinds[w.Kind]
	if w.Kind == KindCheck.Name && w.Priority == 5 {
		k.Scope = usage.ScopeCheckFloor
	}
	model := snap.ModelChat
	visionEnabled := SupportsVision(snap.Config(), snap.Provider, model)
	stickers := snap.Config().Stickers
	maxStickers := 0
	if stickers.Enabled && slices.Contains(ChatKinds(), w.Kind) {
		maxStickers = stickers.MaxPerReply
	}
	sys, sysHash, parts, err := o.d.Builder.SystemForChat(visionEnabled, maxStickers)
	if err != nil {
		reason := "CTX_NO_IDENTITY"
		if !errors.Is(err, ctxbuild.ErrNoIdentity) {
			reason = err.Error()
		}
		_ = o.d.DB.Write(ctx, func(tx *store.Tx) error { return o.brain.ReportShared(ctx, tx, BrainConfigError, reason) })
		return outDefer, string(brain.ErrConfig), 0
	}
	att := store.Attempt{ID: attID, WakID: w.ID, Seq: seq, Provider: snap.Provider, RangeFromSeq: w.RangeFromSeq, RangeToSeq: w.RangeToSeq, State: "preparing", Delivery: "none", StartedAt: now}
	bat := store.Batch{ID: core.NewID("bat"), AttID: att.ID, State: "open", CreatedAt: now}
	att.BatID = bat.ID
	var ses store.Session
	var newSes bool
	var epoch int64
	var plans []store.Plan
	err = o.d.DB.Write(ctx, func(tx *store.Tx) error {
		var reason string
		var err error
		if w.Kind == KindPlan.Name && o.d.Active != nil {
			source, ok := o.d.Active.(interface {
				PlanContextTx(context.Context, *store.Tx, store.Wake, string) ([]store.Plan, error)
			})
			if !ok {
				return errors.New("missing plan policy")
			}
			plans, err = source.PlanContextTx(ctx, tx, w, att.ID)
			if err != nil {
				return err
			}
		}
		if typ, _, _ := core.ParseChat(w.Chat); typ == core.ChatGroup {
			chat, _, err := tx.GetChat(ctx, w.Chat)
			if err != nil {
				return err
			}
			epoch = chat.ChatEpoch
		}
		independent := w.Kind == KindCheck.Name && o.useIndependentCheck(w.Chat, snap)
		ses, newSes, reason, err = o.chooseSessionForWake(ctx, tx, w.Chat, snap.Provider, model, sysHash, parts, independent, snap)
		if err != nil {
			return err
		}
		att.SesID, att.SessionDecision, att.Model = ses.ID, map[bool]string{true: "new:" + reason, false: "resume"}[newSes], ses.Model
		if err := store.Insert(ctx, tx, &bat); err != nil {
			return err
		}
		return store.Insert(ctx, tx, &att)
	})
	if err != nil {
		o.d.Log.Error("创建尝试失败", "wake", w.ID, "err", err)
		return outDefer, string(brain.ErrDeliveryRecordFailed), o.d.Config.DeliveryRetry
	}
	triggers := make([]int64, 0, len(w.Triggers))
	var triggerAt time.Time
	for _, t := range w.Triggers {
		if t.MsgSeq != 0 {
			triggers = append(triggers, t.MsgSeq)
			if ta := core.FromMillis(t.RequestedAt); triggerAt.IsZero() || ta.Before(triggerAt) {
				triggerAt = ta
			}
		}
	}
	// 第 4a 步：取舍（04 §4.7.2）。只读，不调用模型；需要积压概要时估算中已按上限计入
	dt := ResolveDigestTarget(snap, snap.Config(), snap.Provider)
	briefDay := ""
	if w.Kind == KindBrief.Name {
		briefDay = w.OriginReason
	}
	readOnlyCheck := false
	if w.Kind == KindCheck.Name {
		cfg := o.rt.Config()
		if !cfg.Autonomy.Enabled || !cfg.Autonomy.AttentionEnabled || !cfg.Autonomy.ActiveSendEnabled || !allowed(w.Chat, cfg.Autonomy.ActiveSendAllowChats) || !QuietUntil(cfg.Schedule, o.d.Clock.Now()).IsZero() {
			readOnlyCheck = true
		} else if ro, ok := o.d.Active.(interface {
			IsCheckReadOnly(context.Context, core.ChatKey) bool
		}); ok {
			readOnlyCheck = ro.IsCheckReadOnly(ctx, w.Chat)
		}
	}
	track := "main"
	if ses.State == "transient" {
		track = "transient_chat_check"
	}
	videoEnabled := slices.Contains(k.Tools, "view_video") && o.VideoAnalysisEnabled()
	plan, err := o.d.Builder.Plan(ctx, ctxbuild.BuildSpec{StickersEnabled: stickers.Enabled, VideoEnabled: videoEnabled, RouteTrack: track, ChatEpoch: epoch, Plans: plans, BriefDay: briefDay, ReadOnlyCheck: readOnlyCheck, Att: att.ID, Ses: ses.ID, NewSession: newSes, Provider: snap.Provider,
		DigestBinding:  ctxbuild.DigestBinding{Driver: dt.Driver, AllowProd: dt.AllowProd, Identity: dt.Identity, Gen: snap.Gen, ProviderRev: dt.ProviderRev, WindowFence: snap.WindowFence(dt.Provider)},
		DigestProvider: dt.Provider, DigestModel: dt.Model, DigestIndependent: dt.Independent,
		Chat: w.Chat, Kind: w.Kind, FromSeq: w.RangeFromSeq, ToSeq: w.RangeToSeq, Triggers: triggers, VisionEnabled: visionEnabled})
	if err != nil {
		o.endAttempt(ctx, att, bat, "", "ctx_error", false, false)
		return outDefer, string(brain.ErrConfig), 0
	}
	// 原生视觉 API 驱动首轮自动内联直接发给她的图片（私聊新消息图 / 群聊触发消息及所引用消息图，最多 2 张），省去 1 次 view_image 往返
	inlineImgs, inlineImgTokens := o.collectInlineImages(ctx, w, triggers, snap.Provider, visionEnabled, plan.StickerMatches)
	// 第 5 步：主运行预留。在积压概要之前，所以概要不会挤掉主回复的额度
	est := plan.EstTokens + inlineImgTokens + int64(len(sys)/2) + 500
	if !newSes {
		est = ses.ContextTokens + o.d.Ledger.OutCap() + plan.EstTokens + inlineImgTokens
	}
	var tracker *usage.Tracker
	if w.Kind == KindPrivate.Name && o.d.Identity.IsMaintainerChat(w.Chat) {
		tracker, err = o.d.Ledger.BeginMaintainerFor(ctx, snap.Provider, att.ID, est, newSes)
	} else {
		tracker, err = o.d.Ledger.BeginFor(ctx, snap.Provider, att.ID, k.Scope, est, newSes)
	}
	if errors.Is(err, usage.ErrPriorityReserved) {
		o.endAttempt(ctx, att, bat, "", err.Error(), false, false)
		return outDefer, err.Error(), 10 * time.Minute
	}
	if err != nil {
		o.endAttempt(ctx, att, bat, "", "BUDGET_DEFERRED", false, false)
		var ins *usage.ErrInsufficient
		if errors.As(err, &ins) {
			return outDefer, "budget", 10 * time.Minute
		}
		return outDefer, "budget", time.Minute
	}
	snap.BindTracker(tracker)
	// release 结束一次还没启动主运行的尝试：没有用量，结算即释放预留
	release := func(reason string) {
		o.endAttempt(ctx, att, bat, "", reason, false, false)
		_ = tracker.Settle(context.WithoutCancel(ctx))
	}
	// 第 4b 步：积压概要。它有自己的编号和预留，不改这次尝试的交付状态；失败只是没有概要
	if plan.NeedDigest {
		invoked, derr := o.d.Builder.Digest(ctx, plan, string(usage.ScopeDigest))
		var de *ctxbuild.DigestError
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			release("WAKE_SHUTDOWN")
			return outDefer, "shutdown", 0
		case errors.As(derr, &de) && de.Shared != "":
			// 共享故障（认证、限额、代理）：按已有规则报告大脑状态，不再发一个明知会被拒绝的主请求（04 §4.7.6）
			release("DIGEST_SHARED_FAULT")
			_, _, delay := o.reportClass(ctx, snap, de.Shared, de.RetryAt)
			return outDefer, string(de.Shared), delay
		case derr != nil:
			o.d.Log.Error("积压概要出错，按没有概要继续", "att", att.ID, "err", derr)
		}
		if invoked { // 概要实际调用过模型：启动主运行之前再看一次闸门
			if err := o.recheck(ctx, w, att.ID, snap); err != nil {
				if isActive(w.Kind) && err.Error() == "WAKE_PRO_BRAKE" {
					release("WAKE_PRO_BRAKE")
					return outDefer, "WAKE_PRO_BRAKE", 0
				}
				release("WAKE_GATED_AFTER_DIGEST")
				return outDefer, string(brain.ErrGated), 0
			}
		}
	}
	// 第 4c 步：成文，写清单
	built, err := o.d.Builder.Compose(ctx, plan)
	if err != nil {
		if errors.Is(err, ctxbuild.ErrOverBudget) {
			_ = o.d.DB.Write(ctx, func(tx *store.Tx) error { return o.brain.ReportShared(ctx, tx, BrainConfigError, "CTX_OVER_BUDGET") }) // 03 §8：延期，不前移处理位置
		}
		release("ctx_error")
		return outDefer, string(brain.ErrConfig), 0
	}
	_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Attempt](ctx, tx, map[string]any{"ctx_manifest_id": built.ManifestID}, "att_id = ?", att.ID)
		return err
	})
	att.ManifestID = built.ManifestID
	// 第 6 步：运行。交付登记在启动子进程之前（03 §5 第 6 步）
	_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
		_, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": "running"}, "att_id = ?", att.ID)
		return err
	})
	var baseline brain.ModelUsage
	resume := ""
	if ses.State != "transient" {
		_ = json.Unmarshal(ses.ModelUsage, &baseline)
	}
	if !newSes {
		resume = ses.ClaudeSessionID
	}
	// 工具：唤醒类型允许、并且网关已登记的（05 §7.3）；不支持看图时剔除 view_image（IMG-03）
	var token string
	var tools []string
	if o.d.Gateway != nil && len(k.Tools) > 0 {
		allowed := make([]string, 0, len(k.Tools))
		for _, t := range k.Tools {
			if strings.HasPrefix(t, "sticker_") && maxStickers == 0 {
				continue
			}
			if t == "view_video" && !videoEnabled || t == "view_image" && !visionEnabled {
				continue
			}
			allowed = append(allowed, t)
		}
		if typ, _, _ := core.ParseChat(w.Chat); typ == core.ChatGroup && o.enabled(KindCheck.Name, w.Chat) {
			allowed = append(allowed, "attention_set")
		}
		a := o.rt.Config().Autonomy
		if o.enabled(KindPlan.Name, w.Chat) || o.d.Identity.IsMaintainerChat(w.Chat) && a.Enabled && a.PlansEnabled {
			allowed = append(allowed, "plan_create", "plan_update", "plan_cancel", "plan_list")
		}
		aud := o.buildAudience(ctx, w, ses.ID, triggers)
		var commitMemoriesTx gateway.TxMemoryCommitter
		type memoryCommitter interface {
			CommitDeliveredMemoriesTx(ctx context.Context, tx *store.Tx, sesID, attID string, aud visibility.Audience, batchID string, delivered []memory.DeliveredMemory, now time.Time) error
		}
		if mc, ok := o.d.Memory.(memoryCommitter); ok {
			commitMemoriesTx = func(ctx context.Context, tx *store.Tx, sesID, attID string, a visibility.Audience, batID string, delivered []gateway.DeliveredMemory, now time.Time) error {
				ms := make([]memory.DeliveredMemory, len(delivered))
				for i, d := range delivered {
					ms[i] = memory.DeliveredMemory{MemID: d.MemID, VerID: d.VerID, FullContent: d.FullContent, IsPrivateInjection: d.IsPrivateInjection}
				}
				if err := mc.CommitDeliveredMemoriesTx(ctx, tx, sesID, attID, a, batID, ms, now); err != nil {
					if errors.Is(err, memory.ErrVisibilityDenied) {
						return fmt.Errorf("%w: %v", gateway.ErrMemoryVisibilityDenied, err)
					}
					return err
				}
				return nil
			}
		}
		token, tools = o.d.Gateway.Open(gateway.OpenSpec{
			Att: att.ID, Wak: w.ID, Ses: ses.ID, BatID: bat.ID, Manifest: built.ManifestID, Chat: w.Chat, Kind: w.Kind,
			StickersEnabled: stickers.Enabled, Allowed: allowed, MaxCalls: o.d.Config.MaxToolCalls, Usage: tracker, VisionEnabled: visionEnabled,
			VisibilityTx:     checkChatMessageSources,
			CommitMemoriesTx: commitMemoriesTx,
			Audience:         aud,
			CanWriteBatch:    true,
			WriteFence:       memory.DefaultWriteFence(bat.ID),
			RollbackToolCall: memory.RollbackToolCallTx,
		})
		defer o.d.Gateway.Close(att.ID)
	}
	promptBytes := built.Prompt
	if len(inlineImgs) > 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(snap.Provider)), "api:") {
		refs := make([]string, len(inlineImgs))
		for i, im := range inlineImgs {
			refs[i] = im.Ref
		}
		note := fmt.Sprintf("\n<system_notice>\n以下本轮图片已随消息直接附带，你已经看到画面，无需再调用 view_image 重复查看：%s\n</system_notice>\n", strings.Join(refs, "、"))
		promptBytes = append(append([]byte(nil), promptBytes...), []byte(note)...)
	}
	var blocked error
	res := o.d.Brain.Run(ctx, brain.RunSpec{MaxStickers: maxStickers, NoPersist: ses.State == "transient", Driver: snap.Driver(snap.Provider), Wak: w.ID, Att: att.ID, Provider: snap.Provider, Model: ses.Model, ResumeID: resume, Baseline: baseline, SystemPrompt: sys,
		Prompt: promptBytes, InlineImages: inlineImgs, Deadline: o.d.Clock.Now().Add(o.d.Config.AttemptTimeout), MaxTurns: o.d.Config.MaxTurns, Tools: tools, Token: token,
		Refs: o.d.Builder.NewResolver(ctx, att.ID, ses.ID, w.Chat, built.ManifestID), ChineseContext: built.Chinese, Usage: tracker,
		BeforeFix: func(ctx context.Context) error {
			return o.fixGateBound(ctx, snap.target(), att.ID, snap.Capabilities(snap.Provider), w.Kind)
		},
		BeforeDeliver: func(ctx context.Context, run int) error {
			return o.d.DB.Write(ctx, func(tx *store.Tx) error {
				if err := o.checkGate(ctx, tx, w); err != nil {
					blocked = err
					return err
				}
				if run == 0 {
					if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"delivery": "intended"}, "att_id = ? AND delivery = ?", att.ID, "none"); err != nil {
						return err
					}
					nowDel := o.d.Clock.Now()
					if err := o.d.Builder.MarkSubmitted(ctx, tx, built.ManifestID, nowDel); err != nil {
						return err
					}
					log := visibility.ExposureLog{Ctx: ctx, Tx: tx, Att: att.ID, Ses: ses.ID, At: nowDel}
					for _, im := range inlineImgs {
						log.Add("image", strconv.FormatInt(im.MsgSeq, 10), "")
					}
					if err := log.Finish(); err != nil {
						return err
					}
					for _, im := range inlineImgs {
						inj := store.Injection{
							SesID:   ses.ID,
							Kind:    "tool_media",
							Key:     "msg:" + strconv.FormatInt(im.MsgSeq, 10),
							Ref:     "inline:" + att.ID,
							Outcome: "included",
							AttID:   att.ID,
							At:      nowDel,
						}
						if err := store.Insert(ctx, tx, &inj); err != nil {
							return err
						}
						if stickers.Enabled && im.MedID != "" {
							inj.ID, inj.Key = 0, "med:"+im.MedID
							if err := store.Insert(ctx, tx, &inj); err != nil {
								return err
							}
						}
					}
					return nil
				}
				_, ok, err := store.Get[store.Attempt](ctx, tx, "att_id = ? AND delivery <> ?", att.ID, "none") // 校正运行之前只确认登记仍在
				if err == nil && !ok {
					return errors.New("交付登记不存在")
				}
				return err
			})
		}})
	o.recordRuns(ctx, att.ID, res)
	if blocked != nil {
		o.endAttempt(ctx, att, bat, "", blocked.Error(), res.Delivered(), res.Delivered())
		_ = tracker.Settle(context.WithoutCancel(ctx))
		return outDefer, blocked.Error(), 0
	}
	if res.OK {
		if err := o.publish(ctx, w, att, bat, ses, res, built, triggerAt); err != nil {
			var deferred checkDeferred
			if errors.As(err, &deferred) {
				o.endAttempt(ctx, att, bat, "", deferred.Error(), true, true)
				_ = tracker.Settle(context.WithoutCancel(ctx))
				return outDefer, deferred.Error(), 0
			}
			var ce *memory.ConflictError
			if errors.As(err, &ce) {
				// 00 §5.5 / M-C05：并发版本冲突不进入 publish_failed 卡住闸门，
				// 记录冲突双方批次，丢弃整批并失效旧会话，随后自动重跑本次唤醒
				o.d.Log.Warn("发布遇到并发版本冲突，丢弃批次与旧会话后自动重试", "wake", w.ID, "bat", bat.ID, "conflicts", len(ce.Items))
				_ = o.d.DB.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error {
					return o.decide(ctx, tx, "batch", bat.ID, "conflict", "MEM_PUBLISH_CONFLICT", map[string]any{
						"wake": w.ID, "att": att.ID, "conflicts": ce.Items,
					})
				})
				o.endAttempt(ctx, att, bat, "publish_conflict", "MEM_PUBLISH_CONFLICT", true, true)
				_ = tracker.Settle(context.WithoutCancel(ctx))
				return outRetryNow, "publish_conflict", 0
			}
			o.d.Log.Error("发布失败", "wake", w.ID, "err", err)
			// 独立巡群回滚后退回调度，不能用 publish_failed 阻塞同群主聊。
			if ses.State == "transient" {
				o.endAttempt(ctx, att, bat, "publish_failed", "ATTEMPT_FAILED", true, true)
				_ = tracker.Settle(context.WithoutCancel(ctx))
				return outDefer, "WAKE_DEFERRED", 0
			}
			o.publishFailed(ctx, w, att, bat)
		}
		_ = tracker.Settle(context.WithoutCancel(ctx))
		return outSucceeded, "", 0
	}
	// 失败（03 §8）
	class := res.ErrorClass
	if errors.Is(ctx.Err(), context.Canceled) {
		class = "shutdown"
	}
	delivered := res.Delivered()
	keepSession := !delivered || (res.FailedRun == 0 && class == brain.ErrSpawnFailed)
	o.endAttempt(ctx, att, bat, string(class), "ATTEMPT_FAILED", !keepSession, delivered)
	_ = tracker.Settle(context.WithoutCancel(ctx))
	if class == "shutdown" {
		return outDefer, "shutdown", 0
	}
	if ses.State == "transient" && class == brain.ErrInvalidOutput {
		return outRetry, string(class), o.d.Config.BackoffDefault
	}
	out, _, delay := o.reportClass(ctx, snap, class, res.RetryAt)
	if class == brain.ErrSessionLost && ses.State != "transient" {
		_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
			_, err := store.Update[store.Session](ctx, tx, map[string]any{"state": "lost"}, "ses_id = ?", ses.ID)
			return err
		})
	}
	return out, string(class), delay
}

// endAttempt 结束一次失败或没有开始的尝试：批次丢弃，必要时会话 lost，清单结算（00 §6.1、03 §6.3）。
func (o *Orchestrator) endAttempt(ctx context.Context, att store.Attempt, bat store.Batch, class, reason string, loseSession, delivered bool) error {
	ctx = context.WithoutCancel(ctx)
	now := o.d.Clock.Now()
	state := "failed"
	if !delivered && class == "" {
		state = "cancelled"
	}
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": state, "error_class": class, "ended_at": store.Ms(now)}, "att_id = ?", att.ID); err != nil {
			return err
		}
		if _, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "discarded"}, "bat_id = ? AND state = ?", bat.ID, "open"); err != nil {
			return err
		}
		if att.ManifestID != "" {
			if err := o.d.Builder.Settle(ctx, tx, att.ManifestID, false); err != nil {
				return err
			}
		}
		closeReason := "transient_aborted"
		if reason == "WAKE_RECOVERED" {
			closeReason = "crash_recover"
		}
		n, err := store.Update[store.Session](ctx, tx, map[string]any{
			"state": "lost", "closed_at": store.Ms(now), "close_reason": closeReason,
		}, "ses_id=? AND state='transient'", att.SesID)
		if err != nil {
			return err
		}
		if loseSession && n == 0 {
			n, err = store.Update[store.Session](ctx, tx, map[string]any{"state": "lost"}, "ses_id=? AND state IN ('active','transient')", att.SesID)
			if err != nil {
				return err
			}
		}
		if n > 0 {
			if err := o.decide(ctx, tx, "session", att.SesID, "lost", "SESSION_LOST", map[string]any{"att": att.ID}); err != nil {
				return err
			}
		}
		return o.decide(ctx, tx, "attempt", att.ID, state, core.ReasonCode(map[bool]string{true: "ATTEMPT_FAILED", false: "WAKE_DEFERRED"}[class != ""]),
			map[string]any{"class": class, "reason": reason})
	})
	if err != nil {
		o.d.Log.Error("尝试清理失败", "att", att.ID, "err", err)
	}
	return err
}

// publish 是发布事务（00 §5.3、03 §5 第 7 步）。P1 的批次只有待发消息，标记提交和发布在一个事务中完成。
func (o *Orchestrator) publish(ctx context.Context, w store.Wake, att store.Attempt, bat store.Batch, ses store.Session, res brain.Result, built ctxbuild.BuildResult, triggerAt time.Time) error {
	ctx = context.WithoutCancel(ctx)
	now := o.d.Clock.Now()
	hasMessages := false
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		deps, err := o.d.Builder.Deps(ctx, tx, built.ManifestID)
		if err != nil {
			return err
		}
		if err := o.checkGate(ctx, tx, w); err != nil {
			return err
		}
		reserved := false
		if w.Kind == KindBrief.Name {
			cfg := o.rt.Config()
			enabled := cfg.Autonomy.Enabled && cfg.Reflect.DailyBriefToMaintainer &&
				o.d.Identity.IsMaintainerChat(w.Chat) && QuietUntil(cfg.Schedule, now).IsZero()
			if !enabled {
				res.Reply = brain.ChatReply{Silent: true}
				if err := o.decide(ctx, tx, "wake", w.ID, "silent", "ACTIVE_SEND_DISABLED", nil); err != nil {
					return err
				}
			}
		} else if isActive(w.Kind) {
			cfg := o.rt.Config()
			a := cfg.Autonomy
			var denyReason core.ReasonCode
			switch {
			case o.d.Active == nil || !a.Enabled || !a.ActiveSendEnabled || !allowed(w.Chat, a.ActiveSendAllowChats):
				denyReason = "ACTIVE_SEND_DISABLED"
			case !QuietUntil(cfg.Schedule, now).IsZero():
				denyReason = "ACTIVE_SEND_QUIET_HOURS"
			default:
				if !res.Reply.Silent {
					if dr, ok := o.d.Active.(interface {
						ActiveSendDenyReasonTx(context.Context, *store.Tx, store.Wake) (core.ReasonCode, error)
					}); ok {
						denyReason, err = dr.ActiveSendDenyReasonTx(ctx, tx, w)
						if err != nil {
							return err
						}
					}
					if denyReason == "" {
						reserved, err = o.d.Active.ReserveContactTx(ctx, tx, w)
						if err != nil {
							return err
						}
						if !reserved {
							denyReason = "ACTIVE_SEND_DISABLED"
						}
					}
				}
			}
			if denyReason != "" {
				res.Reply = brain.ChatReply{Silent: true}
				if err := o.decide(ctx, tx, "wake", w.ID, "silent", denyReason, nil); err != nil {
					return err
				}
			}
		}
		n, err := o.d.Stager.Stage(ctx, tx, StageInput{Kind: w.Kind, Wak: w.ID, Att: att.ID, Bat: bat.ID, Ses: ses.ID, Chat: w.Chat, Reply: res.Reply, Deps: deps, TriggerAt: triggerAt})
		if err != nil {
			return err
		}
		hasMessages = n > 0
		if reserved {
			if err := o.d.Active.ReserveMessagesTx(ctx, tx, w); err != nil {
				return err
			}
		}
		if o.d.Memory != nil {
			if _, err := o.d.Memory.PublishBatchTx(ctx, tx, bat.ID, now); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "published", "committed_at": store.Ms(now), "published_at": store.Ms(now)},
			"bat_id = ? AND state = ?", bat.ID, "open"); err != nil {
			return err
		}
		// 处理位置只在发布事务中前移，只前移到这次的范围末尾（03 §7）
		if err := o.advance(ctx, tx, w.Chat, w.RangeToSeq, now, hasMessages); err != nil {
			return err
		}
		if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": "succeeded", "ended_at": store.Ms(now), "delivery": "spawned"}, "att_id = ?", att.ID); err != nil {
			return err
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateSucceeded, "ended_at": store.Ms(now), "end_reason": "WAKE_SUCCEEDED"},
			"wak_id = ?", w.ID); err != nil {
			return err
		}
		mu, _ := json.Marshal(res.ModelUsageEnd)
		var ctxTokens int64
		for _, r := range res.Runs {
			if t := r.Usage.InputSide(); t > 0 {
				ctxTokens = t
			}
		}
		updates := map[string]any{"claude_session_id": res.ClaudeSessionID, "last_used_at": store.Ms(now),
			"context_tokens": ctxTokens, "model_usage_json": string(mu), "last_wake": w.ID}
		if ses.State == "transient" {
			updates["state"], updates["closed_at"], updates["close_reason"] = "closed", store.Ms(now), "transient_chat_check"
			// 只审计。摘要由发送确认事务调度。
			if err := o.audit(ctx, tx, "session", ses.ID, "closed", "SESSION_CLOSED", map[string]any{
				"reason": "transient_chat_check", "transient": true, "has_messages": hasMessages,
			}); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.Session](ctx, tx, updates, "ses_id = ?", ses.ID); err != nil {
			return err
		}
		if err := o.d.Builder.Settle(ctx, tx, built.ManifestID, true); err != nil {
			return err
		}
		if err := o.cover(ctx, tx, w); err != nil {
			return err
		}
		if (w.Kind == KindCheck.Name || w.Kind == KindPlan.Name) && o.d.Active != nil {
			if err := o.d.Active.Finish(ctx, tx, w, true); err != nil {
				return err
			}
		}
		return o.decide(ctx, tx, "wake", w.ID, "succeeded", "WAKE_SUCCEEDED", map[string]any{"messages": n, "silent": res.Reply.Silent})
	})
	if err != nil {
		return err
	}
	o.d.Stager.Kick()
	if hasMessages && o.d.Notifier != nil {
		o.d.Notifier.OnPublished(ctx, w.Chat, w.ID, w.Kind)
	} else if !hasMessages && res.Reply.Silent && o.d.Notifier != nil {
		if sn, ok := o.d.Notifier.(SilentNotifier); ok {
			sn.OnSilent(ctx, w.Chat, w.ID, w.Kind, o.d.Clock.Now())
		}
	}
	return nil
}

func (o *Orchestrator) advance(ctx context.Context, tx *store.Tx, chat core.ChatKey, to int64, now time.Time, replied bool) error {
	cs, ok, err := store.Get[store.ChatState](ctx, tx, "chat = ?", string(chat))
	if err != nil {
		return err
	}
	if !ok {
		cs = store.ChatState{Chat: chat}
		if err := store.Insert(ctx, tx, &cs); err != nil {
			return err
		}
	}
	set := map[string]any{"last_wake_at": store.Ms(now)}
	if to > cs.ProcessedSeq {
		set["processed_seq"] = to
	}
	if replied {
		set["last_reply_at"] = store.Ms(now)
	}
	_, err = store.Update[store.ChatState](ctx, tx, set, "chat = ?", string(chat))
	return err
}

// cover 去掉待执行唤醒中已被覆盖的触发（03 §3.4 时点 1）。剩下的为空就取消。
func (o *Orchestrator) cover(ctx context.Context, tx *store.Tx, w store.Wake) error {
	if isActive(w.Kind) {
		return nil
	}
	chat, upTo := w.Chat, w.RangeToSeq
	pend, ok, err := store.Get[store.Wake](ctx, tx, "chat = ? AND state IN ?", string(chat), []string{StateQueued, StateDeferred})
	if err != nil || !ok {
		return err
	}
	if isActive(pend.Kind) {
		return nil
	}
	var keep []store.Trigger
	for _, t := range pend.Triggers {
		if t.MsgSeq == 0 || t.MsgSeq > upTo {
			keep = append(keep, t)
		}
	}
	if len(keep) == len(pend.Triggers) {
		return nil
	}
	if len(keep) == 0 {
		_, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateCancelled, "end_reason": "WAKE_COVERED", "ended_at": store.Ms(o.d.Clock.Now())}, "wak_id = ?", pend.ID)
		if err != nil {
			return err
		}
		return o.decide(ctx, tx, "wake", pend.ID, "cancelled", "WAKE_COVERED", nil)
	}
	pend.Triggers = keep
	recompute(&pend, time.Time{})
	_, err = store.Update[store.Wake](ctx, tx, map[string]any{"triggers_json": jsonOf(keep), "kind": pend.Kind, "priority": pend.Priority}, "wak_id = ?", pend.ID)
	return err
}

func (o *Orchestrator) publishFailed(ctx context.Context, w store.Wake, att store.Attempt, bat store.Batch) {
	ctx = context.WithoutCancel(ctx)
	_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
		if _, err := store.Update[store.Batch](ctx, tx, map[string]any{"state": "publish_failed"}, "bat_id = ?", bat.ID); err != nil {
			return err
		}
		_, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StatePublishPending}, "wak_id = ?", w.ID)
		return err
	})
}

// deferWake：唤醒回到 deferred；会话已有待执行的唤醒时并入它（03 §3.2），范围清空。
func (o *Orchestrator) deferWake(ctx context.Context, w store.Wake, reason string, counted int, notBefore time.Time) {
	ctx = context.WithoutCancel(ctx)
	if err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		return o.backToPending(ctx, tx, w, StateDeferred, reason, counted, notBefore)
	}); err != nil {
		o.d.Log.Error("唤醒延期失败", "wak", w.ID, "err", err)
	}
}

// requeue：正常停止中断的唤醒改回 queued，不计次数（03 §9.1）。
func (o *Orchestrator) requeue(ctx context.Context, w store.Wake, reason string, counted int) error {
	return o.d.DB.Write(ctx, func(tx *store.Tx) error {
		return o.backToPending(ctx, tx, w, StateQueued, reason, counted, time.Time{})
	})
}

func (o *Orchestrator) backToPending(ctx context.Context, tx *store.Tx, w store.Wake, state, reason string, counted int, notBefore time.Time) error {
	if (w.Kind == KindCheck.Name || w.Kind == KindPlan.Name && reason == "WAKE_QUIET_HOURS") && o.d.Active != nil {
		w.DeferReason = reason
		return o.withdraw(ctx, tx, w)
	}
	pend, ok, err := store.Get[store.Wake](ctx, tx, "chat = ? AND state IN ? AND wak_id <> ?", string(w.Chat), []string{StateQueued, StateDeferred}, w.ID)
	if err != nil {
		return err
	}
	now := o.d.Clock.Now()
	if ok && incompatible(w.Kind, pend.Kind) {
		if isActive(w.Kind) {
			return o.withdraw(ctx, tx, w)
		}
		if err := o.withdraw(ctx, tx, pend); err != nil {
			return err
		}
		ok = false
	}
	if !ok && reason == "WAKE_QUIET_HOURS" && !QuietUntil(o.rt.Config().Schedule, now).IsZero() {
		return o.sleep(ctx, tx, w, now)
	}
	if ok {
		pend.Triggers = append(pend.Triggers, w.Triggers...)
		recompute(&pend, notBefore)
		c := pend.AttemptsCounted
		if counted > c {
			c = counted // 计入次数取较大（03 §3.2）
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"triggers_json": jsonOf(pend.Triggers), "kind": pend.Kind, "priority": pend.Priority,
			"not_before": store.Ms(pend.NotBefore), "attempts_counted": c}, "wak_id = ?", pend.ID); err != nil {
			return err
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateMerged, "merged_into": pend.ID, "ended_at": store.Ms(now), "end_reason": reason},
			"wak_id = ?", w.ID); err != nil {
			return err
		}
		return o.decide(ctx, tx, "wake", w.ID, "merged", "WAKE_MERGED", map[string]any{"into": pend.ID, "reason": reason})
	}
	nb := notBefore
	if nb.IsZero() {
		nb = now
	}
	if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": state, "defer_reason": reason, "attempts_counted": counted, "not_before": store.Ms(nb),
		"range_from_seq": nil, "range_to_seq": nil}, "wak_id = ?", w.ID); err != nil {
		return err
	}
	code := core.ReasonCode("WAKE_DEFERRED")
	switch reason {
	case "WAKE_SHUTDOWN", "WAKE_PRO_BRAKE", "BUDGET_PRIORITY_RESERVED":
		code = core.ReasonCode(reason)
	}
	return o.decide(ctx, tx, "wake", w.ID, state, code, map[string]any{"reason": reason})
}

// abandon：在一个事务中前移处理位置、去掉被覆盖的触发、写入原因（03 §8）。
func (o *Orchestrator) abandon(ctx context.Context, w store.Wake, class string, counted int) {
	ctx = context.WithoutCancel(ctx)
	now := o.d.Clock.Now()
	_ = o.d.DB.Write(ctx, func(tx *store.Tx) error {
		if (w.Kind == KindCheck.Name || w.Kind == KindPlan.Name) && o.d.Active != nil {
			if err := o.checkGate(ctx, tx, w); err != nil {
				w.DeferReason = err.Error()
				return o.withdraw(ctx, tx, w)
			}
			if err := o.d.Active.Finish(ctx, tx, w, false); err != nil {
				return err
			}
		} else if err := o.advance(ctx, tx, w.Chat, w.RangeToSeq, now, false); err != nil {
			return err
		}
		if _, err := store.Update[store.Wake](ctx, tx, map[string]any{"state": StateAbandoned, "attempts_counted": counted, "ended_at": store.Ms(now), "end_reason": "WAKE_ABANDONED"},
			"wak_id = ?", w.ID); err != nil {
			return err
		}
		if !isActive(w.Kind) {
			if err := o.cover(ctx, tx, w); err != nil {
				return err
			}
		}
		return o.decide(ctx, tx, "wake", w.ID, "abandoned", "WAKE_ABANDONED", map[string]any{"class": class})
	})
}

// recordRuns 写入每段运行的记录（05 §8.2）。
func (o *Orchestrator) recordRuns(ctx context.Context, att string, res brain.Result) {
	RecordRuns(ctx, o.d.DB, att, res)
}

// RecordRuns 写入每段运行的记录（05 §8.2）。不属于聊天尝试的运行（积压概要）也用它。
func RecordRuns(ctx context.Context, db *store.DB, att string, res brain.Result) {
	ctx = context.WithoutCancel(ctx)
	err := db.Write(ctx, func(tx *store.Tx) error {
		for _, r := range res.Runs {
			prov := r.Provider
			if prov == "" {
				prov = res.Provider
			}
			if prov == "" {
				prov = "claude"
			}
			u, _ := json.Marshal(r.Usage)
			mb, me := jsonObj(r.ModelBase), jsonObj(r.ModelEnd)
			rj := r.ResultJSON
			if rj == nil {
				rj = json.RawMessage(`{}`)
			}
			if _, err := store.InsertIgnore(ctx, tx, &store.AttemptRun{AttID: att, RunNo: r.RunNo, Provider: prov, Kind: r.Kind, ClaudeSessionID: r.SessionID, Resumed: r.Resumed,
				StartedAt: r.StartedAt, EndedAt: r.EndedAt, ExitStatus: r.Exit, LocalStop: r.LocalStop, InitOK: r.InitOK, Delivered: r.Delivered, UsageKnown: r.UsageKnown,
				Result: rj, Usage: u, ModelUsageBase: mb, ModelUsageEnd: me, ErrorClass: string(r.ErrorClass), InvalidRule: r.InvalidRule, LogPath: r.LogPath}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		slog.Error("写入运行记录失败", "att", att, "err", err)
	}
}

// fixGateFor 是校正运行的条件（03 §5.1）：没有全局暂停；对应驱动仍是 healthy，或者 limited 并且这次尝试持有探测租约。
// 剩余时间、轮数和预留由 05 和账本检查。
func (o *Orchestrator) fixGateFor(ctx context.Context, provider, att string, kinds ...string) error {
	return o.fixGateBound(ctx, modelKey{provider: provider}, att, o.rt.Capabilities(provider), kinds...)
}

func (o *Orchestrator) fixGateBound(ctx context.Context, key modelKey, att string, caps brain.Capabilities, kinds ...string) error {
	if o.Paused(ctx) {
		return errors.New("WAKE_PAUSED")
	}
	provider := key.provider
	bs, err := o.brain.targetIn(ctx, o.d.DB, key)
	if err != nil {
		return err
	}
	// 持有租约要求尝试编号非空：回放等调用方传空串，不能和“没有租约”的空串相等（评审 R2）
	probe := bs.State == BrainLimited && att != "" && bs.ProbeAtt == att
	if bs.State != BrainHealthy && !probe {
		return errors.New("WAKE_BRAIN_DOWN")
	}
	// 概要后和复盘预留各自检查窗口，只有格式校正传入运行类型。
	if len(kinds) != 0 && o.d.Ledger != nil && caps.SupportsRateLimitWindow {
		p, err := o.d.Ledger.Pro(ctx, provider)
		if err != nil {
			return err
		}
		if probe {
			p.Rejected = false
			p.Utilization = min(p.Utilization, .75)
		}
		if brake(kinds[0], p) {
			return errors.New("WAKE_PRO_BRAKE")
		}
	}
	return nil
}

// Paused 表示全局暂停（/pause）生效中。读不到时按暂停处理。
func (o *Orchestrator) Paused(ctx context.Context) bool {
	p, ok, err := store.Get[store.Pause](ctx, o.d.DB, "id = 1")
	return err != nil || (ok && o.d.Clock.Now().Before(p.Until))
}

// FixGate 是校正运行的条件，给不经过编排器的调用方（回放）用；它们不持有探测租约，只有 healthy 能通过。
func (o *Orchestrator) FixGate(ctx context.Context) error {
	return o.fixGateFor(ctx, o.rt.Snapshot().Provider, "", "replay")
}

// FixGateFor 按指定驱动检查校正运行条件（供跨驱动回放使用）。
func (o *Orchestrator) FixGateFor(ctx context.Context, provider string) error {
	return o.fixGateFor(ctx, provider, "", "replay")
}

// ReflectionGate 由复盘预留事务独立检查 .75 阈值。
func (o *Orchestrator) ReflectionGate(ctx context.Context, provider string) error {
	return o.fixGateFor(ctx, provider, "")
}

// reportClass 按错误类别更新大脑状态（03 §8、05 §6.3、API-07），返回尝试的结果和延期时长。主运行和同驱动概要共享故障都走这里。
func (o *Orchestrator) reportClass(ctx context.Context, snap RuntimeSnapshot, class brain.ErrorClass, hintRetryAt time.Time) (outcome, string, time.Duration) {
	out, bstate, delay, _ := o.classOutcome(class)
	if bstate != "" {
		o.brain.reportBound(ctx, snap, class, hintRetryAt)
	}
	return out, bstate, delay
}

const maxAutoInlineImages = 6

// collectInlineImages 为原生视觉 API 驱动挑选最多 6 张应首轮直出附带的压缩图片：
// - 私聊：对方在本轮新消息中发出的图片（取最新最多 6 张）；
// - 群聊：仅触发消息（@她/引用她/点名她）及其所引用的消息中的图片（群里普通闲聊图仍按需走 view_image）。
func (o *Orchestrator) collectInlineImages(ctx context.Context, w store.Wake, triggers []int64, provider string, visionEnabled bool, known map[ctxbuild.MediaRefKey]store.StickerMatch) ([]brain.InlineImage, int64) {
	p := strings.ToLower(strings.TrimSpace(provider))
	if !visionEnabled || o.d.Media == nil || (!strings.HasPrefix(p, "api:") && p != "antigravity" && p != "agy") {
		return nil, 0
	}
	if w.RangeToSeq <= w.RangeFromSeq {
		return nil, 0
	}
	typ, _, err := core.ParseChat(w.Chat)
	if err != nil {
		return nil, 0
	}
	ms, err := store.List[store.Message](ctx, o.d.DB, "msg_seq DESC", 0,
		"chat = ? AND msg_seq > ? AND msg_seq <= ? AND kind = ?",
		string(w.Chat), w.RangeFromSeq, w.RangeToSeq, string(core.KindChat))
	if err != nil || len(ms) == 0 {
		return nil, 0
	}
	trigSet := make(map[int64]bool, len(triggers))
	for _, s := range triggers {
		trigSet[s] = true
	}

	var candMsgs []store.Message
	seenMsg := map[int64]bool{}
	addMsg := func(m store.Message) {
		if m.Seq == 0 || seenMsg[m.Seq] || m.Chat != w.Chat || m.Kind != core.KindChat || !m.RecalledAt.IsZero() {
			return
		}
		seenMsg[m.Seq] = true
		candMsgs = append(candMsgs, m)
	}
	for _, m := range ms {
		if m.FromSelf || !m.RecalledAt.IsZero() {
			continue
		}
		if typ == core.ChatPrivate {
			addMsg(m)
		} else if trigSet[m.Seq] {
			addMsg(m)
			if m.ReplyToSeq > 0 {
				if qm, ok, err := store.Get[store.Message](ctx, o.d.DB, "msg_seq = ?", m.ReplyToSeq); err == nil && ok {
					addMsg(qm)
				}
			}
		}
	}

	var refs []string
	for _, m := range candMsgs {
		for idx, seg := range m.Segments {
			if _, cached := known[ctxbuild.MediaRefKey{Seq: m.Seq, SegIdx: idx}]; cached || !media.IsImageCandidate(seg) {
				continue
			}
			refs = append(refs, fmt.Sprintf("m%d#%d", m.Seq, idx))
			if len(refs) >= maxAutoInlineImages {
				break
			}
		}
		if len(refs) >= maxAutoInlineImages {
			break
		}
	}
	if len(refs) == 0 {
		return nil, 0
	}

	var imgs []brain.InlineImage
	var totalTokens int64
	for _, ref := range refs {
		res, err := o.d.Media.View(ctx, media.ViewSpec{Chat: w.Chat, Ref: ref})
		if err != nil || res.Image == nil {
			continue
		}
		est := res.Image.EstTokens
		if est <= 0 {
			est = 200
		}
		imgs = append(imgs, brain.InlineImage{
			Ref:       ref,
			MsgSeq:    res.MsgSeq,
			MedID:     res.MedID,
			MIME:      res.Image.MIME,
			Data:      res.Image.Data,
			EstTokens: est,
		})
		totalTokens += est
	}
	return imgs, totalTokens
}

// buildAudience 构造本次尝试的记忆可见性受众（含 MR-01 按发送者分组的本批消息纯文本）。
func (o *Orchestrator) buildAudience(ctx context.Context, w store.Wake, sesID string, triggers []int64) visibility.Audience {
	kind := "group"
	if o.d.Identity.IsMaintainerChat(w.Chat) {
		kind = "maintainer"
	} else if typ, _, err := core.ParseChat(w.Chat); err == nil && typ == core.ChatPrivate {
		kind = "private"
	}
	speakerTexts := map[core.PersonKey]string{}
	var newMsgSeqs []int64
	var targets []core.PersonKey
	var count int
	if w.RangeToSeq > w.RangeFromSeq {
		if ms, err := store.List[store.Message](ctx, o.d.DB, "msg_seq", 0,
			"chat = ? AND msg_seq > ? AND msg_seq <= ? AND kind = ?",
			string(w.Chat), w.RangeFromSeq, w.RangeToSeq, string(core.KindChat)); err == nil {
			targets, count = visibility.ResolveTargetSpeakers(w.Chat, ms, triggers)
			for _, m := range ms {
				if m.FromSelf || !m.RecalledAt.IsZero() || m.Sender == "" {
					continue
				}
				newMsgSeqs = append(newMsgSeqs, m.Seq)
				txt := strings.TrimSpace(m.Text)
				if txt == "" {
					continue
				}
				if prev := speakerTexts[m.Sender]; prev != "" {
					speakerTexts[m.Sender] = prev + " " + txt
				} else {
					speakerTexts[m.Sender] = txt
				}
			}
		}
	}
	return visibility.Audience{
		Chat:              w.Chat,
		Kind:              kind,
		SessionID:         sesID,
		SpeakerTexts:      speakerTexts,
		TargetSpeakers:    targets,
		SpeakerCount:      count,
		VisibleNewMsgSeqs: newMsgSeqs,
	}
}

// jsonObj 序列化为 JSON 对象；空值写成 {}（列不允许为空）。
func jsonObj(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return json.RawMessage(`{}`)
	}
	return b
}
