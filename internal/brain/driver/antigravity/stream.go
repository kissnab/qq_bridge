package antigravity

import (
	"encoding/json"

	"github.com/kissnab/claude_bridge/internal/brain"
)

// agyEvent 是 agy --output-format stream-json 输出的单行 NDJSON 事件。
type agyEvent struct {
	Event          string        `json:"event"`
	ConversationID string        `json:"conversation_id,omitempty"`
	Init           *initPayload  `json:"init,omitempty"`
	StepUpdate     *stepPayload  `json:"step_update,omitempty"`
	Result         *resultPayload `json:"result,omitempty"`
}

type initPayload struct {
	Cwd            string   `json:"cwd,omitempty"`
	Tools          []string `json:"tools,omitempty"`
	PermissionMode string   `json:"permission_mode,omitempty"`
	Model          string   `json:"model,omitempty"`
	Agent          string   `json:"agent,omitempty"`
}

type toolInfoPayload struct {
	Name       string         `json:"name,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty"`
}

type stepPayload struct {
	ConversationID  string           `json:"conversation_id,omitempty"`
	StepIndex       int              `json:"step_index"`
	State           string           `json:"state"`
	StepType        string           `json:"step_type"`
	ToolName        string           `json:"tool_name,omitempty"`
	ToolInfo        *toolInfoPayload `json:"tool_info,omitempty"`
	TextDelta       string           `json:"text_delta,omitempty"`
	DurationSeconds float64          `json:"duration_seconds,omitempty"`
	Usage           *usageBlock      `json:"usage,omitempty"`
}

type resultPayload struct {
	ConversationID  string      `json:"conversation_id,omitempty"`
	Status          string      `json:"status"`
	Response        string      `json:"response"`
	Error           string      `json:"error,omitempty"`
	DurationSeconds float64     `json:"duration_seconds,omitempty"`
	NumTurns        int         `json:"num_turns"`
	Usage           *usageBlock `json:"usage,omitempty"`
}

type usageBlock struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// tokens 把 agy 的用量结构转为统一 Tokens。
// 经 agy 1.5.25 实测校验：
//   - input_tokens 已排除 cache_read_tokens（cache_read_tokens 可大于 input_tokens，且 total_tokens == input_tokens + output_tokens），不做减法；
//   - output_tokens 已包含 thinking_tokens，不重复叠加。
func (u *usageBlock) tokens() brain.Tokens {
	if u == nil {
		return brain.Tokens{}
	}
	return brain.Tokens{
		Input:     u.InputTokens,
		CacheRead: u.CacheReadTokens,
		Output:    u.OutputTokens,
	}
}

type userInputEvent struct {
	Event   string           `json:"event"`
	Message userInputMessage `json:"message"`
}

type userInputMessage struct {
	Content string `json:"content"`
}

func marshalUserInput(prompt []byte) ([]byte, error) {
	b, err := json.Marshal(userInputEvent{
		Event:   "user",
		Message: userInputMessage{Content: string(prompt)},
	})
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
