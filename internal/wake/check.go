package wake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// 认证检查（05 §6.4）[初始值]。
const (
	CheckPerDay   = 10
	checkTimeout  = 60 * time.Second
	checkPrompt   = "只回复 OK"
	checkSystem   = "这是一次连通检查。"
	checkEstInput = 1000
)

// CheckRefused 是没有调用模型的原因，原样回复给维护者。
type CheckRefused struct{ Msg string }

func (e CheckRefused) Error() string { return e.Msg }

// CheckStart 是准入的结果：Run 执行检查并收尾。
type CheckStart struct {
	driver brain.Driver
	rev int64
	release func()
	o        *Orchestrator
	att      string
	provider string
	gen      int64
	model    string
	ver      int64
	from     string
	tracker  *usage.Tracker
}

// StartCheck 是 /check 的准入（05 §6.4）：四个条件在同一个写事务中检查并生效，任何一项不满足整个事务回滚。
// 不满足时返回 CheckRefused。
func (o *Orchestrator) StartCheck(ctx context.Context, args ...string) (*CheckStart, error) {
	if o.d.Ledger == nil {
		return nil, CheckRefused{"没有用量账本，不能检查"}
	}
	c := &CheckStart{o: o, att: core.NewID("att")}
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		snap, err := o.rt.SnapshotTx(ctx, tx)
		if err != nil {
			return err
		}
		if len(args) > 2 {
			return CheckRefused{"用法 /check [provider [model]]"}
		}
		if len(args) > 0 {
			snap.Provider = normalizeProvider(args[0])
			prof, ok := snap.Config().BrainProfileFor(snap.Provider)
			if !ok {
				return CheckRefused{"未知连接"}
			}
			snap.ModelCheck, snap.ModelChat = prof.ModelCheck, prof.ModelChat
			if len(args) == 2 {
				if strings.TrimSpace(args[1]) == "" || strings.HasPrefix(args[1], "-") || strings.ContainsAny(args[1], "\r\n\x00") {
					return CheckRefused{"模型 ID 无效"}
				}
				snap.ModelCheck = args[1]
			}
		} else if snap.Config().Brain.Roles.IsExplicit() {
			role := snap.ResolvedRoles["healthcheck"]
			snap.Provider, snap.ModelCheck = role.Provider, role.Model
		}
		c.driver, c.rev = snap.Driver(snap.Provider), snap.Revision(snap.Provider)
		if o.rt.reg != nil && c.driver == nil {
			return CheckRefused{"驱动未注册 " + snap.Provider}
		}
		if snap.ModelCheck == "" && snap.ModelChat == "" {
			return CheckRefused{"请指定检测模型"}
		}
		bs, err := o.brain.effectiveIn(ctx, tx, snap.Provider)
		if err != nil {
			return err
		}
		if bs.State != BrainHealthy && bs.State != BrainAuthFailed {
			return CheckRefused{fmt.Sprintf("大脑状态是 %s（%s），不调用模型。%s", bs.State, bs.Reason, refuseHint(bs.State))}
		}
		if snap.Capabilities(snap.Provider).SupportsRateLimitWindow {
			pro, err := o.d.Ledger.ProIn(ctx, tx, snap.Provider)
			if err != nil {
				return err
			}
			if pro.Rejected || usage.Tier(pro.Utilization) >= 0.9 {
				return CheckRefused{fmt.Sprintf("Pro 使用率 %.0f%%%s，不调用模型", pro.Utilization*100, map[bool]string{true: "，有窗口被拒绝", false: ""}[pro.Rejected])}
			}
		}
		if bs.ProbeAtt != "" || bs.CheckAtt != "" || o.brain.IsDigestProbing(snap.Provider) {
			return CheckRefused{"已有检查或探测在进行"}
		}
		n, err := o.d.Ledger.CountToday(ctx, tx, usage.ScopeMaintenance)
		if err != nil {
			return err
		}
		if n >= CheckPerDay {
			return CheckRefused{fmt.Sprintf("今天已经检查了 %d 次，上限 %d 次", n, CheckPerDay)}
		}
		c.tracker, err = o.d.Ledger.BeginTxFor(ctx, tx, snap.Provider, c.att, usage.ScopeMaintenance, checkEstInput, true)
		var ins *usage.ErrInsufficient
		if errors.As(err, &ins) {
			return CheckRefused{"维护额度不足，不调用模型"}
		}
		if err != nil {
			return err
		}
		if _, found, err := store.Get[store.BrainProviderState](ctx, tx, "provider = ?", snap.Provider); err != nil {
			return err
		} else if !found { // 从未出过故障，还没有这一行
			if err := store.Insert(ctx, tx, &store.BrainProviderState{Provider: snap.Provider, State: BrainHealthy, Since: o.d.Clock.Now()}); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{"check_att": c.att}, "provider = ?", snap.Provider); err != nil {
			return err
		}
		model := snap.ModelCheck
		if model == "" {
			model = snap.ModelChat
		}
		c.provider, c.gen, c.model = snap.Provider, snap.Gen, model
		c.tracker.WindowFence = snap.WindowFence(c.provider)
		c.release = snap.retain(c.provider)
		c.ver, c.from = bs.Ver, bs.State
		now := o.d.Clock.Now()
		if err := store.Insert(ctx, tx, &store.Attempt{ID: c.att, Provider: c.provider, State: "running", Delivery: "none", Model: c.model, SessionDecision: "check", StartedAt: now}); err != nil {
			return err
		}
		return o.decide(ctx, tx, "attempt", c.att, "check", "AUTH_CHECK_STARTED", map[string]any{"provider": c.provider, "gen": c.gen, "state": bs.State})
	})
	if err != nil {
		if c.release != nil {
			c.release()
		}
		return nil, err
	}
	return c, nil
}

func refuseHint(state string) string {
	switch state {
	case BrainLimited:
		return "额度恢复由到期后的探测负责（03 §4.3）"
	case BrainProxyDown:
		return "代理恢复后会自动恢复"
	case BrainConfigError:
		return "修复配置后重启 bridge"
	case BrainGatewayDown:
		return "工具网关恢复后再试"
	}
	return ""
}

// Run 执行检查，并在所有退出路径上收尾（05 §6.4）：清空 check_att（比较后更新），结算，按结果更新大脑状态。返回给维护者的文字。
func (c *CheckStart) Run(ctx context.Context) string {
	defer c.release()
	o := c.o
	var res brain.Result
	done := false
	defer func() {
		if !done { // panic 或其他没有走到收尾的路径
			c.finish(ctx, brain.Result{ErrorClass: brain.ErrCrash})
		}
	}()
	res = o.d.Brain.Run(ctx, brain.RunSpec{Driver: c.driver, Wak: "check", Att: c.att, Provider: c.provider, Model: c.model, SystemPrompt: []byte(checkSystem), Prompt: []byte(checkPrompt),
		Deadline: o.d.Clock.Now().Add(checkTimeout), MaxTurns: 1, Usage: c.tracker, Raw: true, NoPersist: true,
		BeforeDeliver: func(ctx context.Context, run int) error {
			return o.d.DB.Write(ctx, func(tx *store.Tx) error {
				_, err := store.Update[store.Attempt](ctx, tx, map[string]any{"delivery": "intended"}, "att_id = ? AND delivery = ?", c.att, "none")
				return err
			})
		}})
	if errors.Is(ctx.Err(), context.Canceled) && !res.OK {
		res.ErrorClass = "shutdown"
	}
	done = true
	return c.finish(ctx, res)
}

func (c *CheckStart) finish(ctx context.Context, res brain.Result) string {
	o := c.o
	ctx = context.WithoutCancel(ctx)
	o.recordRuns(ctx, c.att, res)
	_ = c.tracker.Settle(ctx)
	now := o.d.Clock.Now()
	class := res.ErrorClass
	var msg string
	recovered := false
	recoveredTo := ""
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		state, reason := "succeeded", core.ReasonCode("AUTH_CHECK_OK")
		if !res.OK {
			state, reason = "failed", "AUTH_CHECK_FAILED"
		}
		if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": state, "error_class": string(class), "ended_at": store.Ms(now)}, "att_id = ?", c.att); err != nil {
			return err
		}
		released, err := store.Update[store.BrainProviderState](ctx, tx, map[string]any{"check_att": ""}, "provider = ? AND check_att = ?", c.provider, c.att)
		if err != nil {
			return err
		}
		curSnap, err := o.rt.SnapshotTx(ctx, tx)
		if err != nil {
			return err
		}
		if released != 1 || curSnap.Gen != c.gen || curSnap.Revision(c.provider) != c.rev {
			return o.decide(ctx, tx, "attempt", c.att, state, reason, map[string]any{"fenced": true})
		}
		if res.OK {
			if c.from == BrainAuthFailed {
				ok, err := o.brain.RecoverProvider(ctx, tx, c.provider, BrainAuthFailed, c.ver)
				if err != nil {
					return err
				}
				recovered = ok
				if ok {
					if ps, err := o.brain.getProvider(ctx, tx, c.provider); err == nil {
						recoveredTo = ps.State
					}
				}
			}
		} else if class != "shutdown" {
			_, bstate, _, retryAt := o.classOutcome(class)
			switch {
			case bstate == BrainGatewayDown:
				if err := o.brain.ReportShared(ctx, tx, bstate, string(class)); err != nil {
					return err
				}
			case bstate == BrainLimited:
				retryAt = o.brain.resolveLimitedRetryAtTx(ctx, tx, c.provider, res.RetryAt)
				if err := o.brain.ReportLimitedProvider(ctx, tx, c.provider, string(class), retryAt); err != nil {
					return err
				}
			case bstate != "":
				if err := o.brain.ReportProvider(ctx, tx, c.provider, bstate, string(class), retryAt); err != nil {
					return err
				}
			}
		}
		return o.decide(ctx, tx, "attempt", c.att, state, reason, map[string]any{"provider": c.provider, "class": string(class), "recovered": recovered})
	})
	if err != nil {
		o.d.Log.Error("认证检查收尾失败", "att", c.att, "err", err)
	}
	switch {
	case res.OK && recovered && recoveredTo == BrainLimited:
		msg = "检查通过，令牌可用。大脑已从 auth_failed 恢复为 limited（存在限额窗口）"
	case res.OK && recovered:
		msg = "检查通过，令牌可用。大脑已从 auth_failed 恢复为 healthy"
	case res.OK && c.from == BrainAuthFailed:
		msg = "检查通过，令牌可用。但大脑状态在检查期间被改为别的故障，没有恢复，发 /status 查看"
	case res.OK:
		msg = "检查通过，令牌可用"
	case class == "shutdown":
		msg = "检查被中断（bridge 正在停止），没有结论"
	default:
		msg = "检查失败：" + string(class) + checkHint(c.provider, class)
	}
	return msg + "（" + c.Target() + "，" + c.att + "）"
}

func (c *CheckStart) Target() string {
	return c.provider + ", " + c.model
}

func checkHint(provider string, c brain.ErrorClass) string {
	switch c {
	case brain.ErrAuth:
		if provider == "antigravity" {
			return "。认证失效，请重新登录 Antigravity CLI"
		}
		if len(provider) > 4 && provider[:4] == "api:" {
			return "。API Key 认证失败，请检查 .env 中对应密钥配置"
		}
		return "。令牌失效，在 WSL 中运行 claude setup-token，再用 deploy/install.sh --update-token 更新"
	case brain.ErrRateLimited:
		return "。额度被拒绝，到重置时间后会自动探测"
	case brain.ErrProxyUnavailable:
		return "。代理不可达"
	}
	return ""
}
