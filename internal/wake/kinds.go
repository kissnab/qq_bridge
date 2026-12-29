// Package wake 是唤醒编排（03）：排队、合并、防抖、优先级和并发槽，闸门，选择或重建 Claude 会话，驱动尝试，
// 发布或按失败处理，维护处理位置，启动恢复。
package wake

import (
	"time"

	"github.com/kissnab/claude_bridge/internal/usage"
)

// Kind 是一种唤醒类型的注册项（03 §2、§12）。
type Kind struct {
	Name        string
	Priority    int
	Scope       usage.Scope
	Quiet       time.Duration // 防抖：等待安静（03 §3.3）
	MaxWait     time.Duration // 防抖：最长等待
	MaxAttempts int           // 0 表示默认值（03 §8：2 次）
	Tools       []string
}

// chatTools 是聊天唤醒开放的工具（05 §7.4、07 §5.2）。没有登记的工具不会开放。
var chatTools = []string{
	"history_search", "web_search", "web_fetch", "view_image",
	"memory_search", "memory_save", "memory_grant_request", "memory_grant_confirm", "memory_grant_revoke", "note_save",
}

var interactiveTools = append(chatTools, "view_video", "sticker_search", "sticker_save", "sticker_delete")

// ChatKinds 是聊天唤醒的类型名，工具登记时用。
func ChatKinds() []string { return []string{KindPrivate.Name, KindMention.Name, KindFollowUp.Name} }

// P1 的唤醒类型（03 §2）。
var (
	KindPlan           = Kind{Name: "chat_plan", Priority: 4, Scope: usage.ScopePlan, Tools: chatTools}
	KindBrief          = Kind{Name: "chat_brief", Priority: 5, Scope: usage.ScopePlan, Tools: chatTools}
	KindCheck          = Kind{Name: "chat_check", Priority: 6, Scope: usage.ScopeCheck, Tools: chatTools}
	KindFreeTime       = Kind{Name: "free_time", Priority: 7, Scope: usage.ScopeFreeTime, Tools: []string{"memory_search", "note_save", "mind_write"}}
	KindReflectionMain = Kind{Name: "reflection_main", Priority: 8, Scope: usage.ScopeReflection, Tools: []string{"memory_search", "memory_save", "note_archive", "mind_write", "history_search"}}
	KindReflectionSelf = Kind{Name: "reflection_self", Priority: 8, Scope: usage.ScopeReflection, Tools: []string{"memory_search", "mind_write"}}
	KindPrivate        = Kind{Name: "chat_private", Priority: 2, Scope: usage.ScopePrivate, Quiet: 3 * time.Second, MaxWait: 10 * time.Second, Tools: interactiveTools}
	KindMention        = Kind{Name: "chat_mention", Priority: 2, Scope: usage.ScopeMention, Quiet: 3 * time.Second, MaxWait: 8 * time.Second, Tools: interactiveTools}
	KindFollowUp       = Kind{Name: "chat_follow_up", Priority: 3, Scope: usage.ScopeFollowUp, Quiet: 3 * time.Second, MaxWait: 8 * time.Second, Tools: interactiveTools}
)

// Kinds 按名字查找唤醒类型。
var Kinds = map[string]Kind{
	KindPlan.Name: KindPlan,
	KindBrief.Name: KindBrief,
	KindCheck.Name: KindCheck,
	KindFreeTime.Name: KindFreeTime,
	KindReflectionMain.Name: KindReflectionMain,
	KindReflectionSelf.Name: KindReflectionSelf,
	KindPrivate.Name: KindPrivate,
	KindMention.Name: KindMention,
	KindFollowUp.Name: KindFollowUp,
}

// 唤醒的状态（03 §11）。
const (
	StateQueued         = "queued"
	StateDeferred       = "deferred"
	StateRunning        = "running"
	StatePublishPending = "publish_pending"
	StateSucceeded      = "succeeded"
	StateCancelled      = "cancelled"
	StateMerged         = "merged"
	StateAbandoned      = "abandoned"
)
