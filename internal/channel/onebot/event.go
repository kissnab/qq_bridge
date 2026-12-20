// Package onebot 是与 NapCat 之间的 OneBot 11 正向 WebSocket 通道（01 §2、§3）。
// 业务模块只看到这里导出的通用类型，不接触连接细节。
package onebot

import (
	"encoding/json"
	"strconv"
)

// RawSegment 是 OneBot 原样的消息段（messagePostFormat=array）。
type RawSegment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Sender 是顶层事件的发送者信息。名字只用于显示，不参与身份判断（01 §5.1）。
type Sender struct {
	UserID   int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
}

// HeartbeatStatus 是 OneBot 11 心跳事件与 get_status 返回的账号在线状态。
type HeartbeatStatus struct {
	Online *bool `json:"online,omitempty"`
	Good   *bool `json:"good,omitempty"`
}

// Event 是解码后的事件。字段名按 NapCat 4.18.42 的实测（V0-结果 E08）。
type Event struct {
	PostType    string           `json:"post_type"`
	MessageType string           `json:"message_type"`
	SubType     string           `json:"sub_type"`
	NoticeType  string           `json:"notice_type"`
	Flag        string           `json:"flag"`
	Comment     string           `json:"comment"`
	RequestType string           `json:"request_type"`
	MetaType    string           `json:"meta_event_type"`
	Time        int64            `json:"time"`
	SelfID      int64            `json:"self_id"`
	UserID      int64            `json:"user_id"`
	GroupID     int64            `json:"group_id"`
	GroupName   string           `json:"group_name"`
	TargetID    int64            `json:"target_id"`
	OperatorID  int64            `json:"operator_id"`
	MessageID   json.Number      `json:"message_id"`
	Sender      Sender           `json:"sender"`
	Message     []RawSegment     `json:"message"`
	Interval    int64            `json:"interval"` // 心跳间隔，毫秒
	Status      *HeartbeatStatus `json:"status,omitempty"`
	Tag         string           `json:"tag"`

	Raw  json.RawMessage `json:"-"` // 原样的事件
	Size int             `json:"-"` // 帧大小
}

// PlatformID 返回平台消息 ID 的字符串形式。
func (e Event) PlatformID() string { return e.MessageID.String() }

// IsMeta 判断是不是心跳、生命周期事件（01 §4 第 2 步：不进入准入）。
func (e Event) IsMeta() bool { return e.PostType == "meta_event" }

// IsBotOffline 判断是不是账号离线通知（E08）。
func (e Event) IsBotOffline() bool { return e.PostType == "notice" && e.NoticeType == "bot_offline" }

// Response 是一个动作的响应。
type Response struct {
	Status  string          `json:"status"`
	Retcode int             `json:"retcode"`
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
	Wording string          `json:"wording"`
	Echo    string          `json:"echo"`
}

// OK 判断动作是否成功。
func (r Response) OK() bool { return r.Retcode == 0 && (r.Status == "" || r.Status == "ok") }

// MessageID 从发送类动作的响应中取出 message_id。
func (r Response) MessageID() string {
	var d struct {
		MessageID json.Number `json:"message_id"`
	}
	if json.Unmarshal(r.Data, &d) != nil {
		return ""
	}
	return d.MessageID.String()
}

// frame 用于区分事件和响应：有 echo 的是响应。
type frame struct {
	Echo     *string `json:"echo"`
	PostType string  `json:"post_type"`
}

// DecodeEvent 解码一个事件帧。
func DecodeEvent(b []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(b, &e); err != nil {
		return e, err
	}
	e.Raw = append(json.RawMessage(nil), b...)
	e.Size = len(b)
	return e, nil
}

// Int64 把 OneBot 中可能是数字或字符串的字段转为整数。
func Int64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	case int64:
		return x
	case int:
		return int64(x)
	}
	return 0
}

// Str 把字段转为字符串。
func Str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	case nil:
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}
