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
	reg("10",
		"MEDIA_NOT_FOUND", "没有找到可查看的媒体",
		"MEDIA_NOT_VISIBLE", "当前会话不可查看该媒体",
		"MEDIA_PENDING", "媒体正在保存",
		"MEDIA_EXPIRED", "媒体已过期清理",
		"MEDIA_UNAVAILABLE", "媒体暂时无法查看",
		"MEDIA_FILE_MISSING", "媒体文件已丢失",
		"MEDIA_DECODE_LIMIT", "媒体体积或解码尺寸超过上限",
		"MEDIA_ENCODE_TOO_LARGE", "媒体压缩后仍超过上限",
	)
	reg("05",
		"FETCH_CACHED", "网页读取命中缓存",
		"FETCH_BLOCKED", "网页地址被安全策略拦截",
		"FETCH_DAILY_LIMIT", "网页读取达到每日上限",
		"FETCH_FAILED", "网页读取失败",
	)
	reg("14",
		"CHECK_NO_NEW_MSG", "无合格新消息",
		"CHECK_MUTED", "会话静音",
		"CHECK_EPOCH_STALE", "准入代次失效",
		"CHECK_QUIET_HOURS", "睡眠期推迟查看",
		"CHECK_COOLDOWN", "冷却或待发送期间推迟巡群",
		"CHECK_BRAIN_DOWN", "大脑不可用或限流刹车推迟巡群",
		"CHECK_DAILY_LIMIT", "查看次数达上限",
		"CHECK_BUDGET_LIMIT", "查看额度不足",
		"CHECK_GUARANTEE_USED", "已使用保底查看",
		"CHECK_GUARANTEE_DEFERRED", "延期保底查看",
		"CHECK_READONLY_THROTTLED", "主动发言已达上限，巡群降频只读",
		"ATTENTION_CLAMPED", "注意力间隔已限幅",
		"ACTIVE_SEND_DISABLED", "主动发送已关闭",
		"ACTIVE_SEND_DAILY_LIMIT", "主动发送次数已达日限",
		"ACTIVE_SEND_COOLDOWN", "主动发送处于冷却期",
		"ACTIVE_SEND_QUIET_HOURS", "静默时段禁止主动发送",
		"ACTIVE_SEND_NO_REPLY_PAUSED", "对方连续未回已暂停主动联系",
		"WAKE_QUIET_HOURS", "睡眠期推迟唤醒",
		"WAKE_PRO_BRAKE", "Pro使用率刹车",
		"BUDGET_PRIORITY_RESERVED", "余额已为高优先级任务预留",
		"PLAN_TARGET_FORBIDDEN", "禁止计划目标",
		"PLAN_LIMIT_REACHED", "计划数量达上限",
		"PLAN_NOTE_WITHHELD", "隐去计划备注",
		"PLAN_EXPIRED", "计划过期",
		"PLAN_INVALIDATED", "计划失效",
		"PLAN_SUPERSEDED", "计划被替代",
		"PLAN_CANCELLED", "取消计划",
		"PLAN_SKIPPED", "放弃计划",
		"PLAN_RATE_LIMITED", "计划限流",
		"PLAN_MERGED", "合并计划",
		"PLAN_NO_REPLY_PAUSED", "连续未回复暂停计划",
		"FREE_TIME_MISSED", "错过自由时间",
		"FREE_TIME_EGRESS_BLOCKED", "自由时间禁止外发",
		"APPROVAL_CREATED", "创建审核单",
		"APPROVAL_DUPLICATE", "重复申请",
		"APPROVAL_STALE_CONFIRM", "过期确认",
		"APPROVAL_CAPACITY_LIMIT", "群容量已满",
		"APPROVAL_APPROVED", "同意申请",
		"APPROVAL_REJECTED", "拒绝申请",
		"APPROVAL_EXPIRED", "申请过期",
		"APPROVAL_UNKNOWN", "审核结果未知",
		"APPROVAL_VERIFY_DEFERRED", "延期核实审核结果",
		"APPROVAL_FLAG_INVALID", "申请凭据无效",
	)
	reg("08",
		"FAMILIARITY_EVOLVED", "复盘受控调整人员熟悉度",
		"FAMILIARITY_LOCKED", "人员熟悉度已被维护者锁定",
		"FAMILIARITY_THRESHOLD_UNMET", "升级熟悉度未达到跨天互动门槛",
		"FAMILIARITY_STEP_LIMIT", "单次熟悉度调整超出步长或轮次上限",
		"EPISODE_MEM_EXTRACTED", "单会话摘要顺带沉淀日常记忆",
		"EPISODE_MEM_SKIPPED", "单会话摘要记忆候选无效已跳过",
		"EPISODE_TOO_SHORT", "会话过短",
		"EPISODE_PARTIAL_NO_EXCERPT", "旧清单缺少交付片段",
		"EPISODE_FAILED", "会话摘要失败",
		"REFLECT_DEFERRED_BRAKE", "暂停或 Pro 刹车推迟复盘",
		"REFLECT_DEFERRED_BRAIN_DOWN", "大脑未就绪或暂不可用推迟复盘",
		"REFLECT_FAILED", "复盘失败",
		"REFLECT_OUTCOME", "复盘成果审计",
		"HIST_AFTER_CUTOFF", "超出复盘截止位置",
		"SELF_DOC_PRIVATE_SOURCE_FORBIDDEN", "自我认知来源未全局授权",
		"LARGE_DIFF", "自我认知变化过大",
		"PII_QQ_DETECTED", "自我认知包含 QQ 号",
		"SUSPICIOUS_INJECTION", "疑似指令注入",
	)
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
		"SEND_FAILED_MEDIA", "图片类的明确失败",
		"SEND_RATE_LIMITED", "频率限制",
		"SEND_UNKNOWN", "不确定是否发出",
		"SEND_UNKNOWN_CANDIDATE", "不确定，但有正文相同的候选回声",
		"SEND_CONFIRMED_LATE", "等待结束后按平台 ID 确认",
		"SEND_EXPIRED", "作废",
		"SEND_EMPTY", "整理后为空",
		"SEND_CHAT_INACTIVE", "会话已停用或已退出，取消",
		"SEND_CHANNEL_DOWN", "通道不可用",
		"SEND_ECHO_LINKED", "回声按平台 ID 关联到待发消息",
		"SEND_ECHO_UNLINKED", "回声没有对应的待发消息",
		"SEND_SYSTEM_SUSPECT", "维护者私聊中无法关联、可能是系统回声的消息",
		"SEND_SUSPECT_RELEASED", "可靠证据后解除隔离",
		"SEND_DEP_CANCELLED", "依赖的消息没有送达，取消",
		"SEND_BLOCKED_LEAK", "最后的泄漏检查命中",
		"STICKER_SAVED", "表情包已收藏",
		"STICKER_DELETED", "表情包已删除",
		"STICKER_NOT_FOUND", "表情包不存在或不可用",
		"STICKER_LIMITED", "表情包未启用或超限",
		"SEND_STAGED", "回复写入待发消息",
		"SEND_LONG_IMAGE_FAILED", "文转图失败或放不下两张，改用合并转发",
	)
	// 11 §9
	reg("11",
		"SAMPLE_IMPORTED", "样例导入完成，状态 draft",
		"SAMPLE_APPROVED", "样例已确认",
		"SAMPLE_DELETED", "样例已删除",
		"SAMPLE_STITCH_AMBIGUOUS", "无法确定拼接位置",
		"SAMPLE_MEDIA_UNAVAILABLE", "媒体已失效",
		"REPLAY_STATE_MISMATCH", "候选的初始状态不一致，或样例在确认后被改动，不运行",
		"REPLAY_POINT_FAILED", "判断点运行失败",
		"REPLAY_NOT_APPROVED", "样例未确认，不能回放",
	)
	// 03 §13
	reg("03",
		"WAKE_CREATED", "新建唤醒",
		"WAKE_MERGED", "并入已有的唤醒",
		"WAKE_COVERED", "触发已被处理，覆盖",
		"WAKE_EXPIRED", "触发全部过期",
		"WAKE_PAUSED", "全局暂停",
		"WAKE_MUTED", "会话静音",
		"WAKE_CHAT_INACTIVE", "会话已停用或已退出",
		"WAKE_PUBLISH_PENDING", "会话有未发布完的批次",
		"WAKE_BRAIN_DOWN", "大脑状态不是 healthy",
		"PRO_BRAKE", "Pro 使用率刹车",
		"BUDGET_DEFERRED", "本地额度不足，延期",
		"WAKE_STARTED", "开始执行",
		"CHAT_TIER_CHANGED", "聊天模型档位切换",
		"WAKE_SUCCEEDED", "成功并已发布",
		"WAKE_ABANDONED", "放弃，处理位置前移",
		"WAKE_DEFERRED", "延期",
		"WAKE_RETRY", "失败后再试",
		"WAKE_SHUTDOWN", "正常停止中断",
		"WAKE_RECOVERED", "启动恢复",
		"ATTEMPT_FAILED", "尝试失败",
		"SESSION_NEW", "新建会话",
		"SESSION_CLOSED", "关闭会话",
		"SESSION_LOST", "会话失效",
		"BRAIN_STATE", "大脑状态变化",
		"PROBE_ACQUIRED", "取得恢复探测的租约",
		"PROBE_RELEASED", "释放恢复探测的租约",
		"AUTH_CHECK_STARTED", "认证检查开始（05 §6.4）",
		"AUTH_CHECK_OK", "认证检查通过",
		"AUTH_CHECK_FAILED", "认证检查失败",
		"BRAIN_SWITCHED", "切换大脑驱动或模型",
		"BRAIN_RELOADED", "从配置文件重载大脑设置",
		"CTX_OVER_BUDGET", "组装后仍超过总上限",
		"CTX_NO_IDENTITY", "基础身份文件不存在",
		"CTX_PEOPLE_BUDGET", "关系网条目放不下 <people> 的剩余空间",
		"CTX_DIGEST_NEW", "生成了新的积压概要",
		"CTX_DIGEST_REUSED", "复用了缓存的积压概要",
		"CTX_DIGEST_TIMEOUT", "积压概要超时，没有概要",
		"CTX_DIGEST_FAILED", "积压概要运行失败，没有概要",
		"CTX_DIGEST_EMPTY", "积压概要的输出为空或过短，没有概要",
		"CTX_DIGEST_BUDGET", "积压概要的额度不足，没有概要",
		"CTX_DIGEST_PRO_BRAKE", "Pro 使用率较高，不生成积压概要",
		"CTX_DIGEST_DISABLED", "积压概要已停用",
		"CTX_DIGEST_SKIPPED", "这次没有执行积压概要",
	)
	// 02 §9
	reg("02",
		"ROUTE_PRIVATE", "私聊",
		"ROUTE_AT_ME", "群里 @ 她",
		"ROUTE_REPLY_TO_ME", "群里引用她的消息",
		"ROUTE_NAME_MENTION", "群里点到她的名字",
		"ROUTE_FOLLOW_UP", "接话跟进",
		"ROUTE_HOLD", "不唤醒，等下一次",
		"ROUTE_IGNORED_SENDER", "发送者在不触发唤醒的名单中",
		"ROUTE_STALE_BACKFILL", "补齐到的旧消息超过时限",
		"ROUTE_PERSON_LIMIT", "按人限制，推迟提交",
		"ROUTE_COVERED", "提交时已被覆盖",
		"ROUTE_ENQUEUE_FAILED", "提交失败",
		"ROUTE_CHAT_INACTIVE", "会话已不是 active，不提交",
		"ROUTE_RESUBMIT", "推迟到期，重新判断",
		"ROUTE_ENRICHED", "内容补全后重新判断",
		"FOLLOWUP_CHAIN_LIMIT", "跟进链长用完",
		"FOLLOWUP_SILENT_CLOSE", "连续沉默提前关闭跟进窗口",
		"FOLLOWUP_DAILY_LIMIT", "跟进每日次数用完",
		"ATTENTION_NOT_ALLOWED", "本类型不支持注意力设置",
	)
	// 09 §8
	reg("09",
		"JOB_DONE", "任务完成",
		"JOB_FAILED", "任务失败",
		"JOB_RETRY", "任务失败后重试",
		"JOB_EXPIRED", "超过过期时间",
		"JOB_CANCELLED", "任务被取消",
		"JOB_NO_HANDLER", "没有注册的种类",
		"JOB_COALESCED", "周期任务错过的执行合并为一次",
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
	// 07 记忆与可见性
	reg("07",
		"MEM_ARCHIVED_SKIPPED", "已归档或已过期记忆退出日常自动召回",
		"VIS_OK", "可见",
		"VIS_STRICT_PRIVATE", "敏感私密硬锁禁止跨会话或转述",
		"VIS_SPEAKER_AMBIGUOUS", "多发言人对象不明确或非记忆主体",
		"VIS_LEVEL_TOO_LOW", "熟悉度或目标群披露上限不足",
		"VIS_SHARED_OPEN", "非敏感共同记忆按熟悉度脱敏放行",
		"VIS_AFTER_CUTOFF", "超过时间截止位置",
		"VIS_SOURCE_REVOKED", "底层来源已被撤回或撤销",
		"VIS_OTHER_GROUP", "来自其他群聊且未获授权",
		"VIS_GRANTED", "已获提供者明确公开授权",
		"VIS_MAINTAINER_RELAY", "维护者转述放行",
		"VIS_PRIVATE_OTHER", "他人私聊且未获授权或未由本人提起",
		"VIS_PRIVATE_SESSION_ACTIVE", "当前会话已注入且未引入新来源",
		"VIS_PRIVATE_NEW_SOURCE", "记忆新增了未在当前会话注入的私聊来源",
		"VIS_PRIVATE_BY_SPEAKER", "由提供者本人在本批消息中主动提起相关话题",
		"VIS_SELF_IMPRESSION", "仅自己可见的印象或推断",
		"MEM_BELOW_THRESHOLD", "检索相关性低于阈值",
		"MEM_BUDGET_SKIPPED", "上下文记忆预算不足跳过",
		"MEM_TARGET_FORBIDDEN", "当前场景无权修改或删除目标记忆",
		"MEM_CONFLICT", "发布时目标实体版本已前移",
		"MEM_PUBLISH_CONFLICT", "并发版本冲突丢弃批次并重跑",
		"MEM_NOT_VISIBLE", "交付前复查记忆不可见",
		"MEM_REVOKED", "维护者撤销记忆",
		"MEM_BATCH_REVOKED", "维护者按批次撤销记忆",
		"GRANT_CONFIRM_CHAT_FORBIDDEN", "确认会话对目标记忆不可见或非提供者私聊",
		"GRANT_NOT_CONFIRMED", "提供者未发送匹配的明确同意指令",
		"GRANT_INVALID_EVIDENCE", "授权证据消息无效或非提供者本人",
		"GRANT_REQUESTED", "登记公开授权待确认单",
		"GRANT_CONFIRMED", "公开授权已核销生效",
		"GRANT_CANCELLED", "提供者明确拒绝公开授权",
		"GRANT_REVOKED", "提供者撤回公开授权",
		"TOOL_WRITE_FENCED", "工具写入被写栅栏拦截",
	)
}
