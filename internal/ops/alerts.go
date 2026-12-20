// Package ops 是维护模块（12）：命令、告警、运行状态、本机控制接口。它不经过模型（概要设计 §3.14）。
package ops

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// Notifier 发送系统消息（06 §2.1）。
type Notifier interface {
	SendSystem(ctx context.Context, text string) (string, error)
}

// Alerter 管理告警的去重和生命周期（12 §3）。告警文字只有类型、编号、原因码和建议的操作，不含聊天内容。
type Alerter struct {
	db    *store.DB
	notif Notifier
	clock core.Clock
	log   *slog.Logger
}

// NewAlerter 创建 Alerter。
func NewAlerter(db *store.DB, n Notifier, clock core.Clock, log *slog.Logger) *Alerter {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Alerter{db: db, notif: n, clock: clock, log: log.With("module", "12")}
}

// alertText 是每种告警的说明和建议操作。
var alertText = map[string]string{
	"channel_auth_failed":     "OneBot 令牌错误。检查 .env 中的 ONEBOT_TOKEN 与 NapCat 配置是否一致",
	"channel_wrong_account":   "NapCat 登录的不是她的账号。确认登录的 QQ 号后重新扫码",
	"channel_account_offline": "QQ 账号离线（登录失效或协议断连）。若使用 LLBot 且网络已恢复仍未上线，可先重启 llbot 容器尝试免扫码恢复；仍无效再等待片刻后重新扫码",
	"channel_down":            "与 OneBot 后端（NapCat/LLBot）的连接已断开超过 5 分钟",
	"chat_left":               "她被移出了一个群或被删除好友，会话已标为 left",
	"request":                 "有新的好友申请或进群邀请。P1 请在手机上处理",
	"brain_config_error":      "大脑配置错误，需要模型的唤醒都已暂停。修复后重启 bridge。如果原因是基础身份文件不存在，说明还没有放入确认过的身份",
	"brain_auth_failed":       "订阅令牌失效。在 WSL 中运行 claude setup-token，再用 deploy/install.sh --update-token 更新",
	"brain_limited":           "Pro 额度被服务端拒绝，到重置时间后会自动探测一次",
	"brain_proxy_down":        "代理不可达，需要模型的唤醒已暂停；代理恢复后自动恢复",
	"brain_gateway_down":      "工具网关不可用，需要模型的唤醒已暂停",
	"token_expiring":          "订阅令牌快到期了（有效期一年，从填入日期算）。在 WSL 中运行 claude setup-token，再用 deploy/install.sh --update-token 更新",
	"relations_invalid":       "关系网文件无效，已按不存在处理；如果这个人带入过某个会话，那个会话会重建。用 ./ctl relations check 查看原因",
	"digest_disabled":         "积压概要已停用到下次重启（它自己的运行配置有问题，例如模型名无效）。聊天不受影响，只是积压时她看不到前文概要",
	"websearch_down":          "网页搜索连续 1 小时都失败。检查 websearch 容器（docker compose logs websearch）和代理；其他功能不受影响",
	"token_issued_unknown":    ".env 中没有 CLAUDE_TOKEN_ISSUED_AT，无法提醒续期。用 deploy/install.sh --update-token 更新令牌时会写入",
}

// Open 打开或累加一条告警。新打开时通知一次（12 §3.1）。
func (a *Alerter) Open(ctx context.Context, typ, key, level string, detail map[string]any) {
	now := a.clock.Now()
	var al store.Alert
	var isNew bool
	err := a.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		al, isNew, err = tx.OpenAlert(ctx, typ, key, level, detail, now)
		if err != nil || !isNew {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "12", SubjectType: "alert", SubjectID: al.ID, Outcome: "opened", Reason: "ALERT_OPENED",
			Detail: map[string]any{"type": typ}})
	})
	if err != nil {
		a.log.Error("写入告警失败", "type", typ, "err", err)
		return
	}
	if !isNew {
		return
	}
	a.log.Warn("告警", "type", typ, "alert", al.ID)
	if typ == "approval" {
		a.notify(ctx, al, fmt.Sprintf("%s %s 待审 %d /pending", detail["apv_id"], detail["kind"], detail["pending"]))
		return
	}
	a.notify(ctx, al, fmt.Sprintf("[告警] %s\n%s\n编号 %s%s", typ, alertText[typ], al.ID, detailLine(detail)))
}

// Resolve 解决同键的告警，解决时通知一次。
func (a *Alerter) Resolve(ctx context.Context, key string) {
	now := a.clock.Now()
	var al store.Alert
	var ok bool
	err := a.db.Write(ctx, func(tx *store.Tx) error {
		var err error
		al, ok, err = tx.ResolveAlert(ctx, key, now)
		if err != nil || !ok {
			return err
		}
		return tx.InsertDecision(ctx, store.Decision{At: now, Module: "12", SubjectType: "alert", SubjectID: al.ID, Outcome: "resolved", Reason: "ALERT_RESOLVED"})
	})
	if err != nil || !ok {
		return
	}
	a.notify(ctx, al, fmt.Sprintf("[已恢复] %s（%s，共 %d 次）", al.Type, al.ID, al.Count))
}

func (a *Alerter) notify(ctx context.Context, al store.Alert, text string) {
	if core.QQForbidden(ctx) || a.notif == nil {
		return
	}
	if _, err := a.notif.SendSystem(ctx, text); err != nil {
		a.log.Error("发送告警失败", "alert", al.ID, "err", err)
		return
	}
	_ = a.db.Write(ctx, func(tx *store.Tx) error { return tx.MarkAlertNotified(ctx, al.ID, a.clock.Now()) })
}

// detailLine 只输出编号类的细节（会话键、原因码），不输出任何正文。
func detailLine(d map[string]any) string {
	if len(d) == 0 {
		return ""
	}
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "\n%s：%v", k, d[k])
	}
	return b.String()
}
