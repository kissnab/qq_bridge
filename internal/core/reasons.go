package core

import (
	"fmt"
	"sort"
	"sync"
)

// ReasonCode 是原因码。所有原因码都在这里登记；写入未登记的原因码时，
// store 拒绝写入，测试会失败（00 §7.2）。
type ReasonCode string

type reasonInfo struct {
	Module string
	Desc   string
}

var (
	reasonsMu sync.RWMutex
	reasons   = map[ReasonCode]reasonInfo{}
)

func reg(module string, pairs ...string) {
	if len(pairs)%2 != 0 {
		panic("reg: 参数必须成对")
	}
	reasonsMu.Lock()
	defer reasonsMu.Unlock()
	for i := 0; i < len(pairs); i += 2 {
		c := ReasonCode(pairs[i])
		if _, dup := reasons[c]; dup {
			panic("重复登记的原因码：" + pairs[i])
		}
		reasons[c] = reasonInfo{Module: module, Desc: pairs[i+1]}
	}
}

// ValidReason 判断原因码是否已登记。
func ValidReason(c ReasonCode) bool {
	reasonsMu.RLock()
	defer reasonsMu.RUnlock()
	_, ok := reasons[c]
	return ok
}

// MustReason 在原因码未登记时 panic，用于常量定义处的自检。
func MustReason(c ReasonCode) ReasonCode {
	if !ValidReason(c) {
		panic(fmt.Sprintf("未登记的原因码：%s", c))
	}
	return c
}

// ReasonDesc 返回原因码的中文说明。
func ReasonDesc(c ReasonCode) string {
	reasonsMu.RLock()
	defer reasonsMu.RUnlock()
	return reasons[c].Desc
}

// AllReasons 按编码排序返回所有登记的原因码。
func AllReasons() []ReasonCode {
	reasonsMu.RLock()
	defer reasonsMu.RUnlock()
	out := make([]ReasonCode, 0, len(reasons))
	for c := range reasons {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func init() {
	// 01 §10
	reg("01",
		"CHANNEL_ONLINE", "连接建立",
		"CHANNEL_DOWN", "连接断开",
		"CHANNEL_AUTH_FAILED", "OneBot 令牌错误（第一条响应 retcode=1403）",
		"CHANNEL_WRONG_ACCOUNT", "登录的账号不是配置中的账号",
		"CHANNEL_ACCOUNT_OFFLINE", "收到 bot_offline",
		"INGEST_FRAME_TOO_LARGE", "帧过大",
		"INGEST_DECODE_FAILED", "无法解析",
		"INGEST_NOT_ADMITTED", "会话未准入",
		"INGEST_TEMP_SESSION", "群临时会话",
		"INGEST_ANONYMOUS", "匿名消息",
		"INGEST_DUPLICATE", "重复，只补齐",
		"INGEST_STORE_FAILED", "写库失败",
		"INGEST_COMMAND", "分流给 12",
		"INGEST_SAMPLE", "分流给 11",
		"TRUNCATED", "单条文字超长，已截断",
		"SEGMENTS_LIMITED", "消息段过多",
		"IMAGE_LIMITED", "图片过多",
		"FORWARD_LIMITED", "转发节点过多或嵌套",
		"FORWARD_UNAVAILABLE", "转发无法展开",
		"BACKFILL_DONE", "补齐完成",
		"BACKFILL_INCOMPLETE", "补齐达到上限，记缺口",
		"BACKFILL_FAILED", "补齐中途失败",
		"BACKFILL_RESYNC", "写库失败后单独补齐",
		"BACKFILL_STALE_EPOCH", "补齐期间会话准入状态变化，结果作废",
		"CHAT_LEFT", "被踢、退群、被删好友",
		"CHAT_DEACTIVATED", "会话停用",
		"CHAT_ACTIVATED", "会话准入",
		"MSG_ENRICHED", "引用或转发的内容补全",
		"MSG_RECALLED", "消息被撤回",
		"NOTICE_IGNORED", "其他通知，只计数",
		"REQUEST_RECEIVED", "好友申请或进群邀请（P1 只记录）",
	)
	// 06（系统消息部分）
	reg("06",
		"SEND_SENT", "已发出",
		"SEND_FAILED_NOT_MEMBER", "已不在群里",
		"SEND_FAILED_NOT_FRIEND", "不是好友",
		"SEND_FAILED_MUTED", "被禁言",
		"SEND_FAILED_REJECTED", "内容被拒",
		"SEND_FAILED_OTHER", "其他明确失败",
		"SEND_RATE_LIMITED", "频率限制",
		"SEND_UNKNOWN", "不确定是否发出",
		"SEND_CONFIRMED_LATE", "等待结束后按平台 ID 确认",
		"SEND_EXPIRED", "作废",
		"SEND_EMPTY", "整理后为空",
		"SEND_CHAT_INACTIVE", "会话已停用或已退出，取消",
		"SEND_CHANNEL_DOWN", "通道不可用",
		"SEND_ECHO_LINKED", "回声按平台 ID 关联到待发消息",
		"SEND_ECHO_UNLINKED", "回声没有对应的待发消息",
		"SEND_SYSTEM_SUSPECT", "维护者私聊中无法关联、可能是系统回声的消息",
		"SEND_SUSPECT_RELEASED", "可靠证据后解除隔离",
	)
	// 12 §12
	reg("12",
		"OPS_COMMAND", "执行命令",
		"OPS_COMMAND_DENIED", "非维护者或入口不允许",
		"OPS_COMMAND_FAILED", "命令执行出错",
		"OPS_CONFIRM_REQUIRED", "需要确认",
		"OPS_CONFIRM_EXPIRED", "确认码过期",
		"ALERT_OPENED", "告警打开",
		"ALERT_RESOLVED", "告警解决",
		"ALERT_REMINDED", "告警再次提醒",
		"ALERT_ACKED", "告警不再提醒",
		"DOCTOR_FAILED", "自检失败",
		"DOCTOR_WARN", "自检警告",
	)
}
