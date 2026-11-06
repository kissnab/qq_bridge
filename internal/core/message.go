package core

// Segment 是归一化之后的消息段（01 §5.4）。Type 沿用 OneBot 的段类型名；Data 只保留本程序需要的字段。
type Segment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// MessageKind 区分聊天消息和不进入她的上下文的消息（01 §9.5）。
type MessageKind string

const (
	KindChat          MessageKind = "chat"
	KindCommand       MessageKind = "command"
	KindSystem        MessageKind = "system"
	KindSystemSuspect MessageKind = "system_suspect"
)

// SelfSource 是她的账号发出的消息第一个到达的入口（01 §5.8）。
type SelfSource string

const (
	SelfEcho         SelfSource = "echo"
	SelfBackfill     SelfSource = "backfill"
	SelfSendResponse SelfSource = "send_response"
)
