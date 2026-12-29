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
	"github.com/kissnab/claude_bridge/internal/visibility"
)

// ToolDef 是一个工具的登记项（05 §7.3）。
type ToolDef struct {
	Enabled         func() bool // 可选，在签发令牌时按当前配置过滤
	ForKind         func(*ToolDef, string)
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
	StickersEnabled bool
	ID            string // tc_id
	Att, Wak      string
	Ses           string
	BatID         string
	Manifest      string
	Chat          core.ChatKey
	Kind          string
	Args          json.RawMessage
	VisionEnabled bool                // 当前唤醒/候选是否支持看图（供 history_search 等共享渲染，IMG-06）
	Audience      visibility.Audience // 当前受众与边界上下文（07 §5.1）
	CanWriteBatch bool                // format_fix / 只读检查为 false
	WriteFence    func(ctx context.Context, tx *store.Tx, tcID string) error
}

// ImagePart 是工具返回的一张已压缩图片（10 §6）。
type ImagePart struct {
	Data      []byte // 压缩后的原始图片字节（MCP SDK 负责 base64 编码）
	MIME      string // 如 "image/jpeg"
	Width     int
	Height    int
	EstTokens int64 // 按 00 §6.4 估算
}

// DeliveredMemory 表示工具最终实际交付给模型的单条记忆元数据，用于交付边界复查与接触集登记（M-C03 / M-C04）。
type DeliveredMemory struct {
	FullContent        bool
	MemID              string
	VerID              string
	IsPrivateInjection bool
}

// BackfillMeta 记录历史工具的原始渲染内容和截断标志。
type BackfillMeta struct {
	MsgSeq           int64
	MsgRef, FullText string
	Partial          bool
}

// Item 是返回内容的一项。内容项必须有来源，Control 项只能引用固定文字。
type Item struct {
	Backfill *BackfillMeta
	Text     string
	Image    *ImagePart
	Media    bool // 纯文本媒体结果也须在交付事务内复查
	Sources  []string
	Control  ControlID
	Memory   *DeliveredMemory
}

// VisibilityChecker 是可选的网关级来源可见性兜底检查（IMG-04）。
type VisibilityChecker func(ctx context.Context, chat core.ChatKey, sources []string) error

// TxVisibilityChecker 在交付前的写事务内复查来源可见性（例如复查撤回与会话归属，V-C03）。
type TxVisibilityChecker func(ctx context.Context, tx *store.Tx, chat core.ChatKey, sources []string) error

// ErrMemoryVisibilityDenied 表示记忆交付前复查未通过可见性或撤回检查（M-C03）。
var ErrMemoryVisibilityDenied = errors.New("memory visibility denied")

// TxMemoryCommitter 在工具结果最终交付的同一写事务内复查记忆可见性并登记接触集（M-C03 / M-C04）。
type TxMemoryCommitter func(ctx context.Context, tx *store.Tx, sesID, attID string, aud visibility.Audience, batID string, delivered []DeliveredMemory, now time.Time) error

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
	StickersEnabled bool
	Att, Wak, Ses, Manifest string
	BatID                   string
	Chat                    core.ChatKey
	Kind                    string
	Allowed                 []string // 唤醒类型允许的工具名
	MaxCalls                int      // 整次尝试的工具调用上限（05 §10：聊天 4 次）
	Usage                   Reserver
	Visibility              VisibilityChecker   // 可选：网关层来源可见性兜底检查（IMG-04）
	VisibilityTx            TxVisibilityChecker // 可选：交付前写事务内复查（防解码期间撤回，V-C03）
	CommitMemoriesTx        TxMemoryCommitter   // 可选：工具交付前写事务内复查记忆可见性并登记接触集（M-C03 / M-C04）
	VisionEnabled           bool                // 当前唤醒/候选是否支持看图（IMG-06）
	Audience                visibility.Audience // 可选：记忆与可见性受众上下文（07 §5.1）
	CanWriteBatch           bool                // 是否允许写批次（format_fix 等只读运行为 false）
	WriteFence              func(ctx context.Context, tx *store.Tx, tcID string) error
	RollbackToolCall        func(ctx context.Context, tx *store.Tx, batID, tcID string) error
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
	KindEnabled func(string, core.ChatKey) bool // 启动时注入，签发令牌与调用时检查
	db          *store.DB
	clock       core.Clock
	log         *slog.Logger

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

// DisableKind 在生产工具注册完成后移除未开启活动的全部权限。
func (g *Gateway) DisableKind(kind string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for name, def := range g.tools {
		if slices.Contains(def.Kinds, kind) {
			def.Kinds = slices.DeleteFunc(slices.Clone(def.Kinds), func(k string) bool { return k == kind })
			g.tools[name] = def
		}
	}
}

// Open 为一次尝试签发令牌（05 §3.2）：32 字节随机数；只保存哈希。返回令牌和本次实际开放的工具（唤醒类型允许、并且已登记）。
// 没有可开放的工具时返回空令牌，这次运行不带 MCP。
func (g *Gateway) Open(spec OpenSpec) (string, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.KindEnabled != nil && !g.KindEnabled(spec.Kind, spec.Chat) {
		return "", nil
	}
	var defs []ToolDef
	for _, name := range spec.Allowed {
		if t, ok := g.tools[name]; ok && slices.Contains(t.Kinds, spec.Kind) && (t.Enabled == nil || t.Enabled()) {
			if t.ForKind != nil {
				t.ForKind(&t, spec.Kind)
			}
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
		text, imgs, isErr := g.call(ctx, a, t, args)
		contents := make([]mcp.Content, 0, 1+len(imgs))
		contents = append(contents, &mcp.TextContent{Text: text})
		for _, img := range imgs {
			contents = append(contents, &mcp.ImageContent{Data: img.Data, MIMEType: img.MIME})
		}
		return &mcp.CallToolResult{Content: contents, IsError: isErr}, nil
	}
}

const maxArgsBytes = 16 << 10

type deliveredPayload struct {
	sources        []string
	backfill       []BackfillMeta
	text           string
	images         []ImagePart
	mediaSources   []string
	mediaTextCount int
	mediaItems     [][]string // 按交付顺序保存来源边界，前 mediaTextCount 项为纯文本
	memories       []DeliveredMemory
	imgTokens      int64
}

// call 是一次工具调用的公共流程（05 §7.2、10 §6.1 / IMG-04）。
func (g *Gateway) call(ctx context.Context, a *attempt, t ToolDef, args json.RawMessage) (string, []ImagePart, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := g.clock.Now()
	s := a.spec
	// MCP HTTP 请求不会继承模型运行的 context。
	if s.Kind == core.JobFreeTime {
		ctx = core.WithoutQQ(ctx)
	}
	tc := store.ToolCall{ID: core.NewID("tc"), AttID: s.Att, WakID: s.Wak, Chat: s.Chat, Tool: t.Name, Args: clipArgs(args), Status: "ok",
		Meta: map[string]any{}, VersionIDs: json.RawMessage(`[]`), StartedAt: now}
	var payload deliveredPayload
	isErr := false
	preInserted := false
	needRollback := false
	record := func() (string, []ImagePart, bool) {
		tc.EndedAt = g.clock.Now()
		recCtx := context.WithoutCancel(ctx)
		if len(tc.VersionIDs) == 0 {
			tc.VersionIDs = json.RawMessage(`[]`)
		}
		if err := g.db.Write(recCtx, func(tx *store.Tx) error {
			if preInserted {
				metaJSON, _ := json.Marshal(tc.Meta)
				if _, err := store.Update[store.ToolCall](recCtx, tx, map[string]any{
					"status":           tc.Status,
					"reason_code":      tc.Reason,
					"result_meta_json": string(metaJSON),
					"version_ids":      []byte(tc.VersionIDs),
					"writer_state":     tc.Writer,
					"reserved_bound":   tc.Reserved,
					"ended_at":         store.Ms(tc.EndedAt),
				}, "tc_id = ?", tc.ID); err != nil {
					return err
				}
			} else {
				if err := store.Insert(recCtx, tx, &tc); err != nil {
					return err
				}
			}
			// MR-03：超时/报错/预算收尾时，与更新 tool_calls.status 同一写事务内精确回滚该次调用的暂存
			if needRollback && s.RollbackToolCall != nil && s.BatID != "" {
				if err := s.RollbackToolCall(recCtx, tx, s.BatID, tc.ID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			g.log.Error("写入工具调用记录失败", "tc", tc.ID, "err", err)
		}
		return payload.text, payload.images, isErr
	}
	if g.KindEnabled != nil && !g.KindEnabled(s.Kind, s.Chat) {
		tc.Status, tc.Reason, payload.text, isErr = "denied", "TOOL_WRITE_FENCED", "当前活动已停用。", true
		return record()
	}
	if a.closing {
		// 收尾之后又调用工具（00 §6.4）。P1 只拒绝并记录；进程由截止时间和轮数上限约束
		tc.Status, tc.Reason, payload.text, isErr = "denied", "TOOL_AFTER_CLOSING", controlText[CtlClosing], true
		return record()
	}
	if s.MaxCalls > 0 && a.calls+1 > s.MaxCalls {
		a.calls++
		a.closing = true
		tc.Status, tc.Reason, payload.text, isErr = "denied", "TOOL_LIMIT", controlText[CtlLimit], true
		return g.reserveAndCommit(ctx, a, &tc, &payload, &isErr, &needRollback, record)
	}
	if t.MaxPerAttempt > 0 && a.perTool[t.Name]+1 > t.MaxPerAttempt {
		// 仅该工具达到单工具上限，不锁死整次尝试，允许继续调用其他未达上限的工具（如 mind_write / memory_save）。
		tc.Status, tc.Reason, payload.text, isErr = "denied", "TOOL_LIMIT", controlText[CtlToolLimit], true
		return g.reserveAndCommit(ctx, a, &tc, &payload, &isErr, &needRollback, record)
	}
	a.calls++
	a.perTool[t.Name]++
	// MR-03：若启用了写栅栏，执行前先将 tool_calls 登记为 running，供单写事务内 WriteFence 校验
	if s.WriteFence != nil {
		tc.Status = "running"
		preCtx := context.WithoutCancel(ctx)
		if err := g.db.Write(preCtx, func(tx *store.Tx) error { return store.Insert(preCtx, tx, &tc) }); err != nil {
			g.log.Error("预写入工具调用记录失败", "tc", tc.ID, "err", err)
			tc.Status, tc.Reason, payload.text, isErr = "error", "TOOL_FAILED", controlText[CtlFailed], true
			return payload.text, nil, true
		}
		preInserted = true
		tc.Status = "ok"
	}
	res, err := g.run(ctx, t, Call{
		ID: tc.ID, Att: s.Att, Wak: s.Wak, Ses: s.Ses, BatID: s.BatID, Manifest: s.Manifest,
		Chat: s.Chat, Kind: s.Kind, Args: args, VisionEnabled: s.VisionEnabled, StickersEnabled: s.StickersEnabled,
		Audience: s.Audience, CanWriteBatch: s.CanWriteBatch, WriteFence: s.WriteFence,
	})
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	var ae ArgError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		tc.Status, tc.Reason, payload.text, isErr = "timeout", "TOOL_TIMEOUT", controlText[CtlTimeout], true
		needRollback = true
	case errors.As(err, &ae):
		tc.Status, tc.Reason, payload.text, isErr = "error", "TOOL_BAD_ARGS", controlText[CtlBadArgs]+ae.Msg, true
		needRollback = true
	case err != nil:
		g.log.Error("工具出错", "tool", t.Name, "tc", tc.ID, "err", err) // 内部细节只进日志，不告诉她
		tc.Status, tc.Reason, payload.text, isErr = "error", "TOOL_FAILED", controlText[CtlFailed], true
		needRollback = true
	default:
		for k, v := range res.Meta {
			tc.Meta[k] = v
		}
		if res.Reason != "" {
			tc.Reason = string(res.Reason)
		}
		var withheldNoSrc, withheldVis int
		payload, withheldNoSrc, withheldVis = g.buildPayload(ctx, s, res.Items, t.MaxResultTokens, &tc)
		if withheldNoSrc > 0 {
			tc.Meta["withheld_no_source"] = withheldNoSrc
			g.log.Error("工具返回的内容缺少来源，已删除", "tool", t.Name, "tc", tc.ID, "n", withheldNoSrc)
		}
		if withheldVis > 0 {
			tc.Meta["withheld_not_visible"] = withheldVis
			g.log.Error("工具返回的内容未通过可见性检查，已删除", "tool", t.Name, "tc", tc.ID, "n", withheldVis)
		}
		if res.IsError {
			tc.Status, isErr = "error", true
			needRollback = true
		}
	}
	return g.reserveAndCommit(ctx, a, &tc, &payload, &isErr, &needRollback, record)
}

var errVisibilityDenied = errors.New("visibility denied")

func setSentImageMeta(meta map[string]any, imgs []ImagePart, imgTokens int64) {
	meta["sent_images"] = len(imgs)
	meta["sent_img_tokens"] = imgTokens
	var totalBytes int
	for _, im := range imgs {
		totalBytes += len(im.Data)
	}
	meta["sent_bytes"] = totalBytes
	if len(imgs) == 1 {
		meta["sent_w"] = imgs[0].Width
		meta["sent_h"] = imgs[0].Height
		meta["sent_mime"] = imgs[0].MIME
	} else {
		delete(meta, "sent_w")
		delete(meta, "sent_h")
		delete(meta, "sent_mime")
	}
}

// reserveAndCommit 在最终交付集上执行：全局预留 -> 预算收尾同步清空交付内容 -> 事务内撤回复查与会话级接触集持久化（IMG-04、V-C03、V-C04）。
func (g *Gateway) reserveAndCommit(ctx context.Context, a *attempt, tc *store.ToolCall, payload *deliveredPayload, isErr *bool, needRollback *bool, record func() (string, []ImagePart, bool)) (string, []ImagePart, bool) {
	est := int64(tokens(payload.text)) + payload.imgTokens
	tc.Meta["est_tokens"] = est
	setSentImageMeta(tc.Meta, payload.images, payload.imgTokens)
	if a.spec.Usage != nil {
		if err := a.spec.Usage.ToolResult(ctx, est); err != nil {
			closingText := controlText[CtlBudgetClosing]
			if a.closing && tc.Status != "denied" {
				g.log.Warn("收尾后预留仍失败", "tc", tc.ID, "err", err)
			}
			a.closing = true
			*needRollback = true
			tc.Status, tc.Reason, *isErr = "budget_closing", "TOOL_BUDGET_CLOSING", true
			*payload = deliveredPayload{text: closingText}
			setSentImageMeta(tc.Meta, nil, 0)
			tc.Meta["est_tokens"] = int64(tokens(closingText))
			_ = a.spec.Usage.ToolResult(ctx, int64(tokens(closingText))) // 收尾文字很短，在收尾余量中
			return record()
		}
		tc.Reserved = est
	}

	// IMG-04 复核 & V-C03 & M-C03/M-C04：在同一写事务内完成交付前撤回/归属复查与会话级接触集持久登记（session_injections）
	needMediaTx := len(payload.mediaSources) > 0 && (a.spec.VisibilityTx != nil || a.spec.Ses != "" || a.spec.Kind == "free_time" || a.spec.Kind == "reflection_main")
	needMemTx := len(payload.memories) > 0 && (a.spec.CommitMemoriesTx != nil || a.spec.Ses != "" || a.spec.Kind == "free_time" || a.spec.Kind == "reflection_main")
	track := tc.Tool == "history_search" || tc.Tool == "plan_list" || tc.Tool == "attention_list"
	if needMediaTx || needMemTx || len(payload.backfill) > 0 || track && len(payload.sources) > 0 {
		now := g.clock.Now()
		err := g.db.Write(ctx, func(tx *store.Tx) error {
			log := visibility.ExposureLog{Ctx: ctx, Tx: tx, Ses: visibility.ExposureKey(a.spec.Kind, a.spec.Ses, a.spec.Att), Att: a.spec.Att, At: now}
			for _, dm := range payload.memories {
				log.Add("memory", dm.MemID, dm.VerID)
			}
			if len(payload.mediaItems) != len(payload.images)+payload.mediaTextCount {
				log.Incomplete = true
			}
			for i, sources := range payload.mediaItems {
				kind := "image"
				if i < payload.mediaTextCount {
					kind = "media"
				}
				hasMessage := false
				for _, src := range sources {
					if ref, ok := strings.CutPrefix(src, "msg:"); ok {
						log.Add(kind, ref, "")
						hasMessage = true
					}
				}
				if !hasMessage {
					log.Incomplete = true
				}
			}
			versions := make(map[string]string, len(payload.backfill))
			for _, row := range payload.backfill {
				versions[fmt.Sprintf("msg:%d", row.MsgSeq)] = row.MsgRef
			}
			for _, src := range payload.sources {
				switch tc.Tool {
				case "history_search":
					log.Add("message", strings.TrimPrefix(src, "msg:"), versions[src])
				case "attention_list":
					chat, ver, _ := strings.Cut(strings.TrimPrefix(src, "attention:"), "@")
					log.Add("attention", chat, ver)
				case "plan_list":
					if key, ok := strings.CutPrefix(src, "plan:"); ok {
						id, ver, _ := strings.Cut(key, "@")
						if a.spec.Audience.Kind != "maintainer" && a.spec.Kind != "reflection_main" && a.spec.Kind != "free_time" {
							p, found, err := store.Get[store.PlanVersion](ctx, tx, `plan_id=? AND ver_id=? AND target_chat=? AND state='scheduled'
								AND (ver_id IN (SELECT ver_id FROM plans WHERE state='scheduled') OR ver_id IN
								(SELECT staged_ver_id FROM batch_entities WHERE bat_id=? AND entity_type='plan'))`, id, ver, a.spec.Chat, a.spec.BatID)
							if err != nil || !found || !visibility.PlanVisible(ctx, tx, id, ver, p.ExposureComplete, a.spec.Chat) {
								return errVisibilityDenied
							}
						}
						log.Add("plan", id, ver)
					}
				}
			}
			if err := log.Finish(); err != nil {
				return err
			}
			if len(payload.backfill) > 0 {
				if a.spec.VisibilityTx != nil {
					src := make([]string, 0, len(payload.backfill))
					for _, m := range payload.backfill {
						src = append(src, fmt.Sprintf("msg:%d", m.MsgSeq))
					}
					if err := a.spec.VisibilityTx(ctx, tx, a.spec.Chat, src); err != nil {
						return fmt.Errorf("%w: %v", errVisibilityDenied, err)
					}
				}
				if err := CommitBackfill(ctx, tx, a.spec.Att, a.spec.Manifest, tc.ID, payload.backfill); err != nil {
					return err
				}
			}
			if needMediaTx {
				if a.spec.VisibilityTx != nil {
					if err := a.spec.VisibilityTx(ctx, tx, a.spec.Chat, payload.mediaSources); err != nil {
						return fmt.Errorf("%w: %v", errVisibilityDenied, err)
					}
				}
				if a.spec.Ses != "" {
					seen := make(map[string]bool, len(payload.mediaSources))
					for _, src := range payload.mediaSources {
						if src == "" || seen[src] {
							continue
						}
						seen[src] = true
						inj := store.Injection{
							SesID:   a.spec.Ses,
							Kind:    "tool_media",
							Key:     src,
							Ref:     tc.ID,
							Outcome: "included",
							AttID:   a.spec.Att,
							At:      now,
						}
						if err := store.Insert(ctx, tx, &inj); err != nil {
							return err
						}
					}
				}
			}
			if needMemTx {
				if a.spec.CommitMemoriesTx != nil {
					if err := a.spec.CommitMemoriesTx(ctx, tx, a.spec.Ses, a.spec.Att, a.spec.Audience, a.spec.BatID, payload.memories, now); err != nil {
						return err
					}
				} else if a.spec.Ses != "" {
					hasPriv := false
					for _, dm := range payload.memories {
						kind := "memory"
						if dm.IsPrivateInjection {
							kind = "private_memory"
							hasPriv = true
						}
						inj := store.Injection{
							SesID:   a.spec.Ses,
							Kind:    kind,
							Key:     dm.MemID,
							Ref:     dm.VerID,
							Outcome: "included",
							AttID:   a.spec.Att,
							At:      now,
						}
						if err := store.Insert(ctx, tx, &inj); err != nil {
							return err
						}
					}
					if hasPriv {
						if _, err := store.Update[store.Session](ctx, tx,
							map[string]any{"first_private_injection_at": store.Ms(now)},
							"ses_id = ? AND first_private_injection_at = 0", a.spec.Ses); err != nil {
							return err
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			*payload = deliveredPayload{}
			setSentImageMeta(tc.Meta, nil, 0)
			switch {
			case errors.Is(err, errVisibilityDenied):
				tc.Status, tc.Reason = "denied", "MEDIA_NOT_VISIBLE"
				payload.text = controlText[CtlNotFound]
				tc.Meta["withheld_not_visible"] = 1
			case errors.Is(err, ErrMemoryVisibilityDenied):
				tc.Status, tc.Reason = "denied", "MEM_NOT_VISIBLE"
				payload.text = controlText[CtlNotFound]
				tc.Meta["withheld_not_visible"] = 1
			default:
				g.log.Error("登记工具接触集失败，中止内容交付", "tc", tc.ID, "ses", a.spec.Ses, "err", err)
				tc.Status, tc.Reason, *isErr = "error", "TOOL_FAILED", true
				payload.text = controlText[CtlFailed]
			}
			return record()
		}
	}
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

// buildPayload 按 10 §6.1（IMG-04）在同一批结构化项上依次执行：
// 1. 来源非空检查（控制项禁止带图；内容项无论纯文字或图文，缺来源整项扣留）；
// 2. 可选网关级可见性兜底检查；
// 3. 单工具 MaxResultTokens 上限（纯文本按行截断；图片项不可字节截断，装不下则整项舍弃并追加控制提示）。
func (g *Gateway) buildPayload(ctx context.Context, spec OpenSpec, items []Item, maxResultTokens int, tc *store.ToolCall) (deliveredPayload, int, int) {
	var textBuf strings.Builder
	var imgs []ImagePart
	var mediaSources []string
	var mediaItems [][]string
	mediaTextCount := 0
	addMedia := func(src []string) {
		mediaSources = append(mediaSources, src...)
		mediaItems = append(mediaItems, src)
	}
	var imgTokens int64
	withheldNoSrc, withheldVis := 0, 0
	imgDropped := false

	type validItem struct {
		text     string
		image    *ImagePart
		media    bool
		sources  []string
		backfill *BackfillMeta
		memory   *DeliveredMemory
	}
	valid := make([]validItem, 0, len(items))
	for _, it := range items {
		if it.Control != "" {
			if it.Image != nil || it.Media {
				withheldNoSrc++
				continue
			}
			valid = append(valid, validItem{text: controlText[it.Control]})
			continue
		}
		if len(it.Sources) == 0 {
			withheldNoSrc++
			continue
		}
		if spec.Visibility != nil {
			if err := spec.Visibility(ctx, spec.Chat, it.Sources); err != nil {
				withheldVis++
				continue
			}
		}
		valid = append(valid, validItem{text: it.Text, image: it.Image, media: it.Media, sources: it.Sources, backfill: it.Backfill, memory: it.Memory})
	}

	// 先逐条拼入纯文字项，精确跟踪未被 maxResultTokens 截断淘汰的记忆交付集（M-C03）
	var sources []string
	var backfill []BackfillMeta
	addDeliveredText := func(it validItem, delivered string) {
		if delivered != "" {
			sources = append(sources, it.sources...)
			if it.media {
				addMedia(it.sources)
				mediaTextCount++
			}
		}
		if it.backfill == nil || delivered == "" {
			return
		}
		m := *it.backfill
		m.Partial = m.Partial || delivered != m.FullText
		m.FullText = delivered
		backfill = append(backfill, m)
	}
	var memories []DeliveredMemory
	truncated := false
	for _, it := range valid {
		if it.image != nil || it.text == "" {
			continue
		}
		candidate := it.text
		if textBuf.Len() > 0 {
			candidate = "\n" + candidate
		}
		if maxResultTokens > 0 && tokens(textBuf.String()+candidate) > maxResultTokens {
			truncated = true
			if textBuf.Len() == 0 {
				textBuf.WriteString(clip(it.text, maxResultTokens))
				addDeliveredText(it, textBuf.String())
				if it.memory != nil {
					memories = append(memories, *it.memory)
				}
			}
			break
		}
		textBuf.WriteString(candidate)
		addDeliveredText(it, it.text)
		if it.memory != nil {
			memories = append(memories, *it.memory)
		}
	}

	text := textBuf.String()
	if truncated {
		if text != "" {
			text += "\n"
		}
		text += controlText[CtlTruncated]
		tc.Status, tc.Reason = "truncated", "TOOL_RESULT_TRUNCATED"
	}

	// 图文项作为原子单元按剩余单工具额度决定是否纳入（装不下则图片与其说明文字一起舍弃，V-C04）
	curTokens := int64(tokens(text))
	for _, it := range valid {
		if it.image == nil {
			continue
		}
		est := it.image.EstTokens
		if est <= 0 {
			est = 200
		}
		captionTokens := int64(tokens(it.text))
		if maxResultTokens > 0 && curTokens+captionTokens+est > int64(maxResultTokens) {
			imgDropped = true
			continue
		}
		if it.text != "" {
			if text != "" {
				text += "\n"
			}
			text += it.text
		}
		cp := *it.image
		cp.EstTokens = est
		imgs = append(imgs, cp)
		addMedia(it.sources)
		imgTokens += est
		curTokens += captionTokens + est
	}
	if imgDropped {
		if text != "" {
			text += "\n"
		}
		text += controlText[CtlMediaTruncated]
		tc.Status, tc.Reason = "truncated", "TOOL_RESULT_TRUNCATED"
	}
	if text == "" && len(imgs) == 0 {
		text = controlText[CtlNotFound]
	}
	return deliveredPayload{sources: sources, backfill: backfill, text: text, images: imgs, mediaSources: mediaSources,
		mediaItems: mediaItems, mediaTextCount: mediaTextCount, memories: memories, imgTokens: imgTokens}, withheldNoSrc, withheldVis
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
