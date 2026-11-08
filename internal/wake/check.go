package wake

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kissnab/claude_bridge/internal/brain"
	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/usage"
)

// 认证检查（05 §6.4）[初始值]。
const (
	CheckPerDay   = 10
	checkModel    = "claude-haiku-5-5"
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
	o       *Orchestrator
	att     string
	ver     int64
	from    string
	tracker *usage.Tracker
}

// StartCheck 是 /check 的准入（05 §6.4）：四个条件在同一个写事务中检查并生效，任何一项不满足整个事务回滚。
// 不满足时返回 CheckRefused。
func (o *Orchestrator) StartCheck(ctx context.Context) (*CheckStart, error) {
	if o.d.Ledger == nil {
		return nil, CheckRefused{"没有用量账本，不能检查"}
	}
	c := &CheckStart{o: o, att: core.NewID("att")}
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		bs, err := o.brain.get(ctx, tx)
		if err != nil {
			return err
		}
		if bs.State != BrainHealthy && bs.State != BrainAuthFailed {
			return CheckRefused{fmt.Sprintf("大脑状态是 %s（%s），不调用模型。%s", bs.State, bs.Reason, refuseHint(bs.State))}
		}
		pro, err := o.d.Ledger.ProIn(ctx, tx)
		if err != nil {
			return err
		}
		if pro.Rejected || usage.Tier(pro.Utilization) >= 0.9 {
			return CheckRefused{fmt.Sprintf("Pro 使用率 %.0f%%%s，不调用模型", pro.Utilization*100, map[bool]string{true: "，有窗口被拒绝", false: ""}[pro.Rejected])}
		}
		if bs.ProbeAtt != "" || bs.CheckAtt != "" {
			return CheckRefused{"已有检查或探测在进行"}
		}
		n, err := o.d.Ledger.CountToday(ctx, tx, usage.ScopeMaintenance)
		if err != nil {
			return err
		}
		if n >= CheckPerDay {
			return CheckRefused{fmt.Sprintf("今天已经检查了 %d 次，上限 %d 次", n, CheckPerDay)}
		}
		c.tracker, err = o.d.Ledger.BeginTx(ctx, tx, c.att, usage.ScopeMaintenance, checkEstInput, true)
		var ins *usage.ErrInsufficient
		if errors.As(err, &ins) {
			return CheckRefused{"维护额度不足，不调用模型"}
		}
		if err != nil {
			return err
		}
		if _, found, err := store.Get[store.BrainState](ctx, tx, "id = 1"); err != nil {
			return err
		} else if !found { // 从未出过故障，还没有这一行
			if err := store.Insert(ctx, tx, &store.BrainState{ID: 1, State: BrainHealthy, Since: o.d.Clock.Now()}); err != nil {
				return err
			}
		}
		if _, err := store.Update[store.BrainState](ctx, tx, map[string]any{"check_att": c.att}, "id = 1"); err != nil {
			return err
		}
		c.ver, c.from = bs.Ver, bs.State
		now := o.d.Clock.Now()
		if err := store.Insert(ctx, tx, &store.Attempt{ID: c.att, State: "running", Delivery: "none", Model: checkModel, SessionDecision: "check", StartedAt: now}); err != nil {
			return err
		}
		return o.decide(ctx, tx, "attempt", c.att, "check", "AUTH_CHECK_STARTED", map[string]any{"state": bs.State})
	})
	if err != nil {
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
	o := c.o
	var res brain.Result
	done := false
	defer func() {
		if !done { // panic 或其他没有走到收尾的路径
			c.finish(ctx, brain.Result{ErrorClass: brain.ErrCrash})
		}
	}()
	res = o.d.Brain.Run(ctx, brain.RunSpec{Wak: "check", Att: c.att, Model: checkModel, SystemPrompt: []byte(checkSystem), Prompt: []byte(checkPrompt),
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
	delivered := false
	for _, r := range res.Runs {
		delivered = delivered || r.Delivered
	}
	unknown := delivered && (len(res.Runs) == 0 || res.Runs[len(res.Runs)-1].ResultJSON == nil)
	_ = c.tracker.Settle(ctx, unknown)
	now := o.d.Clock.Now()
	class := res.ErrorClass
	var msg string
	recovered := false
	err := o.d.DB.Write(ctx, func(tx *store.Tx) error {
		state, reason := "succeeded", core.ReasonCode("AUTH_CHECK_OK")
		if !res.OK {
			state, reason = "failed", "AUTH_CHECK_FAILED"
		}
		if _, err := store.Update[store.Attempt](ctx, tx, map[string]any{"state": state, "error_class": string(class), "ended_at": store.Ms(now)}, "att_id = ?", c.att); err != nil {
			return err
		}
		if _, err := store.Update[store.BrainState](ctx, tx, map[string]any{"check_att": ""}, "id = 1 AND check_att = ?", c.att); err != nil {
			return err
		}
		if res.OK {
			if c.from == BrainAuthFailed {
				ok, err := o.brain.Recover(ctx, tx, BrainAuthFailed, c.ver)
				if err != nil {
					return err
				}
				recovered = ok
			}
		} else if class != "shutdown" {
			_, bstate, _, retryAt := o.classOutcome(class)
			switch {
			case bstate == BrainLimited:
				if p, err := o.d.Ledger.ProIn(ctx, tx); err == nil {
					retryAt = p.RetryAt
				}
				if err := o.brain.ReportLimited(ctx, tx, string(class), retryAt); err != nil {
					return err
				}
			case bstate != "":
				if err := o.brain.Report(ctx, tx, bstate, string(class), retryAt); err != nil {
					return err
				}
			}
		}
		return o.decide(ctx, tx, "attempt", c.att, state, reason, map[string]any{"class": string(class), "recovered": recovered})
	})
	if err != nil {
		o.d.Log.Error("认证检查收尾失败", "att", c.att, "err", err)
	}
	switch {
	case res.OK && recovered:
		msg = "检查通过，令牌可用。大脑已从 auth_failed 恢复为 healthy"
	case res.OK && c.from == BrainAuthFailed:
		msg = "检查通过，令牌可用。但大脑状态在检查期间被改为别的故障，没有恢复，发 /status 查看"
	case res.OK:
		msg = "检查通过，令牌可用"
	case class == "shutdown":
		msg = "检查被中断（bridge 正在停止），没有结论"
	default:
		msg = "检查失败：" + string(class) + checkHint(class)
	}
	return msg + "（" + c.att + "）"
}

func checkHint(c brain.ErrorClass) string {
	switch c {
	case brain.ErrAuth:
		return "。令牌失效，在 WSL 中运行 claude setup-token，再用 deploy/install.sh --update-token 更新"
	case brain.ErrRateLimited:
		return "。Pro 额度被拒绝，到重置时间后会自动探测"
	case brain.ErrProxyUnavailable:
		return "。代理不可达"
	}
	return ""
}
