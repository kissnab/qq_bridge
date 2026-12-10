# 2026-12-10 基础看图与原图管理设计评审

## 评审对象

- [10-看图与语音.md](../../../详细设计/10-看图与语音.md)（草案 v0.1：基础看图与原图管理完整设计 + P4 语音/表情包缓存边界）

## 评审依据与对照文件

- [代码评审原则.md](../代码评审原则.md)
- 上游设计：
  - [QQ 拟人 Agent 项目计划书.md](../../../QQ%20拟人%20Agent%20项目计划书.md)（§看图与手机、§阶段计划）
  - [QQ 拟人 Agent 概要设计.md](../../../QQ%20拟人%20Agent%20概要设计.md)（§3.11、§4.8）
  - [00-总览.md](../../../详细设计/00-总览.md)（§6.4 图片预留公式、§8.4 可见性检查、§9 回放隔离）
  - [04-上下文组装.md](../../../详细设计/04-上下文组装.md)（§4.2 image 段渲染）
  - [05-大脑与工具网关.md](../../../详细设计/05-大脑与工具网关.md)（§7.2–§7.4 工具网关与 `view_image`）
  - [V0-结果.md](../../../详细设计/V0-结果.md)（E03 MCP 返回图片、E08 媒体与链接有效期）
- 现有实现（核对接口与数据结构一致性）：
  - `internal/media/media.go`、`internal/store/media.go`、`internal/app/jobs.go`
  - `internal/ctxbuild/render.go`、`internal/ctxbuild/builder.go`
  - `internal/gateway/gateway.go`、`internal/tools/tools.go`
  - `internal/brain/driver/openai/mcp_client.go`、`wire_openai.go`、`wire_gemini.go`
  - `internal/brain/driver/antigravity/worker.go`
  - `internal/wake/kinds.go`、`internal/config/config.go`、`internal/replay/run.go`

## 重点关注问题（请 Codex 逐项审视）

1. **统一走 MCP `view_image` vs 驱动层直塞附件（§4.1）**：
   - 本稿遵循 V0 E03 结论，采用“全部走 `view_image` + 对直接发给她的图片在上下文里给显式提示”，以统一三类驱动、可见性检查和预算预留。
   - 请评估：对私聊/被 `@` 发图多 1 轮工具调用的延迟和 `MaxCalls=4` 额度占用是否可接受？是否存在“用户发了 3 张图，她看图把 4 次工具额度吃满导致无法查历史/搜索”的边界问题？
2. **图片引用格式 `m<seq>#<seg_idx>`（§4.2 & §5.2）**：
   - 相比会话内短号 `i1` 或裸 `med_id`，用 `m<seq>#<seg_idx>` 绑定消息与段位。
   - 请检查：在 `history_search` 返回旧消息、session resume、以及同一张图被发到不同群（同 `sha256`/`med_id`）时，是否存在越权、失效或与 `ctxbuild` 现有渲染冲突的漏洞？
3. **工具网关多模态与账本预留（§6）**：
   - `gateway.Item` 增加 `Image *ImagePart`，按 `00 §6.4` 公式把图片 token 算入 `ToolResult(ctx, est)` 预留；预留失败进入 `budget_closing` 时清空图片只返回收尾文本。
   - 请检查：与 `internal/gateway/gateway.go` 现有 `MaxResultTokens` 文本截断逻辑、来源校验（`withheld_no_source`）及 `mcp.CallToolResult` 序列化是否存在遗漏？
4. **三大脑驱动兼容（§7）**：
   - `wire_openai.go` 通过在 `role: "tool"` 后追加 `role: "user"` 多模态消息传递图片，是否会影响多轮工具调用的消息顺序合法性（例如一次返回多个 `tool_calls` 时，必须等所有 `tool` 响应都发完再追加 `user` 图片消息！）？
   - `wire_gemini.go` 的 `functionResponse.parts` 携带 `inlineData` 在当前 Gemini v1beta API 的字段结构是否准确？
   - `antigravity` CLI (`agy`) 是否支持 MCP `ImageContent`（已列为开工前必测项）。
5. **原图容量管理与并发（§3）**：
   - `Cleanup` 新增 `max_disk_mb` LRU 淘汰至 90% 水位线。请检查：清理期间若恰好有新消息复用刚被淘汰的同 `sha256` 图片（`save` 与 `Cleanup` 并发），是否存在文件被误删或 `media_refs` 状态错乱的竞态？
6. **回放隔离（§8）**：
   - `view_image` 在生产和回放空间如何通过接口注入隔离媒体目录与查询源，避免生产/回放串库。

## 预期产出

请按 [代码评审原则.md](../代码评审原则.md) 输出评审意见（按 P0/P1/P2 分级，明确指出阻塞开工的问题、建议修订方案，以及不阻塞的留待后续项）。
