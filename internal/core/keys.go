// Package core 定义各模块共用的领域类型和原因码登记表。它不依赖任何其他 internal 包（00 §2）。
package core

import (
	"fmt"
	"strconv"
	"strings"
)

// ChatType 是会话的类型。
type ChatType string

const (
	ChatPrivate ChatType = "private"
	ChatGroup   ChatType = "group"
)

// ChatKey 是会话键：<通道>:<类型>:<平台 ID>，例如 qq:p:123456、qq:g:987654（00 §3.1）。
type ChatKey string

// PrivateChat 返回 QQ 私聊的会话键。
func PrivateChat(qq int64) ChatKey { return ChatKey("qq:p:" + strconv.FormatInt(qq, 10)) }

// GroupChat 返回 QQ 群的会话键。
func GroupChat(group int64) ChatKey { return ChatKey("qq:g:" + strconv.FormatInt(group, 10)) }

// ParseChat 解析会话键，返回类型和平台 ID。
func ParseChat(k ChatKey) (ChatType, int64, error) {
	parts := strings.Split(string(k), ":")
	if len(parts) != 3 || parts[0] != "qq" {
		return "", 0, fmt.Errorf("会话键格式不对：%q", string(k))
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id <= 0 {
		return "", 0, fmt.Errorf("会话键中的编号不对：%q", string(k))
	}
	switch parts[1] {
	case "p":
		return ChatPrivate, id, nil
	case "g":
		return ChatGroup, id, nil
	}
	return "", 0, fmt.Errorf("会话类型不对：%q", string(k))
}

// PersonKey 是人员键：qq:<QQ 号>。
type PersonKey string

// QQPerson 返回人员键。
func QQPerson(qq int64) PersonKey { return PersonKey("qq:" + strconv.FormatInt(qq, 10)) }

// ParsePerson 解析人员键，返回 QQ 号。
func ParsePerson(k PersonKey) (int64, error) {
	raw, ok := strings.CutPrefix(string(k), "qq:")
	if !ok {
		return 0, fmt.Errorf("人员键格式不对：%q", string(k))
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("人员键中的编号不对：%q", string(k))
	}
	return id, nil
}

// Identity 是程序判断身份所需的固定信息。是不是维护者只按 QQ 号判断，不经过模型，
// 也不写入数据库（概要设计 §2 第 4 条、01 §5.1）。
type Identity struct {
	SelfQQ       int64
	MaintainerQQ int64
}

// IsMaintainer 判断一个 QQ 号是不是维护者。
func (id Identity) IsMaintainer(qq int64) bool { return qq != 0 && qq == id.MaintainerQQ }

// MaintainerChat 返回维护者私聊的会话键。
func (id Identity) MaintainerChat() ChatKey { return PrivateChat(id.MaintainerQQ) }

// IsMaintainerChat 判断会话是否是维护者私聊。
func (id Identity) IsMaintainerChat(k ChatKey) bool { return k == id.MaintainerChat() }

const (
	JobFreeTime = "free_time"
	JobDailyBrief = "daily_brief"
	JobChatCheck = "chat_check"
	JobFloorScan = "floor_scan"
	JobSleepResume = "sleep_resume"
	JobSummarize = "summarize"
	JobReflection = "reflection"
	JobReflectionDaily = "reflection_daily"
	JobMindExport = "mind_export"
	JobVectorSync = "vector_sync"
)
