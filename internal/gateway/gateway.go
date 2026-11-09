// Package gateway 是 MCP 工具网关（05 §7）：令牌、每次尝试的工具范围、一次工具调用的公共流程、调用记录。
// 具体的工具在 internal/tools 中实现 Provider，网关不依赖任何工具，也不依赖业务模块。
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/store"
)

// ToolDef 是一个工具的登记项（05 §7.3）。
type ToolDef struct {
	Name            string          // 小写字母、数字、下划线；模型看到的是 mcp__bridge__<Name>
	Description     string          // 给模型看的中文说明
	InputSchema     json.RawMessage // JSON Schema，type 必须是 object
	Kinds           []string        // 允许在哪些唤醒类型中使用
	Timeout         time.Duration   // 默认 15 秒
	MaxPerAttempt   int             // 0 表示只受整次尝试的上限约束
	MaxResultTokens int             // 返回内容的估算上限，超出就截断
	Handler         func(ctx context.Context, c Call) (Result, error)
}

// Provider 提供一组工具。
type Provider interface {
	Tools() []ToolDef
}

// Call 是一次调用的上下文。工具只能拿到本次尝试的信息。
type Call struct {
	ID       string // tc_id
	Att, Wak string
	Ses      string
	Manifest string
	Chat     core.ChatKey
	Kind     string
	Args     json.RawMessage
}

// Item 是返回内容的一项。内容项必须有来源；Control 项只能引用登记表中的固定文字（05 §7.3）。
type Item struct {
	Text    string
	Sources []string
	Control ControlID
}

// Result 是工具的返回。
type Result struct {
	Items   []Item
	IsError bool
	Reason  core.ReasonCode
	Meta    map[string]any // 写入 result_meta_json，不放正文
}

// ArgError 表示参数不符合要求。Msg 是程序写的固定说明，不能含用户内容。
type ArgError struct{ Msg string }

func (e ArgError) Error() string { return e.Msg }

// Reserver 是用量账本中这次尝试的预留（00 §6.4）：返回任何结果之前为下一次请求追加上界。
type Reserver interface {
	ToolResult(ctx context.Context, toolTokens int64) error
}

// OpenSpec 是一次尝试的工具范围。
type OpenSpec struct {
	Att, Wak, Ses, Manifest string
	Chat                    core.ChatKey
	Kind                    string
	Allowed                 []string // 唤醒类型允许的工具名
	MaxCalls                int      // 整次尝试的工具调用上限（05 §10：聊天 4 次）
	Usage                   Reserver
}

type attempt struct {
	spec    OpenSpec
	server  *mcp.Server
	mu      sync.Mutex // 同一次尝试的调用串行执行（05 §7.2）
	calls   int
	perTool map[string]int
	closing bool // 已进入收尾：再调用工具就是 TOOL_AFTER_CLOSING
}

// Gateway 是工具网关。
type Gateway struct {
	db    *store.DB
	clock core.Clock
	log   *slog.Logger

	mu     sync.Mutex
	tools  map[string]ToolDef
	byHash map[[32]byte]*attempt
	byAtt  map[string][32]byte
	inner  http.Handler
	url    string // Listen 之后的地址，自检用
}

type ctxKey struct{}

// New 创建网关。
func New(db *store.DB, clock core.Clock, log *slog.Logger) *Gateway {
	if clock == nil {
		clock = core.SystemClock{}
	}
	if log == nil {
		log = slog.Default()
	}
	g := &Gateway{db: db, clock: clock, log: log.With("module", "05", "part", "gateway"), tools: map[string]ToolDef{},
		byHash: map[[32]byte]*attempt{}, byAtt: map[string][32]byte{}}
	// 无状态：CLI 每次工具返回后都会重新初始化（E01），每个请求按令牌取这次尝试的服务
	g.inner = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		a, _ := r.Context().Value(ctxKey{}).(*attempt)
		if a == nil {
			return nil
		}
		return a.server
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return g
}

// Register 登记工具。必须在第一次 Open 之前调用。
func (g *Gateway) Register(ps ...Provider) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range ps {
		for _, t := range p.Tools() {
			if t.Timeout == 0 {
				t.Timeout = 15 * time.Second
			}
			g.tools[t.Name] = t
		}
	}
}

// MaxTimeout 是所有工具中最长的超时，写进 MCP 配置的 timeout（05 §3.2）。
func (g *Gateway) MaxTimeout() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	d := 15 * time.Second
	for _, t := range g.tools {
		d = max(d, t.Timeout)
	}
	return d
}

// Open 为一次尝试签发令牌（05 §3.2）：32 字节随机数；只保存哈希。返回令牌和本次实际开放的工具（唤醒类型允许、并且已登记）。
// 没有可开放的工具时返回空令牌，这次运行不带 MCP。
func (g *Gateway) Open(spec OpenSpec) (string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var defs []ToolDef
	for _, name := range spec.Allowed {
		if t, ok := g.tools[name]; ok && slices.Contains(t.Kinds, spec.Kind) {
			defs = append(defs, t)
		}
	}
	if len(defs) == 0 {
		return "", nil
	}
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	tok := hex.EncodeToString(raw[:])
	a := &attempt{spec: spec, perTool: map[string]int{}, server: mcp.NewServer(&mcp.Implementation{Name: "bridge", Version: "1"}, nil)}
	names := make([]string, 0, len(defs))
	for _, t := range defs {
		a.server.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}, g.handler(a, t))
		names = append(names, t.Name)
	}
	h := sha256.Sum256([]byte(tok))
	g.byHash[h] = a
	g.byAtt[spec.Att] = h
	return tok, names
}

// Close 在尝试结束时作废令牌。之后用这个令牌的请求返回 401。
func (g *Gateway) Close(att string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h, ok := g.byAtt[att]; ok {
		delete(g.byHash, h)
		delete(g.byAtt, att)
	}
}

// ServeHTTP 鉴权后交给 MCP 服务（05 §7.1）。初始化和工具列表没有副作用。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var a *attempt
	if ok && tok != "" {
		h := sha256.Sum256([]byte(tok)) // 按哈希查找，比较的是固定长度的哈希，不泄露令牌的时序信息
		g.mu.Lock()
		a = g.byHash[h]
		g.mu.Unlock()
	}
	if a == nil {
		g.log.Warn("网关令牌无效", "reason", "TOOL_TOKEN_INVALID")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	g.inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, a)))
}

// Listen 在回环地址上监听，返回网关的地址（http://127.0.0.1:<端口>/mcp）。
func (g *Gateway) Listen(addr string) (net.Listener, string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", err
	}
	u := "http://" + ln.Addr().String() + "/mcp"
	g.mu.Lock()
	g.url = u
	g.mu.Unlock()
	return ln, u, nil
}

// Serve 提供服务，直到 ctx 取消。
func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error {
	mux := http.NewServeMux()
	mux.Handle("/mcp", g)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (g *Gateway) handler(a *attempt, t ToolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args json.RawMessage
		if req.Params != nil {
			args = req.Params.Arguments
		}
		text, isErr := g.call(ctx, a, t, args)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: isErr}, nil
	}
}

const maxArgsBytes = 16 << 10

// call 是一次工具调用的公共流程（05 §7.2）。P1 的工具都是只读的，没有写入许可和撤回。
func (g *Gateway) call(ctx context.Context, a *attempt, t ToolDef, args json.RawMessage) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := g.clock.Now()
	s := a.spec
	tc := store.ToolCall{ID: core.NewID("tc"), AttID: s.Att, WakID: s.Wak, Chat: s.Chat, Tool: t.Name, Args: clipArgs(args), Status: "ok",
		Meta: map[string]any{}, VersionIDs: json.RawMessage(`[]`), StartedAt: now}
	var text string
	isErr := false
	record := func() (string, bool) {
		tc.EndedAt = g.clock.Now()
		if err := g.db.Write(context.WithoutCancel(ctx), func(tx *store.Tx) error { return store.Insert(ctx, tx, &tc) }); err != nil {
			g.log.Error("写入工具调用记录失败", "tc", tc.ID, "err", err)
		}
		return text, isErr
	}
	if a.closing {
		// 收尾之后又调用工具（00 §6.4）。P1 只拒绝并记录；进程由截止时间和轮数上限约束
		tc.Status, tc.Reason, text, isErr = "denied", "TOOL_AFTER_CLOSING", controlText[CtlClosing], true
		return record()
	}
	a.calls++
	a.perTool[t.Name]++
	if (s.MaxCalls > 0 && a.calls > s.MaxCalls) || (t.MaxPerAttempt > 0 && a.perTool[t.Name] > t.MaxPerAttempt) {
		a.closing = true
		tc.Status, tc.Reason, text, isErr = "denied", "TOOL_LIMIT", controlText[CtlLimit], true
		return g.reserve(ctx, a, &tc, &text, &isErr, record)
	}
	res, err := g.run(ctx, t, Call{ID: tc.ID, Att: s.Att, Wak: s.Wak, Ses: s.Ses, Manifest: s.Manifest, Chat: s.Chat, Kind: s.Kind, Args: args})
	var ae ArgError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		tc.Status, tc.Reason, text, isErr = "timeout", "TOOL_TIMEOUT", controlText[CtlTimeout], true
	case errors.As(err, &ae):
		tc.Status, tc.Reason, text, isErr = "error", "TOOL_BAD_ARGS", controlText[CtlBadArgs]+ae.Msg, true
	case err != nil:
		g.log.Error("工具出错", "tool", t.Name, "tc", tc.ID, "err", err) // 内部细节只进日志，不告诉她
		tc.Status, tc.Reason, text, isErr = "error", "TOOL_FAILED", controlText[CtlFailed], true
	default:
		for k, v := range res.Meta {
			tc.Meta[k] = v
		}
		if res.Reason != "" {
			tc.Reason = string(res.Reason)
		}
		var withheld int
		text, withheld = render(res.Items)
		if withheld > 0 {
			tc.Meta["withheld_no_source"] = withheld
			g.log.Error("工具返回的内容缺少来源，已删除", "tool", t.Name, "tc", tc.ID, "n", withheld)
		}
		if res.IsError {
			tc.Status, isErr = "error", true
		}
		if t.MaxResultTokens > 0 && tokens(text) > t.MaxResultTokens {
			text = clip(text, t.MaxResultTokens) + "\n" + controlText[CtlTruncated]
			tc.Status, tc.Reason = "truncated", "TOOL_RESULT_TRUNCATED"
		}
	}
	return g.reserve(ctx, a, &tc, &text, &isErr, record)
}

// reserve 是第 7.2 节第 5 步：无论结果是什么，返回之前都为下一次请求追加预留。失败时第一次改为收尾文字。
func (g *Gateway) reserve(ctx context.Context, a *attempt, tc *store.ToolCall, text *string, isErr *bool, record func() (string, bool)) (string, bool) {
	est := int64(tokens(*text))
	tc.Meta["est_tokens"] = est
	if a.spec.Usage == nil {
		return record()
	}
	if err := a.spec.Usage.ToolResult(ctx, est); err != nil {
		closingText := controlText[CtlBudgetClosing]
		if a.closing && tc.Status != "denied" {
			g.log.Warn("收尾后预留仍失败", "tc", tc.ID, "err", err)
		}
		a.closing = true
		tc.Status, tc.Reason, *text, *isErr = "budget_closing", "TOOL_BUDGET_CLOSING", closingText, true
		_ = a.spec.Usage.ToolResult(ctx, int64(tokens(closingText))) // 收尾文字很短，在收尾余量中
		return record()
	}
	tc.Reserved = est
	return record()
}

func (g *Gateway) run(ctx context.Context, t ToolDef, c Call) (Result, error) {
	cctx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	type out struct {
		res Result
		err error
	}
	ch := make(chan out, 1) // 超时后处理函数仍可能完成：结果丢弃，不再写共享变量
	go func() {
		var o out
		defer func() {
			if r := recover(); r != nil {
				o = out{err: fmt.Errorf("工具 panic：%v", r)}
			}
			ch <- o
		}()
		o.res, o.err = t.Handler(cctx, c)
	}()
	select {
	case o := <-ch:
		if o.err == nil && cctx.Err() != nil {
			o.err = cctx.Err()
		}
		return o.res, o.err
	case <-cctx.Done():
		return Result{}, context.DeadlineExceeded
	}
}

// render 把返回项拼成文字。缺少来源的内容项删除（05 §7.2 第 4 步）。
func render(items []Item) (string, int) {
	var b strings.Builder
	withheld := 0
	for _, it := range items {
		var s string
		switch {
		case it.Control != "":
			s = controlText[it.Control]
		case len(it.Sources) == 0:
			withheld++
			continue
		default:
			s = it.Text
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s)
	}
	if b.Len() == 0 {
		return controlText[CtlNotFound], withheld
	}
	return b.String(), withheld
}

// tokens 和 04 的估算一致：按字节数的一半（00 §6.4）。
func tokens(s string) int { return (len(s) + 1) / 2 }

// clip 截到估算上限之内，只在行边界截断，保持每条消息完整。
func clip(s string, maxTokens int) string {
	lines := strings.SplitAfter(s, "\n")
	var b strings.Builder
	for _, l := range lines {
		if tokens(b.String()+l) > maxTokens {
			break
		}
		b.WriteString(l)
	}
	if b.Len() == 0 { // 第一行就超了：按字截
		r := []rune(s)
		n := 0
		i := 0
		for ; i < len(r); i++ {
			n += len(string(r[i]))
			if (n+1)/2 > maxTokens {
				break
			}
		}
		return string(r[:i])
	}
	return strings.TrimRight(b.String(), "\n")
}

func clipArgs(a json.RawMessage) string {
	if len(a) == 0 {
		return "{}"
	}
	if len(a) > maxArgsBytes {
		return string(a[:maxArgsBytes]) + "…(截断)"
	}
	return string(a)
}

type bearer struct {
	tok  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return b.next.RoundTrip(r)
}

// SelfCheck 是 gateway_down 的恢复条件（05 §6.3）：用一个只给自检用的令牌连接本机网关，完成初始化并列出工具，
// 工具数和已登记的一致就算可用。不调用任何工具，不调用模型。
func (g *Gateway) SelfCheck(ctx context.Context) error {
	g.mu.Lock()
	u := g.url
	var names []string
	for n := range g.tools {
		names = append(names, n)
	}
	g.mu.Unlock()
	if u == "" {
		return errors.New("网关没有监听")
	}
	if len(names) == 0 {
		return nil
	}
	att := core.NewID("gwcheck")
	tok := g.openAll(att, names)
	defer g.Close(att)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c := mcp.NewClient(&mcp.Implementation{Name: "bridge-selfcheck", Version: "1"}, nil)
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: u, MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearer{tok, &http.Transport{Proxy: nil}}}}, nil)
	if err != nil {
		return fmt.Errorf("初始化失败：%w", err)
	}
	defer cs.Close()
	lt, err := cs.ListTools(ctx, nil)
	if err != nil {
		return fmt.Errorf("列出工具失败：%w", err)
	}
	if len(lt.Tools) != len(names) {
		return fmt.Errorf("工具数 %d，应为 %d", len(lt.Tools), len(names))
	}
	return nil
}

// openAll 为自检签发令牌，开放全部已登记的工具。自检不调用工具，所以没有用量和次数。
func (g *Gateway) openAll(att string, names []string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	tok := hex.EncodeToString(raw[:])
	a := &attempt{spec: OpenSpec{Att: att, MaxCalls: -1}, perTool: map[string]int{}, server: mcp.NewServer(&mcp.Implementation{Name: "bridge", Version: "1"}, nil)}
	for _, n := range names {
		t := g.tools[n]
		a.server.AddTool(&mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema}, g.handler(a, t))
	}
	h := sha256.Sum256([]byte(tok))
	g.byHash[h] = a
	g.byAtt[att] = h
	return tok
}
