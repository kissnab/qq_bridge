package gateway

// ControlID 是固定文字的编号（05 §7.3）。固定文字不含任何用户内容，所以不需要来源。
type ControlID string

const (
	CtlNotFound      ControlID = "not_found"
	CtlLimit         ControlID = "limit"
	CtlBudgetClosing ControlID = "budget_closing"
	CtlClosing       ControlID = "closing"
	CtlTimeout       ControlID = "timeout"
	CtlFailed        ControlID = "failed"
	CtlBadArgs       ControlID = "bad_args"
	CtlTruncated     ControlID = "truncated"
	CtlMore          ControlID = "more"
)

var controlText = map[ControlID]string{
	CtlNotFound:      "没有找到。",
	CtlLimit:         "这次能用的工具次数已经用完了，请根据已有的信息直接给出回复。",
	CtlBudgetClosing: "额度不够再继续查了，请根据已有的信息直接给出回复。",
	CtlClosing:       "已经不能再用工具了，请直接给出回复。",
	CtlTimeout:       "这次调用超时了，没有结果。",
	CtlFailed:        "这次调用出错了，没有结果。",
	CtlBadArgs:       "参数不对：",
	CtlTruncated:     "（结果太长，后面省略了，可以缩小范围再查）",
	CtlMore:          "还有更多结果，可以缩小范围再查。",
}

// Text 返回固定文字，供工具在说明中引用。
func Text(id ControlID) string { return controlText[id] }
