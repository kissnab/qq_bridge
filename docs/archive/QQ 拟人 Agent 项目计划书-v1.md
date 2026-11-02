# QQ 拟人 Agent 项目计划书

Nov 2, 2026 · @sora

结论：可行。用 Go 写一个常驻桥接程序，经 NapCat 收发 QQ 消息，用 Claude Code CLI（`claude -p --resume`）当大脑，能力全部以 MCP 接入；QQ 是第一个通道，手机（adb）和游戏按同样方式后挂。

## 项目目的与可行性

目标是让 Claude 像一个有自己生活的人：在 QQ 上被动回复、主动找人聊天、看图，之后能用手机玩游戏，并且记得人和事。

| 能力 | 可行性 | 实现方式 | 主要限制 |
| --- | --- | --- | --- |
| QQ 收发消息 | 可行 | NapCat（OneBot 11 正向 WebSocket） | 非官方客户端有封号风险，必须用小号 |
| 对话大脑 | 可行 | Claude Code CLI，`-p` 单次调用 + `--resume` 续接会话 | 每次起进程有数秒冷启动 |
| 主动聊天 | 可行 | 桥接程序内的调度器定时产生 tick 事件 | 需要频率上限，否则打扰人且费额度 |
| 看图 | 可行 | 下载图片到工作目录，让 Claude 读取 | 每张图都消耗 token，表情包需缓存描述 |
| 长期记忆 | 可行 | 自建 memory MCP（SQLite + 向量检索） | 需要摘要与整理任务，否则越存越乱 |
| 玩手机 | 可行，限慢节奏 | phone MCP：adb 截图、点击、滑动、控件树 | 每步秒级延迟，实时游戏做不了 |
| 玩 PC 游戏 | 视游戏而定 | 游戏 Mod 输出状态 JSON（如杀戮尖塔 CommunicationMod） | 只有提供接口的游戏好接 |
| 用代码驱动 Claude 桌面 app 开会话 | 不可行 | — | claude.ai 没有官方接口，逆向方案违反条款且易失效 |

语言选 Go：编译成单个 exe，Windows 上部署和守护最省事；OneBot、子进程、定时器都是标准库或成熟库能覆盖的。Python 原型 `bridge.py` 的逻辑可直接迁移。

## 整体架构

&#91;embedded content: 整体架构 · 通道 / 桥接 / 大脑 / MCP 四层\]

QQ 消息经桥接过滤、合并后交给 CLI，回复拆条发回 NapCat；记忆、主动发言、手机和游戏都是 CLI 可调用的 MCP 工具，加新能力只加一个 MCP。

## 模块划分

桥接程序内部分 7 个模块，外加若干独立的 MCP server；通道只负责进出，决策只在大脑，新增能力不改核心代码。

| 模块 | 位置 | 职责 | 对外接口 | 阶段 |
| --- | --- | --- | --- | --- |
| adapter/onebot | 桥接内 | 连 NapCat WS、断线重连、消息段转统一 Event、调 action | `Events() <-chan Event`、`Send(chatKey, msg)` | P0 |
| core/bus + scheduler | 桥接内 | 事件分发、按会话防抖合并、同会话串行、定时 tick、作息时段 | 内部 channel | P1 / P3 |
| core/gate | 桥接内 | 决定要不要叫醒大脑：私聊、被 @、叫名字、主动概率、频率上限 | `ShouldWake(chat) bool` | P1 |
| brain/claude | 桥接内 | 拼 prompt、调 `claude -p --resume`、解析 JSON、session 失效重开、超时 | `Run(ctx, chatKey, prompt) Result` | P1 |
| output/humanize | 桥接内 | 去 markdown、按空行拆条、打字延迟、`[SILENT]` 处理 | `Deliver(chatKey, text)` | P1 |
| store/sessions | 桥接内 | QQ 会话 ↔ Claude session\_id 映射、消息原始日志 | SQLite 表 | P1 |
| mcp/memory | 独立进程 | 记忆读写与检索、人物档案、自我状态 | MCP 工具 `remember` / `recall` / `profile_get` / `profile_update` / `state_get` | P2 |
| mcp/qq | 独立进程 | 让 Claude 主动操作 QQ：发消息、引用回复、查历史、戳一戳；发送强制白名单 | MCP 工具 | P3 |
| media/vision | 桥接内 | 下载图片到 workspace、md5 缓存表情包描述 | prompt 里给出图片路径 | P4 |
| mcp/phone | 独立进程 | adb 截图、点击、滑动、输入、控件树 | MCP 工具 | P5 |
| mcp/game-\* | 独立进程 | 每个游戏一个适配器，如杀戮尖塔 Mod 通信 | MCP 工具 | P5 之后 |
| control | 桥接内 | owner 管理命令（`/reset`、`/mute`、`/status`）、本地管理页 | QQ 命令、HTTP | P1 起逐步加 |

统一事件结构：`Event{Source, ChatKey, Sender, Text, Images, AtMe, Time, Raw}`。以后的手机通知、游戏状态变化也转成同一结构进入调度。

## 上下文与记忆

会话用 `--resume` 保持短期连续，长期连续交给记忆层；会话定期重置，重置后靠记忆把人和事接回来。

每次调用的上下文由三部分组成：

1. **固定前缀**：`workspace/CLAUDE.md` 里的人设、说话风格、输出规则、安全规则，CLI 启动时自动加载。
2. **会话历史**：Claude Code 自己保存的 session，过长时它会自动压缩。
3. **本次事件**：桥接拼的 `<qq_event>`，含时间、地点、防抖期间的所有消息；会话刚新开时，桥接额外注入这个人/群的档案和最近摘要。

Claude 在对话中也可以自己调 memory MCP 去查和记。

| 层 | 内容 | 写入时机 | 存储 |
| --- | --- | --- | --- |
| 原始消息 | 所有收发消息 | 实时 | SQLite `messages` |
| 情景记忆 | 一段对话的摘要 | 会话空闲 30 分钟后 | SQLite `episodes` + 向量 |
| 语义记忆 | 人物档案、事实、偏好、关系 | Claude 通过工具写，夜间整理合并 | SQLite `profiles` / `facts` |
| 自我状态 | 心情、在做什么、今天的日记、最近玩了什么 | tick 与夜间整理 | SQLite `self_state` |

夜间整理任务（例如凌晨 4 点）：合并重复事实、更新人物档案、写一篇日记进自我状态，并把超过阈值的会话重置。向量检索先用 sqlite-vec，换 mem0 只需替换 memory MCP 的实现。

## 环境与部署

全部跑在一台 Windows x64 主机上：NapCat、桥接 exe、Claude Code CLI、MCP server、MuMu 模拟器都在本机，不需要公网地址。

| 组件 | 版本 / 来源 | 说明 |
| --- | --- | --- |
| NapCat | 最新版，登录 QQ 小号 | 开启 OneBot 11 正向 WS 服务端，只监听 127.0.0.1，配 access token |
| Claude Code CLI | 官方安装脚本或 npm | 终端里 `claude --version` 与 `claude -p "hi"` 要能跑通；路径不在 PATH 时写进配置 |
| 桥接程序 | Go 1.22+ 编译的单个 exe | 依赖：`gorilla/websocket`、`modernc.org/sqlite`（纯 Go，免 cgo） |
| MCP server | Go 编译的 exe，由 CLI 按 `--mcp-config` 拉起 | 用官方 Go MCP SDK 写 stdio server |
| adb + MuMu | Android platform-tools | P5 才需要；`adb connect 127.0.0.1:<MuMu 端口>` |

目录结构：

```
qq-agent/
  cmd/bridge/main.go        入口
  internal/adapter/onebot/  NapCat 客户端
  internal/core/            bus、scheduler、gate
  internal/brain/           claude CLI 调用
  internal/output/          拟人化发送
  internal/store/           SQLite
  cmd/mcp-memory/           memory MCP
  cmd/mcp-qq/               qq MCP
  cmd/mcp-phone/            phone MCP（P5）
  workspace/CLAUDE.md       人设与规则（CLI 工作目录）
  workspace/media/          下载的图片
  mcp.json                  MCP 配置
  config.json               白名单、token、模型等
  data/agent.db             所有状态与记忆
```

运行与守护：

- 开发期直接在终端跑 `bridge.exe`，日志输出到控制台和 `logs/`。
- 长期运行用 NSSM 或 Windows 计划任务注册为开机自启，崩溃自动重启。注意服务要用你自己的用户身份运行，否则读不到 CLI 的登录状态。
- 桥接做单实例锁；NapCat 重启时自动重连，期间消息由 NapCat 侧丢弃，不补发。
- 安全：CLI 默认禁用 Bash、文件读写、WebFetch、Task，只放行自己的 MCP 工具；工作目录限定在 `workspace/`。

计费：CLI 可以用订阅登录或 API key。用订阅全天候跑机器人是否合规、会不会撞用量上限，上线前需对照官方条款确认。

## 阶段计划

按阶段交付，每一阶段都能独立跑起来用；P1 完成就是一个能聊天的 QQ 机器人。

| 阶段 | 交付内容 | 完成标准 |
| --- | --- | --- |
| P0 连通 | onebot 适配器、配置、日志 | 收到白名单消息能打印，能从代码发出一条消息，断线能重连 |
| P1 对话 | brain、gate、防抖、拟人化发送、session 映射、`/reset` | 私聊连续聊 20 轮不串会话；群里只在被 @ 或叫名时接话；重启后会话不丢 |
| P2 记忆 | memory MCP、摘要、人物档案、夜间整理 | `/reset` 后仍记得对方是谁、上次聊了什么 |
| P3 主动 | scheduler tick、作息、qq MCP、频率上限 | 一天内自发开启若干次对话且不超上限；睡觉时段不回或迟回 |
| P4 看图 | 图片下载、表情包描述缓存 | 能对群里的图做出合理反应；重复表情包不重复识图 |
| P5 玩手机 | phone MCP、挑一个慢节奏游戏 | 能独立完成一局，并把经历写进自我状态、在聊天里提起 |

P5 之后：按游戏加 `mcp/game-*`，第一个候选是杀戮尖塔。

## 风险与对策

| 风险 | 影响 | 对策 |
| --- | --- | --- |
| QQ 封号 | 小号不可用 | 只用小号；发送间隔与每日上限；不进陌生大群 |
| 用量与成本 | 订阅额度耗尽或 API 费用失控 | gate 先过滤；防抖合并；群聊不全回；记录每次调用的花费并设日预算 |
| 订阅用于自动化的条款问题 | 账号受限 | 上线前确认条款；必要时换 API key，只改配置 |
| 冷启动延迟 | 每条回复慢几秒 | 群聊里当成“在打字”；实在不够再换 Agent SDK 常驻进程 |
| 人设漂移 | 长会话后说话不像自己 | 会话定期重置，靠记忆层接续 |
| 群友注入指令 | 让 bot 操作电脑或泄露信息 | 禁用危险工具；MCP 发送强制白名单；管理命令只认 owner |
| 冒充真人 | 引发纠纷 | 只在知情的熟人和群里使用，让大家知道这是 AI |
