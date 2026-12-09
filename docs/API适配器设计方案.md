# API 大脑适配器设计方案（OpenAI 协议层 + 多方言兼容 + 独立代理）

日期：2026-12-08 · 定稿 v1.0（设计评审归档，已闭环 API-01～API-08、R1～R5、R2-a～R2-c，按 §9.1 实施）  
相关代码：`internal/brain`、`internal/brain/driver/openai`（新增）、`internal/brain/driver/antigravity`、`internal/config`、`internal/app`、`internal/wake`、`internal/digest`、`internal/ctxbuild`、`internal/ops`、`cmd/bridge`

---

## 1. 背景与目标

在已有 `brain.Driver` 底座（`claude`、`antigravity` 两个 CLI 驱动）之上，新增一个 **Go 原生 HTTP/SSE API 驱动**，并补齐 `driver/antigravity` 的常驻瘦身适配，满足：

1. **统一 OpenAI 协议入口**：上层以标准 OpenAI Chat Completions 协议（`POST /v1/chat/completions` + SSE 流式 + `tool_calls`）为核心抽象，向下通过“方言/兼容层（Dialect & Quirks）”适配不同厂商与中转站，而不是为每家厂商复制一套驱动。
2. **多端点并存与热切换**：支持同时配置多个命名 API 端点（如 `api:deepseek`、`api:openrouter`、`api:gemini`、`api:relay`），可通过 `/brain use <name>` 与 `claude` / `antigravity` 之间热切换。
3. **独立代理隔离**：每个 API 端点独立配置 `proxy`（直连 / 继承容器代理 / 指定独立代理 URL），互不影响，也不影响 QQ（直连）与 `claude` / `antigravity`。
4. **复用现有安全与账本不变量**：
   - 完整遵守 R1（共享/私有状态分离、`brain_provider_states` 按 provider 隔离）、R2（`BeforeDeliver` → `reservation_runs` → `UsageKnown` 单源结算）、R3（`allow_prod` 启用门槛）。
   - 工具调用全部经本地回环 MCP 网关（`req.MCPServerURL` + Bearer Token），不暴露任何本地文件/Shell 权限，并严格受 `req.MaxTurns`、`req.Deadline` 与 `req.MaxOutputTokens` 硬控制。

---

## 2. 总体架构

```text
internal/brain/driver/openai/
├── driver.go          # 实现 brain.Driver（Name / Capabilities / ReadyCheck / CheckHealth / Invoke）
├── transport.go       # 独立代理 http.Client 构建（direct / inherit / custom URL）与健康探测
├── dialect.go         # 协议方言预设、互斥用量换算与特殊字段兼容表（Dialect & Quirks）
├── wire_openai.go     # OpenAI Chat Completions 请求构造、SSE 解析、tool_calls 分片与签名保留
├── wire_anthropic.go  # （可选 Phase B）原生 Anthropic Messages 协议转换器
├── mcp_client.go      # 调用本地网关 req.MCPServerURL（tools/list、tools/call）的直连轻量客户端
├── errors.go          # HTTP 状态码 / 厂商错误体 → brain.ErrorClass + Retry-After 解析归一
└── driver_test.go     # 基于 httptest.Server 的全链路单测（流式、工具循环、代理、方言、结算、错误）
```

### 2.1 `Capabilities` 声明与契约对齐

与 CLI 驱动相比，原生 API 驱动具备更强的确定性控制：

| 能力项 | 取值 | 说明 |
| --- | --- | --- |
| `SupportsResume` | `false`（首版） | HTTP API 本身无服务端会话 ID；`ctxbuild` 在 `SupportsResume == false` 时会自动按全量上下文组装（符合既有 R1 契约）；`Engine` 亦不会对该驱动发起基于会话续接的 `format_fix`。后续若接 Responses API (`previous_response_id`) 可按方言开启。 |
| `SupportsSystemFile` | `true` | 直接以 `system` / `developer` 消息传入 `req.SystemPrompt`。 |
| `SupportsPerRequestUsage` | `compat.stream_include_usage`（默认 `true`） | 开启时逐次 HTTP 请求经 `sink.OnRequestUsage` 上报**互斥换算后的增量**，段末经 `Engine` 调用 `RunEnd` 校正输出；若设为 `false`，走 `RunEndTotal` 按段增量结算；若任一已交付请求未返回 `usage`，严格置 `UsageKnown = false` 保守结算（R2，见 §4.1、§6）。 |
| `SupportsHardOutCap` | `true` | 请求体由驱动构造**唯一且受保护**的输出上限字段（`max_tokens` 或 `max_completion_tokens`，`extra_body` 禁止覆盖，见 §4.1）；默认上限与 `usage.Ledger.OutCap` 对齐，概要调用强制传入 `800`，可安全用于积压概要 `digest`。 |
| `SupportsRateLimitWindow` | `false` | 不向 `pro_windows` 写入假使用率窗口；遇到 `429` 时解析 `Retry-After` / `x-ratelimit-reset-*` 并通过 `InvokeResult.RetryAt` → `Result.RetryAt` 写回 `brain_provider_states[provider].retry_at`（见 §6.3）。 |

---

## 3. 配置模型（`config.toml` + `.env`）

### 3.1 `config.toml` 示例

```toml
[brain]
provider = "api:deepseek"   # 支持 "claude" | "antigravity" | "api:<name>"
# 可选：跨驱动独立指定积压概要（internal/digest）的执行方，例如主聊天用 antigravity，概要用支持硬上限的轻量 API
# digest_provider = "api:deepseek"
# digest_model = "deepseek-chat"

# 每个 API 端点独立配置，支持多个并存
[brain.api.deepseek]
dialect = "deepseek"                      # openai | deepseek | gemini | qwen | openrouter | anthropic | custom
base_url = "https://api.deepseek.com/v1"
api_key_env = "DEEPSEEK_API_KEY"          # 从 runtime/bridge/.env 读取，config.toml 不写明文密钥
allow_prod = true
proxy = "direct"                          # "direct"（直连）| "inherit"（继承容器 HTTPS_PROXY）| "http://..." | "socks5://..."
max_output_tokens = 0                     # 0 表示采用账本默认上限 ledger.OutCap（4000）；非零时必须 <= ledger.OutCap
model_chat = "deepseek-chat"
model_chat_low = "deepseek-chat"
model_digest = "deepseek-chat"
model_check = "deepseek-chat"

[brain.api.openrouter]
dialect = "openrouter"
base_url = "https://openrouter.ai/api/v1"
api_key_env = "OPENROUTER_API_KEY"
allow_prod = true
proxy = "http://host.docker.internal:10808"   # 仅此 API 走指定代理
model_chat = "anthropic/claude-sonnet-4"
model_chat_low = "google/gemini-2.5-flash"
model_digest = "google/gemini-2.5-flash"
model_check = "google/gemini-2.5-flash"
extra_headers = { "HTTP-Referer" = "https://example.local", "X-Title" = "qq-bridge" }

# 可选：对任意预设做细粒度字段覆盖
[brain.api.openrouter.compat]
max_tokens_field = "max_tokens"           # ""（按方言默认）| "max_tokens" | "max_completion_tokens"
system_role = "system"                    # ""（按方言默认）| "system" | "developer"
stream_include_usage = true
reasoning_effort = ""                     # "" | "low" | "medium" | "high"
strip_reasoning_content = true            # 忽略 delta.reasoning_content，只记日志不发到 QQ
# extra_body = { enable_thinking = false } # 禁止包含 model / messages / tools / stream / stream_options / max_tokens / max_completion_tokens / n
```

### 3.2 凭证安全（`.env`）与启动校验

- 所有 API Key 统一存放在权限 `600` 的 `runtime/bridge/.env` 中；`config.toml` 只通过 `api_key_env` 引用环境变量名。
- `config.LoadEnv` 增加通用 `APIKeys map[string]Secret`（按配置中声明的 `api_key_env` 白名单加载），沿用 `Secret.String() == "<已设置>"` 规则，永不打印明文。
- 不依赖 `os.Environ()` 里的全局 Key，避免与 `CheckEnvironment()`（禁止 `ANTHROPIC_API_KEY` 泄漏给 `claude` CLI）冲突。
- `config.Validate()` 启动期强制校验：
  - `api:<name>` 的 `<name>` 非空且仅含 `[a-z0-9_-]`，`base_url` 为合法 `http`/`https` URL，`proxy` 语法合法（§5.1）。
  - `max_output_tokens` 不得为负且不得超过 `ledger.OutCap`（默认 `4000`）。
  - `compat.max_tokens_field` 仅允许 `""` / `"max_tokens"` / `"max_completion_tokens"`；`compat.extra_body` 若包含任一受保护字段直接报错（§4.1）。
  - 若 `[brain].digest_provider` 非空，必须指向已定义的驱动名（`claude` / `antigravity` / 已配置的 `api:<name>`）。

---

## 4. 协议方言与特殊字段兼容（Dialect & Quirks）

不同 OpenAI 兼容服务在细节上有明显差异，通过 `DialectSpec` 集中收敛，避免在主流程里散落 `if vendor == ...`：

| 兼容维度 | `openai` | `deepseek` | `gemini` (OAI 兼容) | `qwen` (DashScope) | `openrouter` |
| --- | --- | --- | --- | --- | --- |
| 输出上限字段（唯一） | `max_completion_tokens`（可覆盖为 `max_tokens`） | `max_tokens` | `max_tokens` | `max_tokens` | `max_tokens` |
| System 角色 | `developer` / `system` | `system` | `system` | `system` | `system` |
| 流式用量开关 | `stream_options.include_usage=true` | 支持 | 支持 | 支持 | 支持 |
| `prompt_tokens` 是否包含缓存 | **是**（需扣减，互斥换算） | **是**（需扣减） | **是**（需扣减） | **是**（需扣减） | **是**（需扣减） |
| 缓存命中字段 | `prompt_tokens_details.cached_tokens` | `prompt_cache_hit_tokens` | `prompt_tokens_details.cached_tokens` | `prompt_tokens_details.cached_tokens` | `prompt_tokens_details.cached_tokens` |
| 思考/推理字段 | `reasoning_effort` | 响应 `delta.reasoning_content` 剥离 | `reasoning_effort` / `extra_body` | `enable_thinking`（via `extra_body`） | `reasoning` / 响应 `reasoning` 剥离 |
| 多轮工具调用 | 标准 `tools` + `tool_calls` | 标准（R1 推理模型需注意 `reasoning_content` 回传或关闭工具） | 补齐空 `tool_call_id` **并原样保留回传 `extra_content.google.thought_signature`** | 标准 | 标准 |
| 错误体格式 | `{"error":{"message","type","code"}}` | 同 OpenAI | 偶发数组或 Google Error 包装 | 同 OpenAI / `code` | 同 OpenAI + `metadata.raw` |

### 4.1 关键兼容细节（含 API-01、API-04、API-06 修订）

1. **`reasoning_content` 防泄漏**：流式解析同时识别 `delta.reasoning_content`、`delta.reasoning` 与 `<think>...</think>`（可配置是否剥离），仅写入 `r<N>.stream.jsonl` 诊断日志，绝不拼入 `InvokeResult.Text`，防止内部思考过程直接发到 QQ 群。
2. **用量互斥换算与账本对齐（API-01）**：
   - `usage.Ledger.Weighted` 按 `Input*1.0 + CacheWrite*1.25 + CacheRead*0.1 + Output*5.0` 分别加权，四项必须**严格互斥**，禁止将缓存命中重复计入 `Input`。
   - `DialectSpec` 显式声明 `PromptIncludesCache bool`（所有 OpenAI 兼容方言均为 `true`；Phase B 原生 Anthropic 方言为 `false`，与现有 `claude`/`antigravity` CLI 语义一致，其中实测 `agy 1.5.25` 的 `input_tokens` 本身已不含 `cache_read_tokens`）：
     - `CacheRead` = 优先 `usage.prompt_tokens_details.cached_tokens`，否则 `usage.prompt_cache_hit_tokens`（DeepSeek）。
     - `CacheWrite` = `usage.prompt_tokens_details.cache_creation_tokens` 或 `usage.cache_creation_input_tokens`（存在时取值，否则 `0`）。
     - 当 `PromptIncludesCache == true`：`Input = max(0, usage.prompt_tokens - CacheRead - CacheWrite)`。
     - 当 `PromptIncludesCache == false`：`Input = usage.prompt_tokens`（原生 Anthropic 为 `input_tokens`）。
     - `Output = usage.completion_tokens`（OpenAI 口径已包含 `completion_tokens_details.reasoning_tokens`，不重复叠加）。
   - **换算核对例**：上游返回 `prompt_tokens=1000, cached_tokens=800, cache_write=0, completion_tokens=100` → 归一后 `brain.Tokens{Input: 200, CacheWrite: 0, CacheRead: 800, Output: 100}`：
     - 逐请求暂记（`OnRequestUsage`）：入账 `Input=200, CacheRead=800, Output=capOf(r0)`，暂记加权 `200*1.0 + 800*0.1 + capOf(r0)*5.0`；
     - 段末校正（`RunEnd`）：输出替换为实际 `100`，最终结算加权 `200*1.0 + 800*0.1 + 100*5.0 = 780`（杜绝重复计入导致的 `1580` 虚高）。
3. **输出硬上限默认值与 `extra_body` 保护（API-04）**：
   - **有效上限来源**：
     - 当 `req.MaxOutputTokens > 0`（如 `digest` 显式传 `800`）：使用 `req.MaxOutputTokens`。
     - 当 `req.MaxOutputTokens == 0`（如普通聊天、`/check` 省略该字段）：使用驱动默认值 `defaultMaxOutputTokens`，由 `app.Build` 注入 `usage.Ledger.OutCap`（默认 `4000`，与 `claude.New()` 及账本预留 `RequestBound` 保持完全一致）；若端点在 `config.toml` 配置了非零 `max_output_tokens`，允许更小但**不得大于 `ledger.OutCap`**（`config.Validate()` 拦截）。
   - **受保护字段白名单（含 R3 修订）**：首版严格按单候选（`n=1`）实现。`compat.extra_body` 禁止包含以下顶层键（启动期 `config.Validate()` 直接报错，构造请求时也做二次防御）：
     `model`、`messages`、`tools`、`stream`、`stream_options`、`max_tokens`、`max_completion_tokens`、`n`。
   - **唯一上限字段与单候选语义**：`wire_openai.go` 先写入已校验的 `extra_body`，最后按 `compat.max_tokens_field`（未覆盖时取方言默认）写入**且仅写入一个**输出上限字段，且绝不输出 `n > 1`（默认省略即 OpenAI 单候选语义），确保单次请求不会通过多候选放大输出 token 突破账本预留，严格维持 `Capabilities().SupportsHardOutCap == true`。
4. **Gemini 工具续轮 `thought_signature` 保留（API-06）**：
   - `wire_openai.go` 的流式工具调用拼装结构保留原始扩展字段：
     ```go
     type wireToolCall struct {
         ID           string          `json:"id"`
         Type         string          `json:"type"`
         Function     wireFunction    `json:"function"`
         ExtraContent json.RawMessage `json:"extra_content,omitempty"` // 原样保存 extra_content.google.thought_signature 等
     }
     ```
   - 解析 SSE `delta.tool_calls[i]` 时，按 `index` 合并分片：若某分片携带非空 `extra_content`（如 `{"google":{"thought_signature":"..."}}`），按原始 JSON 原样保存不丢失子字段；若 `id` 缺失，按本轮确定性序号生成兜底 ID（如 `call_<turn>_<index>`）。
   - 工具执行完毕构造续轮 `messages` 时，assistant 消息的 `tool_calls` 数组原样回传每条调用的 `id`、`type`、`function` 与 `extra_content`，并紧随对应 `role: "tool", tool_call_id: tc.ID` 结果消息，避免 Gemini OpenAI 兼容端点因缺失 `thought_signature` 返回 HTTP 400。
5. **原生非 OpenAI 协议扩展点**：`wireCodec` 抽象为接口（`EncodeRequest` / `DecodeStream`），首版内置 `openaiCodec`；后续 Phase B 需要原生 Anthropic Messages 或 Google Gemini REST 时，只需增加 `wire_*.go` 并按 `dialect` 路由，无需改动上层调度、工具循环、代理和账本逻辑。

---

## 5. 独立代理设计（Per-API Proxy）

每个 `openai.Driver` 实例持有自己独立的 `*http.Client` 与 `*http.Transport`：

| `proxy` 配置值 | `http.Transport.Proxy` 行为 | 典型场景 |
| --- | --- | --- |
| `"direct"` | `Proxy: nil`（显式忽略容器 `HTTP_PROXY` / `HTTPS_PROXY`） | DeepSeek、通义千问、硅基流动、国内自建中转 |
| `"inherit"` 或 `""` | 使用容器 `HTTPS_PROXY` + `NO_PROXY` | 复用宿主机默认代理 |
| `"http://host:port"` / `"https://..."` | `http.ProxyURL(u)` | 仅给特定海外 API 走指定 HTTP 代理 |
| `"socks5://host:port"` / `"socks5h://..."` | 自定义 `DialContext`（SOCKS5） | 仅给特定 API 走 SOCKS5 节点 |

### 5.1 关键边界

- **本地 MCP 网关永远直连**：`mcp_client.go` 调用 `req.MCPServerURL`（`127.0.0.1`）使用独立的无代理 `http.Client`（`Proxy: nil`），绝不走该 API 的上游代理。
- **代理健康检查隔离**：`CheckHealth(ctx)` 使用该 API 自己的 `http.Client` 对 `base_url`（或 `probe_url`）发起轻探测（不带密钥、5 秒超时），只影响 `brain_provider_states["api:<name>"]` 的 `proxy_down` 状态，绝不污染其他驱动。
- **代理 URL 校验**：在 `config.Validate()` 阶段校验 `proxy` 语法合法性（仅允许 `""` / `"direct"` / `"inherit"` / `http` / `https` / `socks5` / `socks5h`），错误配置启动即报错。

---

## 6. 工具循环、R2 结算与限流写回契约（含 API-05、API-07 修订）

### 6.1 工具发现与多轮循环

1. **工具发现**：若 `len(req.AllowedTools) > 0` 且 `req.Kind != "format_fix"`，向本地 `req.MCPServerURL` 发 `tools/list`（带 `Authorization: Bearer <req.MCPBearerToken>`），只保留名称在 `req.AllowedTools` 白名单中的工具，转换成 OpenAI `tools` JSON Schema。
2. **`format_fix` 防护**：`req.Kind == "format_fix"` 时不传 `tools`；若模型仍幻觉出 `tool_calls`，立即中止并返回 `ErrInvalidOutput`（且按已交付规则结算）。
3. **循环上限与超时**：循环次数严格受 `req.MaxTurns` 限制，整体受 `req.Deadline` 控制；工具调用超时与截断沿用 `req.MCPTimeout` 与现有网关约束。
4. **日志落盘**：每轮请求摘要（脱敏，不含 API Key 与 Bearer Token）与原始 SSE 事件写入 `req.AttemptDir/r<N>.stream.jsonl`。

### 6.2 多轮 HTTP 调用的 R2 整段交付与结算规则（API-05）

一次 `Invoke`（一个 `RunRecord` 运行段）可能因工具续轮发出多次上游 HTTP 请求（记为 Call #1, Call #2, ...）。为严格遵守 `Engine.runSegment` + `usage.Tracker.SettleAttempt` 的 R2 单源结算不变量，定义如下状态机：

1. **交付前登记**：发起 Call #1 前调用 `req.BeforeDeliver(ctx, req.RunNo)`（向 `reservation_runs` 写入 `Delivered=true, UsageKnown=false`）；若回调失败立即中止返回 `ErrDeliveryRecordFailed` 且 `Delivered=false`。
2. **单调交付标志（`deliveredAny`）**：
   - 使用 `httptrace.ClientTrace`（`WroteRequest` 钩子）或确定性建连失败判断区分“确定未送出字节”与“已交付上游”：
     - Call #1 在 TCP 拨号 / 代理建连 / TLS 握手阶段失败且未触发 `WroteRequest` → `deliveredAny` 保持 `false`，返回 `Delivered=false`（`Engine` 调 `CancelDelivering` 撤销交付登记，结算额为 `0`）。
     - 一旦任一请求触发 `WroteRequest`（或非确定性建连失败、收到任何响应头/体）→ `deliveredAny = true`，`deliveredCalls++`。
   - **单调不变量**：`deliveredAny` 一旦置 `true`，**后续任何轮次的错误（包括 Call #2 拨号失败、5xx、断流、超时、超预算取消）都绝对不得把 `out.Delivered` 改回 `false`**。因此 `Engine` 不会误调 `CancelDelivering`，`reservation_runs` 保留 `Delivered=true`。
3. **逐请求用量落账与错误即停（含 R4 修订）**：
   - 每次 HTTP 调用分配段内唯一 `msgID`（`fmt.Sprintf("call-%d:%s", callIdx, respID)`），避免部分中转站省略或复用 `id` 时被 `engineSink.seen` 误去重。
   - 若某次已交付调用成功解析出完整 `usage`（含 `prompt_tokens` 与 `completion_tokens`），按 §4.1 互斥换算得 `callTokens`：
     - 当 `SupportsPerRequestUsage == true` 时，**先**调用 `err := sink.OnRequestUsage(req.Model, msgID, callTokens)`，仅在 `err == nil` 后才递增 `usageCompleteCalls++` 并累加 `totalUsage = totalUsage.Add(callTokens)`。
     - **任何暂记错误都必须立即终止（R4）**：一旦 `OnRequestUsage` 返回非空错误，立即取消当前 HTTP 请求并退出工具循环（绝不执行本轮响应中的工具调用，绝不发起下一轮上游请求），不递增 `usageCompleteCalls`，保持 `out.Delivered = true`、`out.HasResult = false`、`out.UsageKnown = false`，并区分退出原因：
       - `errors.Is(err, brain.ErrOverBudgetSignal)` → `out.ErrorClass = brain.ErrOverBudget`, `out.LocalStop = "over_budget"`；
       - 其他错误（如 SQLite 写入失败）→ `out.ErrorClass = brain.ErrCrash`, `out.LocalStop = "usage_record_failed: " + err.Error()`。
     - 当 `SupportsPerRequestUsage == false` 时（走段末 `RunEndTotal`），直接递增 `usageCompleteCalls++` 并累加 `totalUsage`。
4. **整段 `HasResult` 与 `UsageKnown` 裁定**：
   - 仅当整段运行正常终止（无错误、无本地强停）时置 `out.HasResult = true`。
   - **整段用量已知的充要条件**：
     ```go
     out.UsageKnown = deliveredCalls > 0 &&
         usageCompleteCalls == deliveredCalls &&
         out.ErrorClass == brain.ErrNone &&
         out.LocalStop == ""
     ```
   - 结合 `Engine.runSegment`（`internal/brain/runner.go`）与 `Tracker.SettleAttempt`（`internal/usage/ledger.go`）的效果：
     - **场景 1（Call #1 确定未送出）**：`Delivered=false` → `CancelDelivering` → 结算 `0`，预留全额释放。
     - **场景 2（Call #1 + Call #2 均成功且均有 usage）**：`Delivered=true, HasResult=true, UsageKnown=true` → `RunEnd` 将两轮输出合计写回并置 `reservation_runs.usage_known=1` → 按两轮互斥换算后的实际加权值精确结算。
     - **场景 3（Call #1 成功且已有 usage，Call #2 已交付但在 usage 到达前断流/超时/报错）**：`Delivered=true, HasResult=false, UsageKnown=false` → `Engine` 不撤销交付、不调用 `RunEnd` 标已知 → `reservation_runs` 保持 `(Delivered=true, UsageKnown=false)` → `SettleAttempt` 识别 `unknown=true` 并补记差额按 `max(r.Total, actualUsed)` 保守结算，不会漏计 Call #2 费用。
     - **场景 4（Call #1 收到 usage 但 `OnRequestUsage` 返回数据库写入错，R4）**：立即中止循环（不执行后续工具/请求），`Delivered=true, HasResult=false, UsageKnown=false, ErrorClass=ErrCrash, LocalStop="usage_record_failed: ..."` → `reservation_runs` 保持 `(Delivered=true, UsageKnown=false)` → 数据库恢复后 `SettleAttempt` 按预留保守结算（`Unknown=true`），不会因缺失暂记行而少结算。
     - **场景 5（所有调用均正常结束，但中转站丢弃了任一轮的 SSE `usage` chunk）**：`Delivered=true, HasResult=true, UsageKnown=false` → `RunEnd`/`RunEndTotal` 不标记 `usage_known=1` → 同样走保守结算。

### 6.3 HTTP 429 `Retry-After` 写回路径（API-07、R5 修订）

为让唤醒层、独立概要与维护检查 `/check` 都能拿到上游给出的恢复时间，而不向 `pro_windows` 伪造使用率窗口，明确采用 **结果结构传递（`RetryAt`）+ 统一恢复时间选择函数** 路径：

1. **端到端类型与传递链（含 `RunRecord` 中转，R5）**：
   - `brain.InvokeResult` 新增 `RetryAt time.Time`；
   - `brain.RunRecord` 新增 `RetryAt time.Time`：`Engine.runSegment` 将 `ir.RetryAt` 写入返回的 `RunRecord.RetryAt`；
   - `brain.Result` 新增 `RetryAt time.Time`：`Engine.Run` 在 `rec0.ErrorClass != ErrNone` 或 `rec1.ErrorClass != ErrNone` 时，将失败段的 `rec.RetryAt` 写入 `res.RetryAt`；
   - `ctxbuild.DigestError` 新增 `RetryAt time.Time`：`digest.Service.Digest` 将 `res.RetryAt` 写入 `DigestError.RetryAt`。
2. **驱动层解析（`openai/errors.go`）**：
   - 收到 HTTP `429` 时返回 `ErrorClass = brain.ErrRateLimited`，按以下优先级解析等待时间并换算为绝对时刻 `RetryAt`：
     1. 响应头 `Retry-After`：支持非负整数秒（delta-seconds，如 `90`）与 HTTP-date（`http.ParseTime`）；
     2. 厂商常用限流重置头：`x-ratelimit-reset-requests` / `x-ratelimit-reset-tokens`（支持 Go duration 如 `1m30s`、`500ms` 或 Unix 秒级时间戳）；
     3. 若均缺失、不可解析或不晚于当前时间，保持 `RetryAt = time.Time{}`（零值）。
3. **统一恢复时间选择与三入口写回（R5）**：
   - 在 `internal/wake` 中抽取共享事务内辅助函数 `Orchestrator.resolveLimitedRetryAtTx(ctx, tx, provider string, hintRetryAt time.Time) time.Time`：
     1. 若 `hintRetryAt.After(now)`：直接返回 `hintRetryAt`；
     2. 否则若 `o.d.Ledger != nil && o.rt.Capabilities(provider).SupportsRateLimitWindow`：在当前事务 `tx` 内查询 `o.d.Ledger.ProIn(ctx, tx, provider)` 并返回 `p.RetryAt`；
     3. 否则返回零值，交由 `BrainStates.ReportLimitedProvider`（`internal/wake/brainstate.go:376-399`）执行既有指数退避（首次 `probeBackoffMin = 30m`，连续被拒翻倍，上限 `probeBackoffMax = 4h`，持久化在 `brain_provider_states.probe_backoff_ms`）。
   - **三处写回入口共用上述规则，同时各自保留原有事务、租约与版本/代际保护**：
     - **普通唤醒（`wake/attempt.go` `reportClass`）**：保留 `gen` 代际屏障，在写事务内用 `resolveLimitedRetryAtTx(ctx, tx, provider, hintRetryAt)` 调用 `ReportLimitedProvider`；
     - **独立概要（§7.2）**：保留 `(startVer, startRuntimeGen, probe_att)` 校验，在单写事务内用同一规则调用 `ReportLimitedProvider`；
     - **维护检查 `/check`（`wake/check.go` `CheckStart.finish`）**：保留单事务内 `check_att` 比较清零、`c.gen` 代际屏障与 `c.ver` 恢复校验，将 `case bstate == BrainLimited:` 的 `retryAt` 计算改为 `o.resolveLimitedRetryAtTx(ctx, tx, c.provider, res.RetryAt)` 再传入 `ReportLimitedProvider`。
   - **调度隔离效果**：持久化写入 `brain_provider_states[provider].retry_at` 后，到期前该驱动的新唤醒全部延期，到期后由 `gate` 发放单次探测租约；同一时间其他驱动（如端点 B）保持 `healthy` 并照常处理请求。

---

## 7. 运维、热切换与独立概要联动（含 API-02、API-03、API-08 修订）

### 7.1 驱动注册与状态页动态枚举（API-08）

- **注册表扩展**：`app.Build` 遍历 `cfg.Brain.API`（按排序后的名称稳定注册），为每个配置项注册名为 `"api:" + name` 的驱动（如 `api:deepseek`），并在 `brain.Registry` 提供 `Names() []string`（按注册顺序返回全部驱动名）。
- **`config.BrainProfileFor`**：识别 `"api:<name>"` 前缀，返回对应端点的 `ModelChat`、`ModelChatLow`、`ModelDigest`、`ModelCheck`、`AllowProd`。
- **动态枚举状态页（消除硬编码，API-08）**：
  - `internal/wake/admin.go` 的 `BrainStatus(ctx)` **移除 `[]string{"claude", "antigravity"}` 硬编码**，改为动态汇总去重后的有序驱动列表：
    1. `o.rt.ListDrivers()`（`Registry.Names()` 注册顺序，涵盖 CLI 与全部 `api:<name>`）；
    2. 补充当前活动 `snap.Provider`、配置中的 `digest_provider` 及 `cfg.Brain.API` 中定义但未成功注册的端点（以便暴露 `Registered: false`）。
  - `BrainProviderView` 补充 `AllowProd bool` 与 `RetryAt time.Time`；`BrainStatusView` 补充有效概要目标：
    ```go
    type BrainStatusView struct {
        Runtime        RuntimeSnapshot
        DigestProvider string // 实际生效的概要驱动（未单独覆盖时等于 Runtime.Provider）
        DigestModel    string // 实际生效的概要模型
        Effective      store.BrainState
        Shared         store.BrainState
        Providers      []BrainProviderView
    }
    ```
  - `/brain status`（`internal/ops/commands.go`）与 `./ctl doctor`（`cmd/bridge/doctor.go`）均渲染全部驱动的注册/就绪/`allow_prod`/故障状态及恢复时间，并在概要独立配置时明确展示 `概要驱动 -> 概要模型` 对应关系。
- **`/brain` 热切换**：`/brain use api:deepseek`、`/brain model ...` 复用 Phase 1 的 `wake.RuntimeStore` 事务切换与 `/confirm` 确认。

### 7.2 跨驱动独立指定积压概要（`digest_provider` / `digest_model`，含 API-02、API-03、R2、R2-a～R2-c 修订）

当主聊天驱动不支持硬输出上限（例如 `antigravity` 的 `SupportsHardOutCap == false`），或维护者希望把高频轻量任务（积压消息压缩 `<digest>`）分流到便宜快速的轻量 API 模型时，可独立覆盖概要执行方：

1. **有效概要目标与模型优先级（单一准源，R2-c）**：
   - 在 `[brain]` 下新增可选字段 `digest_provider` 与 `digest_model`，并定义统一解析函数 `ResolveDigestTarget(snap RuntimeSnapshot, cfg config.BrainConfig) DigestTarget`，由 **概要执行（`wake` → `ctxbuild.BuildSpec`）、缓存指纹（`chat_digests`）与状态页（`BrainStatus` / `./ctl doctor`）三处共同调用**，杜绝目标或模型漂移：
     ```go
     type DigestTarget struct {
         Provider    string
         Model       string
         Independent bool // 严格由 Provider != snap.Provider 决定
     }
     ```
   - **目标 `Provider` 与 `Independent` 判定**：
     - `cfg.DigestProvider != ""` → `Provider = normalizeProvider(cfg.DigestProvider)`；否则 `Provider = snap.Provider`。
     - `Independent = (Provider != snap.Provider)`。因此当配置了 `digest_provider = "B"` 后若维护者执行 `/brain use B`，`Provider == "B" == snap.Provider`，自动进入 `Independent = false`（复用父唤醒的闸门与探测租约，同驱动故障按 04 §4.7.6 处理）；后续 `/brain use A` 切回 A 时，自动恢复 `Independent = true`。
   - **目标 `Model` 优先级（三种情况全覆盖）**：
     1. 若显式配置了 `cfg.DigestModel != ""`：**始终优先使用 `cfg.DigestModel`**（无论此时 `Provider` 等于还是异于 `snap.Provider`）；
     2. 否则（`cfg.DigestModel == ""`）：
        - 若 `Provider == snap.Provider`（包括 `digest_provider == ""` 及 `digest_provider == snap.Provider` 两种同端点情况）→ 取 `snap.ModelDigest`（响应热切或 `/brain model` 的概要模型覆盖）；
        - 若 `Provider != snap.Provider`（独立端点 B）→ 取 `cfg.BrainProfileFor(Provider).ModelDigest`（为空时回退该端点的 `ModelChat`）。
2. **生产准入、按 provider 的进程内探测防重与版本快照（API-02、R2、R2-a）**：
   - `digest.Service` 注入准入与状态依赖（`AllowProd func(provider string) bool` 与 `DigestState` 接口，由 `wake.BrainStates` 实现）。在发起任何预留或模型请求之前，对本次实际选中的 `prov := in.Provider` 按序校验：
     1. **注册检查**：`cs.Registry().Get(prov)` 必须存在（原实现在未找到时直接跳过能力检查继续往下跑，本次一并修正：未注册直接返回 `CTX_DIGEST_SKIPPED`，发零请求）；
     2. **生产准入检查**：当 `usage.Scope(in.Scope) != usage.ScopeReplay`（即正式群聊/私聊触发的 `ScopeDigest`）时，强制检查 `AllowProd(prov) == true`；未获准生产使用（如 `allow_prod = false`）时直接返回 `CTX_DIGEST_SKIPPED`，发零请求（离线回放 `ScopeReplay` 沿用 `replayGate` 语义，不受 `allow_prod` 阻断）；
     3. **就绪检查**：`drv.ReadyCheck() == nil`（缺失 API Key / 配置非法 / 二进制缺失时直接返回 `CTX_DIGEST_SKIPPED`，发零请求）；
     4. **硬上限门禁**：`drv.Capabilities().SupportsHardOutCap == true`；
     5. **目标驱动健康门禁与共享进程内探测状态（仅 `in.Independent == true` 且 `Scope != ScopeReplay` 时执行；同驱动概要沿用父唤醒已通过的 `gate` 与租约）**：
        - 本服务为单实例单进程部署，独立概要的到期探测是**针对模型端点 B 自身的瞬时状态**，各群/私聊唤醒仅是触发器，**不落盘占用 `brain_provider_states.probe_att` 数据库租约**（从根源消除僵尸数据库租约卡死 `/brain use B` 热切换的风险）。
        - 在 `wake.BrainStates` 内维护轻量的按 `provider` 进程内探测表（`probeMu sync.Mutex` + `digestProbing map[string]bool`，供独立概要与主聊天 `gate` 共用，**热切换 `RuntimeStore.Switch` 不受其阻塞**）：
          - **准入串行化（统一锁序 `SQLite 单写事务 -> probeMu`，杜绝死锁与脏快照竞态）**：独立概要在发起任何请求前，经 `db.Write` 单写事务原子读取最新的 `brain_runtime`（`curSnap`）与 `brain_provider_states[prov]`（无行视为 `healthy, ver=0`），并在同一事务内检查/置位 `probeMu`：
            - 若 `curSnap.Provider == prov`（期间已被切为活动驱动）：直接返回 `CTX_DIGEST_SKIPPED`，发零请求；
            - 若 `ps.State == BrainHealthy` 且 `ps.CheckAtt == ""`：放行（`isProbe = false`，记录 `startVer = ps.Ver`、`startRuntimeGen = curSnap.Gen`）；
            - 若 `ps.State == BrainLimited` 且 `ps.ProbeAtt == ""` 且 `ps.CheckAtt == ""` 且 `(ps.RetryAt.IsZero() || !now.Before(ps.RetryAt))`：加锁 `probeMu`，若 `digestProbing[prov]` 已为 `true` 则直接返回 `CTX_DIGEST_SKIPPED`（发零请求）；否则置 `digestProbing[prov] = true`，放行（`isProbe = true`、`startVer = ps.Ver`、`startRuntimeGen = curSnap.Gen`）；
            - 其余状态（`auth_failed`、`config_error`、`proxy_down`、未到期的 `limited`、或已有主聊天 `probe_att` / `/check` `check_att`）：直接返回 `CTX_DIGEST_SKIPPED`，发零请求。
          - **主聊天 `gate` 协同**：`wake/orchestrator.go` 的 `gate` 本身已在 `db.Write` 单写事务内运行；当活动驱动处于到期 `limited` 准备抢占 `probe_att` 时，增加条件 `!o.brain.IsDigestProbing(snap.Provider)`（同锁序 `SQLite 单写事务 -> probeMu`）。因此若独立概要探测尚在途时维护者执行 `/brain use B`，热切换照常成功，主聊天 `gate` 看到 `IsDigestProbing(B) == true` 暂不重复发探测；待在途概要退出并清除标记后，主聊天立即按 B 当前状态重新准入。
          - **标记持有至写回完成**：独立概要通过 `defer` 保证任意退出路径（含成功、超预算、故障、取消、panic）都在**数据库状态写回事务提交之后**才在 `probeMu` 下 `delete(digestProbing, prov)`。从而后到概要进入 `db.Write` 时必然读到最新提交的 `retry_at` / `state`，不会凭旧快照多发探测。
        - 后台定时 `BrainStates.RunRecovery` 同步覆盖处于 `proxy_down` 的已配置 `digest_provider`，使其在代理恢复后自动回到 `healthy`。
3. **账本交付与端点健康分别裁定、以及版本/代际 CAS 写回（API-03、R2、R2-a、R2-b）**：
   - **独立概要（`in.Independent == true`）的两项正交原则**：
     - **账本交付与端点健康分别裁定（R2-b）**：
       - **账本结算只看 `res.Delivered()`**：确定未送出请求（例如首轮代理建连失败 `Delivered=false` 或预留不足）时，撤销交付登记、结算为 `0`；已交付且用量不完整（例如 `ErrOverBudget`、`ErrTimeout` 或中途断流）时按预留保守结算。
       - **端点健康只看错误分类，不以 `Delivered == true` 为前提**：凡已确认的端点远端故障（`ErrProxyUnavailable`、`ErrAuth`、`ErrRateLimited`，含首轮代理建连失败 `Delivered=false`），均进入下述故障写回分支；纯本地未交付错误（预留不足 `CTX_DIGEST_BUDGET`、`BeforeDeliver` 失败 `ErrDeliveryRecordFailed`、本地配置错 `ErrConfig`）及已交付超预算（`ErrOverBudget`）不修改端点健康状态。
     - **探测态进程内无条件释放（R2-a）**：因独立概要不写数据库 `probe_att`，且 `defer` 在状态写回提交后无条件清除 `digestProbing[prov]`（覆盖 `ErrOverBudget`、预留失败、取消、panic），绝无僵尸数据库租约卡死 `/brain use B`；若在途期间切到 B，旧概要返回后会被下述版本/代际 CAS 拦截，清除标记后主聊天即可按 B 当前状态重新准入。
   - **单写事务内状态与 `retry_at` 分类写回（全部受 `ver == startVer`、`probe_att == ''`、`check_att == ''` 与代际栅栏保护，条件不匹配时放弃写回保留新值；写回提交后再释放 `digestProbing[prov]`）**：
     1. **确认的端点故障（`ErrAuth` / `ErrRateLimited` / `ErrProxyUnavailable`，不论 `Delivered` 为 `true` 或 `false`）**：校验**双重栅栏** ——
        - `brain_provider_states[B].ver == startVer` 且 `probe_att == ''` 且 `check_att == ''`；
        - 读取当前 `brain_runtime`，确认 `!(curSnap.Provider == B && curSnap.Gen != startRuntimeGen)`（防止 B 切为活动驱动后被旧独立概要报错阻断）。
        - 校验通过时，写回 `brain_provider_states[B]`（429 走 §6.3 的 `resolveLimitedRetryAtTx` + `ReportLimitedProvider`；401 / 代理不可达走 `ReportProvider`，如首轮代理建连失败写入 `proxy_down`），**绝不修改 `brain_provider_states[A]` 或共享 `brain_state`**。
     2. **成功或非拒绝终态（`res.OK`、`ErrInvalidOutput`、`ErrOutputCap`、`ErrMaxTurns`）**：若 `isProbe`，在 `!(curSnap.Provider == B && curSnap.Gen != startRuntimeGen)` 且 `WHERE provider = ? AND state = 'limited' AND ver = ? AND probe_att = '' AND check_att = ''` 条件下原子恢复为 `healthy`（`ver = startVer + 1, reason = "", retry_at = 0, probe_backoff_ms = 0`）。
     3. **无结论中断（`ErrTimeout`、`ErrServer`、`ErrCrash`、`context.Canceled`、panic）**：若 `isProbe`，在同样条件下将 `retry_at` 置为 `now + 5m`（`probeInconclusiv`），避免紧循环重探。
     4. **其余所有本地/预算/配置终止（含已交付的 `ErrOverBudget`、账本预留不足、`BeforeDeliver` 失败、`ErrConfig`、`ErrSpawnFailed`、`ErrMCPUnavailable`、`ErrDeliveryRecordFailed`、`ErrSessionLost`、`ErrGated`）**：不改 `brain_provider_states[B]`，由 `defer` 清除进程内 `digestProbing[B]`（其中 `ErrOverBudget` 仍按 `Delivered=true, UsageKnown=false` 走账本保守结算）。
   - 独立概要发生上述任何故障后，本次唤醒**不执行 `release`、不返回 `outDefer`**，直接按无概要继续进入第 4c 步 `Compose` 并由 A 正常回复。
   - **同驱动概要（`in.Independent == false`，即 `prov == snap.Provider`）**：
     - `ctxbuild.DigestError` 携带 `Provider: prov` 与 `RetryAt: res.RetryAt`；`wake/attempt.go` 第 4b 步按 04 §4.7.6 既有语义执行 `release("DIGEST_SHARED_FAULT")`、`o.reportClass(ctx, snap.Provider, snap.Gen, de.Shared, de.RetryAt)` 并返回 `outDefer`，不发注定失败的主请求。
   - **概要后复查闸门（`attempt.go:287-298`，R2 修订）**：
     - 无论概要执行方是 A 还是独立端点 B，只要概要实际执行过（`invoked`），启动 A 的主运行前**一律保留**既有两项复查：
       1. `o.fixGateFor(ctx, snap.Provider, att.ID) != nil`（覆盖全局 `/pause`、共享 `gateway_down` 及 A 自身状态）；
       2. 若 `o.rt.Capabilities(snap.Provider).SupportsRateLimitWindow == true`，**始终复查** `o.d.Ledger.Pro(ctx, snap.Provider)`（因为独立概要 B 运行期间，另一条并发聊天仍可能把 A 的 Pro 使用率推至 `>= 0.9` 或 `Rejected`，而 A 的 `brain_provider_states` 仍为 `healthy`），触达阈值时按 `WAKE_GATED_AFTER_DIGEST` 释放预留并延期本次唤醒。
4. **复用现有缓存与账本不变量（R1 / R2）**：
   - **缓存指纹隔离**：`chat_digests` 指纹已包含 `provider` 与 `model`（Phase 1 已落库，与 `ResolveDigestTarget` 同源），切换 `digest_provider` 或模型自动失效旧概要缓存、不串用。
   - **账本单源结算不变**：概要使用独立 `dig_*` 预留单号，走同一个 `BeforeDeliver` → `reservation_runs` → `Settle` 路径；若 `digest_provider` 触发 `ProBrake` 或预算不足，直接跳过概要（已取租约则按兜底释放），把额度留给主聊天。

---

## 8. 实测延迟拆解与驱动优化项（2026-12-08 线上观测）

在 WSL + LLBot + `antigravity`（`gemini-4-neon-medium`）实测 6 轮真实私聊后，端到端体感延迟 14~30 秒的构成与对应优化方案如下：

| 耗时环节 | 实测耗时 | 原因 | 优化方案 |
| --- | --- | --- | --- |
| 模型思考与生成 | 5.5 ~ 20.6s | `medium` 档 95%+ 输出 token 消耗在 `thinking_tokens`（172~1242 token，正文仅 5~27 token） | 1. 聊天模型优先采用低思考档（如 `gemini-4-neon-low` / `gemini-4-carbon-low`）；<br>2. API 适配器默认支持按模型/方言配置 `reasoning_effort = "low"` 或关闭思考（`enable_thinking = false`）。 |
| CLI 冷启动 + 工具注入 | 4.1 ~ 6.9s（每次固定） | 每次唤醒新起 `agy` 进程；`agy` 会把 ~60 个内置工具 schema 全部注入上下文（占 ~10,000 input tokens，即使权限层已 `deny`） | 1. 切到原生 Go HTTP/SSE API 适配器后彻底消除进程冷启动；<br>2. API 适配器只向模型发送 `req.AllowedTools` 白名单工具（最多 2 个），大幅压缩输入 token 与首字延迟（TTFT）。 |
| 私聊防抖 + 发送间隔 | ~3 ~ 4s | `router` 合并连发消息 + 多条回复间隔 1s | 属于拟人节奏设计，保持可配置，不盲目压到 0。 |

### 8.1 `driver/antigravity` 常驻适配与瘦身优化方案（基于 `agy 1.5.25` 实测，含 API-05 修订）

经对照官方文档与容器内实测，`agy 1.5.25` 具备两项可直接对齐 Claude Code 的原生能力：

- **`--agent <name>` 瘦身**：在工作区 `.agents/agents/<name>/agent.md` 中声明 `tools: []` 并将 `req.SystemPrompt` 作为正文，实测发 `"hi"` 时 **`input_tokens` 从 `10,614` 骤降至 `2,459`（降低 77%）**，同时替代了全局编码助手系统提示词。
- **常驻多轮 `--input-format stream-json --output-format stream-json`**：容器内实测 2 轮对话：
  - 第 1 轮（冷启动）：4.5s 启动 + 2.2s 推理（原始字段 `input_tokens: 10614, cache_read_tokens: 0`）；
  - 第 2 轮（热复用）：**0s 冷启动**（38ms 接收输入）+ **1.58s 推理**，原始字段 `input_tokens: 2139, cache_read_tokens: 8565`（两者相加估算总提示词 `10704`，缓存命中率 `8565 / (2139 + 8565) ≈ 80.0%`，`input_tokens` 字段本身已不含缓存读）。
- **为何暂不选 `agy acp`**：虽然 `agy acp` 支持单进程多会话及 `--disable-telemetry`、`--include-default-customizations=false`，但 ACP 是面向编辑器 UI 的 JSON-RPC 协议，需额外实现权限回调且未必暴露完整 token 用量明细，不利于 R2 账本单源结算；因此首选官方 headless `stream-json` 协议。

#### 具体设计

1. **按会话常驻进程池（`worker.go`）**：
   - 仅常规持久聊天（`!req.NoPersist && req.ConfigDir == ""`）启用常驻池；`/check`、隔离回放与显式 `NoPersist` 仍走单次拉起。
   - 复用键与失效条件：仅当 `ExternalSessionID`、`model`、`authHome`、`sha256(SystemPrompt)` 一致、请求工具集合为进程工具集子集且进程存活时复用；若维护者修改了身份或关系网导致 `SystemPrompt` 变化，自动淘汰旧常驻进程并用 `--conversation <id>` 拉起新进程加载新提示词。
   - 容量与生命周期：默认池上限 `MaxWorkers = 4`（LRU 淘汰最久未用空闲进程）、空闲回收 `IdleTTL = 10m`；任何超时/取消/异常/非 `SUCCESS` 终态均立即 `SIGTERM/SIGKILL` 整组进程并移出池，不复用脏状态；`Driver.Close()` 在 `App.Close()` 阶段回收全部常驻进程。
2. **每常驻进程独占本地 MCP 令牌轮换代理（`mcpProxy`）**：
   - 由于 `agy` 只在进程启动时读取一次 `.agents/mcp_config.json`，常驻进程在 `127.0.0.1:0` 起一个轻量本地代理（直连无代理 `Transport`），`mcp_config.json` 固定指向该代理与 `workerSecret`。
   - 每轮 `Invoke` 前原子写入本次的 `(req.MCPServerURL, req.MCPBearerToken, allowMCP)`，轮次结束立即 `Clear()`；`format_fix` 或无工具轮次下置 `allowMCP = false` 直接返回 `403`，在零改动 `internal/gateway` 的前提下严格保持按尝试的令牌隔离与禁工具不变量。
3. **`--agent` 与 MCP 工具协同（已容器实测验证通过）**：
   - 使用模拟 Streamable HTTP MCP 网关在容器内实测两组配置，结论明确：
     - **`tools: []`（正确写法）**：`input_tokens` 从 `10,614` 降至 **`2,847`**（剥离全部内置工具与编码提示词），且 `.agents/mcp_config.json` 中的 `bridge` 工具仍可正常完成 `initialize` → `tools/list` → `tools/call` 并受 `permissions.allow: ["mcp(bridge/<tool>)"]` 精准放行；单轮含工具调用的 2 次模型请求 `step_update(DONE).usage` 之和（`2847+2171=5018`, `93+28=121`）与单轮 `result.usage` 完全一致。
     - **`tools: [call_mcp_tool]`（错误写法，禁止使用）**：触发 `unknown component: tool "call_mcp_tool" not found in registry`（exit 3）。
   - 因此定案：`agent.md` 固定写 `tools: []` + 正文为 `req.SystemPrompt`，MCP 工具完全由 `.agents/mcp_config.json` + `--settings` 权限白名单 + `mcpProxy` 按轮次开关控制。
4. **续接会话用量防重复计账与整段完整度判定（R2 对齐，含 API-05、R1 修订）**：
   - **原始热轮样本校验（R1）**：取自 `agy 1.5.25` 真实续接会话日志（脱敏，同会话第 1 轮单步 `input_tokens: 12199, output_tokens: 703, cache_read_tokens: 0, total_tokens: 12902`；第 2 轮含工具调用共 2 步）：
     ```json
     // Turn 2 · Step 4 (DONE)
     {"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":5076,"output_tokens":427,"thinking_tokens":280,"cache_read_tokens":9660,"total_tokens":5503}}}
     // Turn 2 · Step 6 (DONE)
     {"event":"step_update","step_update":{"step_index":6,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":2281,"output_tokens":306,"thinking_tokens":286,"cache_read_tokens":13147,"total_tokens":2587}}}
     // Turn 2 · result (整场会话累计值：Turn 1 + Turn 2)
     {"event":"result","result":{"status":"SUCCESS","num_turns":2,"usage":{"input_tokens":19556,"output_tokens":1436,"thinking_tokens":1242,"cache_read_tokens":22807,"total_tokens":20992}}}
     ```
     由上述原始字段可直接验证三条精确等式与口径：
     1. **`input_tokens` 已严格排除 `cache_read_tokens`**（不二次扣减）：Step 4 中 `cache_read_tokens (9660) > input_tokens (5076)`、Step 6 中 `cache_read_tokens (13147) > input_tokens (2281)`，且两步均严格满足 `total_tokens == input_tokens + output_tokens`（`5076+427=5503`、`2281+306=2587`）。
     2. **`output_tokens` 已包含 `thinking_tokens`**（不重复叠加）。
     3. **续接轮 `result.usage` 为整场累计值，当轮增量等于本轮 `step_update(DONE).usage` 之和**：
        - 累计校验：`12199 + 5076 + 2281 = 19556`（`input_tokens`）、`0 + 9660 + 13147 = 22807`（`cache_read_tokens`）、`703 + 427 + 306 = 1436`（`output_tokens`）。
        - 最终本轮转换结果：`Tokens{Input: 5076+2281 = 7357, CacheWrite: 0, CacheRead: 9660+13147 = 22807, Output: 427+306 = 733}`（直接按 `usageBlock.tokens()` 映射，不做减法）。
   - **完整度规则（对齐 API-05）**：
     - 本轮内统计 `llmStepsDone`（本轮完成态模型推理步数，排除纯工具执行步）与 `llmStepsWithUsage`（其中携带 `usage` 的步数），并记录是否收到正常终态 `result` 事件（`hasTerminalResult && result.Status == "SUCCESS"`）。
     - **中途断流/异常退出（即使已收到部分 `step_update(DONE).usage`）**：因 `!hasTerminalResult` 或 `ErrorClass != ErrNone` / `LocalStop != ""`，强制置 `Delivered = true, UsageKnown = false`；`RunEndTotal` 仅落库已观测到的部分增量作审计、不标记 `usage_known=1`，由 `SettleAttempt` 按预留保守结算。
     - **正常收到终态 `result`**：
       - 续接轮 / 常驻第 2 轮起：累加本轮 `step_update(DONE).usage` 作为 `out.Usage`，仅当 `llmStepsWithUsage > 0 && llmStepsWithUsage == llmStepsDone` 时置 `UsageKnown = true`；缺失任一步用量或完全无 `step_update.usage` 时，**严禁回退使用累计 `result.usage`**，直接置 `UsageKnown = false` 走保守结算。
       - 新会话首轮：优先使用全部完整 `step_update(DONE).usage` 之和；仅当本轮未产生任何 `step_update.usage` 时回退取 `result.usage`（有值则 `UsageKnown = true`，否则 `false`）。
5. **代理抖动误判 `ErrAuth` 修复（线上实测发现）**：
   - 实测发现：当代理对 `www.googleapis.com` 发生瞬断（`EOF`）导致资格校验超时时，`agy` 会输出 `authentication failed or timed out` / `authentication required`。
   - 修复方案：分类器先识别 `EOF` / `connection reset` / `eligibility check failed` 等网络特征并强制调用 `checkProxy(ctx, true)` 复核；若代理不可达，归类为 `ErrProxyUnavailable`（可自动恢复），避免误把网络抖动打成需人工 `/check` 解除的 `ErrAuth`。
6. **默认模型更新**：
   - 将 `config.Defaults()` 与 `deploy/config.example.toml` 中 Antigravity 默认模型更新为实测可用档位（`model_chat = "gemini-4-neon-low"`、`model_chat_low = "gemini-4-hydrogen-low"`、`model_check = "gemini-4-hydrogen-low"`）。

---

## 9. 分阶段实施计划与验收用例清单

### 9.1 实施阶段

1. **Phase A（核心 OpenAI 驱动 + 独立代理 + 跨驱动概要 + 运维可见性）**：
   - 实现 `internal/brain/driver/openai/`（OpenAI Chat Completions + SSE + 工具循环 + Gemini `thought_signature` 保留 + 互斥用量换算 + `Retry-After` 解析 + 独立代理）。
   - 扩展 `internal/brain`（`RetryAt` 字段、`Registry.Names()`）、`internal/config`（`[brain.api.<name>]`、`digest_provider`/`digest_model`、`Secrets.APIKeys`、`extra_body` 与 `max_output_tokens` 校验）、`internal/digest`（准入与健康门禁）、`internal/ctxbuild`（`DigestError.Provider`/`RetryAt`）、`internal/wake`（故障隔离写回、`RetryAt` 写回 `ReportLimitedProvider`、动态 `BrainStatus`）、`internal/ops`、`internal/app`、`cmd/bridge/doctor.go`。
2. **Phase A2（`driver/antigravity` 常驻与瘦身升级）**：
   - 实现 `worker.go` 常驻进程池、`mcpProxy`、`--agent` `tools: []`、`step_update(DONE)` 完整度结算、代理瞬断防误判 `ErrAuth` 以及 `App.Close()` 驱动回收。
3. **Phase B（原生非 OpenAI 方言扩展，按需）**：
   - 按 `wireCodec` 接口补充 `wire_anthropic.go`（原生 `/v1/messages`）或 OpenAI Responses API。

### 9.2 对应 API-01～API-08、R1～R5 及 R2-a～R2-c 的验收用例

| 评审项 | 验收用例与断言 |
| --- | --- |
| **API-01 / R1** | 1. `TestOpenAIUsageCacheExclusive`（Phase A）：模拟 OpenAI/DeepSeek 上游返回 `prompt_tokens=1000, cached_tokens=800`（DeepSeek 测 `prompt_cache_hit_tokens=800`）、`completion_tokens=100`。断言驱动归一输出 `Tokens{Input:200, CacheRead:800, Output:100}`；核对 `usage_requests` 暂记行 `Input=200, CacheRead=800`，以及段末 `RunEnd` + `SettleAttempt` 后的最终加权结算额严格等于 `ceil(200*1.0 + 800*0.1 + 100*5.0) = 780`。<br>2. `TestAntigravityResumedStepUsageMapping`（Phase A2，R1）：回放 §8.1 脱敏原始热轮双步样本（Step 4 `5076/9660/427` + Step 6 `2281/13147/306` + 累计 `result.usage 19556/22807/1436`），断言当轮增量精准等于 `Tokens{Input:7357, CacheRead:22807, Output:733}`，不被累计 `result.usage` 放大，也不对 `Input` 二次扣减 `CacheRead`。 |
| **API-02** | `TestDigestIndependentAdmission`：配置可用聊天端点 A（`allow_prod=true`）与独立概要端点 B（分别测试 `allow_prod=false`、未注册、缺失 API Key、以及 `brain_provider_states[B]=auth_failed`），制造超过概要阈值的积压消息，断言模拟上游 B 收到 **0 次**请求、A 正常完成回复；另断言离线 `ScopeReplay` 不受 `allow_prod=false` 阻断。 |
| **API-03 / R2 / R2-a～R2-c** | 1. `TestDigestFaultAttribution`（含 **R2-b**）：分两组测试：(a) 聊天=A、概要=A，A 返回 401/429/首轮代理建连失败 → 本次唤醒延期，A 状态更新为对应故障；(b) 聊天=A、概要=B，B 分别返回 401、带 `Retry-After` 的 429、以及**首轮代理建连失败（`Delivered=false, ErrorClass=ErrProxyUnavailable`）** → 读回 `brain_provider_states[B]` 已进入对应故障（代理用例明确断言概要账本结算额为 `0`、`B` 为 `proxy_down`），`brain_provider_states[A]` 与全局 `brain_state` 均保持 `healthy`，本次唤醒按无概要继续由 A 正常发出回复；另测 B 本地预留不足（`CTX_DIGEST_BUDGET`），断言 B 状态不变且内存探测位已清。<br>2. `TestDigestIndependentProbeAndStaleFence`（含 **R2-a** 确定性交错用例）：(a) B 处于到期 `limited`，两个并发聊天同时触发概要 → 断言 B 仅收到 **1 次**探测请求、不写 `brain_provider_states[B].probe_att`，第二个聊天无概要正常由 A 继续；并验证探测超时/取消时 `retry_at` 推迟 `5m` 且内存探测位释放；(b) **确定性交错 1（防旧到期快照多探）**：在第二个概要进入准入前暂停，待第一个概要探测返回新 429、提交推迟后的 `retry_at` 并释放探测标记后再放行第二个概要 → 断言第二个概要在事务内复查看到新 `retry_at`，向 B 发送 **0 次**请求；(c) **确定性交错 2（探测在途切到 B 与主聊天协同）**：保持独立概要对到期 B 的探测在途，执行 `/brain use B` 并触发主聊天唤醒 → 断言切换成功、B 最多仅 **1 个**探测在途（主聊天 `gate` 因 `IsDigestProbing(B)==true` 暂不重复发探测）；待旧探测退出并清标记后，主聊天按 B 当前状态重新准入；(d) **超预算清理**：让到期 B 探测命中 `ErrOverBudgetSignal`（`Delivered=true, ErrorClass=ErrOverBudget`）→ 断言账本保守结算（`Unknown=true`）、内存探测位已释放、`brain_provider_states[B].probe_att == ""`，且 `/brain use B` 不会被挡住；(e) 让 B 的旧概要晚于一次状态版本递增或 `/brain use B` 切为活动驱动后的状态变更返回 → 断言新状态、`ver` 与 `retry_at` 均被保留不被覆盖。<br>3. `TestDigestPostGateChecksActiveProWindow`（R2）：聊天 A（`SupportsRateLimitWindow=true`）、独立概要 B；B 运行期间另一条聊天把 A 的 Pro 使用率推至 `0.92`（A 仍为 `healthy`），B 结束后断言概要后闸门按 `WAKE_GATED_AFTER_DIGEST` 拦住本次主请求、释放预留且 A 收到 0 次主请求。<br>4. `TestDigestTargetSwitchConsistency`（**R2-c**）：配置 `digest_provider=B` 与显式 `digest_model="m-dig"`（及缺省 `digest_model=""` 两组），依次测试初始在 A → `/brain use B` → `/brain use A`：断言概要执行目标、`chat_digests` 缓存指纹与 `/brain status` 始终由 `ResolveDigestTarget` 输出同一 `(Provider, Model)`，在 B 上时 `Independent=false` 复用父唤醒租约（`digest_model=""` 组取 `snap.ModelDigest`），切回 A 后恢复 `Independent=true` 与进程内探测模式。 |
| **API-04 / R3** | `TestOpenAIOutputCapAndExtraBodyGuard`：(1) `config.Validate()` 拒绝 `extra_body` 中出现 `max_tokens`、`max_completion_tokens`、`model`、`messages`、`tools`、`stream`、`stream_options`、**`n`（含 `n=2`）**，拒绝非法 `max_tokens_field` 与超出 `ledger.OutCap` 的 `max_output_tokens`；(2) 模拟上游校验实际收到的 JSON 体：普通聊天（`req.MaxOutputTokens==0`）恰含一个上限字段且值等于 `ledger.OutCap`（`4000`），概要请求（`req.MaxOutputTokens==800`）恰含一个上限字段且值为 `800`，且两者均为单候选语义（不含 `n > 1`）。 |
| **API-05 / R4** | `TestOpenAIMultiTurnSettlement`、`TestOpenAIUsageRecordErrorStops`（R4）与 `TestAntigravityPartialStepStreamDrop`：覆盖五组用例并核对 `reservation_runs` 与 `SettleAttempt` 最终结算额：(1) OpenAI 首轮确定连接失败 → `Delivered=false`，撤销交付登记，结算 `0`；(2) OpenAI 两轮工具循环均成功 → `Delivered=true, UsageKnown=true`，按两轮合计精确结算；(3) OpenAI 首轮成功并上报 usage、第二轮交付后在 usage 到达前断流 → 保留 `Delivered=true, UsageKnown=false`，按预留保守结算（`Unknown=true`）；(4) **R4**：OpenAI 第一轮收到 usage（响应含 `tool_call`）时令 `OnRequestUsage` 返回一次普通 SQLite 写错，随后恢复数据库 → 断言不执行后续工具、不发第二轮请求，退出原因为 `ErrCrash` + `"usage_record_failed: ..."`（区别于 `ErrOverBudget` / `"over_budget"`），`reservation_runs` 保留 `Delivered=true, UsageKnown=false`，最终按预留保守结算；(5) Antigravity 续接轮收到第 1 步 `step_update(DONE).usage` 后中途断流无终态 `result` → `Delivered=true, UsageKnown=false`，按预留保守结算。 |
| **API-06** | `TestGeminiThoughtSignatureRoundTrip`：两轮工具协议测试，模拟 Gemini 兼容上游在第 1 轮 SSE `delta.tool_calls` 返回 `extra_content.google.thought_signature="sig_test_1"`（含空 `tool_call_id` 兜底分支），本地模拟 MCP 工具执行后，断言第 2 轮上游收到的 `messages` 中 assistant `tool_calls` 原样携带 `extra_content.google.thought_signature=="sig_test_1"` 且与随后 `role="tool"` 的 `tool_call_id` 精确对应。 |
| **API-07 / R5** | `TestRateLimitRetryAfterWriteback`：(1) 普通唤醒端点 A 返回 HTTP 429 + `Retry-After: 90` → 断言 `brain_provider_states[A]` 持久化 `state="limited"` 且 `retry_at == now+90s`，到期前 A 的唤醒被延期，端点 B 保持 `healthy` 照常接受请求；(2) 无 `Retry-After` 头的连续 429 → 断言退避按 `30m → 60m` 递增（上限 `4h`）；(3) **R5 `/check` 入口**：从 `healthy` 端点 A 执行 `StartCheck` + `Run` 并返回带 `Retry-After: 90` 的 429 → 断言 `brain_provider_states[A].state == "limited"`、`retry_at == now+90s`（非 30m 退避）、`check_att == ""` 已释放，且端点 B 状态不受影响。 |
| **API-08** | `TestBrainStatusDynamicProvidersAndDigest`：注册两个命名端点 `api:a` 与 `api:b`，令 `api:a` 进入 `auth_failed`、`api:b` 保持 `healthy`，配置 `digest_provider="api:b"`、`digest_model="m-digest"`，调用 `Orchestrator.BrainStatus(ctx)` 与 `/brain status` 格式化输出，断言同时展示 `api:a`（含故障原因）、`api:b`（`healthy`）以及 `DigestProvider="api:b"` / `DigestModel="m-digest"`。 |
