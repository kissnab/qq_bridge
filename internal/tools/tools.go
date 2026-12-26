// Package tools 汇集她能用的工具。每个子包是一类能力，只做参数和结果的翻译；
// 真正的逻辑在所属模块中（05 §7.3）。依赖方向：tools/* → gateway 和业务模块的接口；gateway 不依赖 tools。
package tools

import (
	"github.com/kissnab/claude_bridge/internal/gateway"
	img "github.com/kissnab/claude_bridge/internal/media"
	mem "github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/tools/history"
	toolmedia "github.com/kissnab/claude_bridge/internal/tools/media"
	toolmem "github.com/kissnab/claude_bridge/internal/tools/memory"
	"github.com/kissnab/claude_bridge/internal/tools/web"
)

// Deps 是各工具需要的业务接口。
type Deps struct {
	History   history.Searcher
	ChatKinds []string      // 聊天唤醒的类型
	WebFetch  *web.Fetcher
	Web       *web.Searcher // 为空时不提供 web_search（没有配置后台）
	Media     img.Viewer    // 为空时不提供 view_image（10 §5）
	Memory    *mem.Service  // 为空时不提供记忆与授权工具（07 §5.2）
}

// All 返回所有工具的提供者，交给 gateway.Register。
func All(d Deps) []gateway.Provider {
	ps := []gateway.Provider{
		history.Provider{S: d.History, Kinds: d.ChatKinds},
	}
	if d.Web != nil {
		ps = append(ps, web.Provider{S: d.Web, Kinds: d.ChatKinds})
	}
	if d.WebFetch != nil {
		ps = append(ps, web.FetchProvider{F: d.WebFetch, Kinds: d.ChatKinds})
	}
	if d.Media != nil {
		ps = append(ps, toolmedia.Provider{V: d.Media, Kinds: d.ChatKinds})
	}
	if d.Memory != nil {
		ps = append(ps, toolmem.Provider{Svc: d.Memory, Kinds: d.ChatKinds})
	}
	return ps
}
