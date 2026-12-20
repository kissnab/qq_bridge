# claude_bridge

QQ 拟人 Agent（设计文档称“c小姐”，当前线上身份为“A小姐”）的桥接程序。设计文档在 [docs/](docs/)，先读 [详细设计/README](docs/详细设计/README.md)。

## 进度（当前 Schema 17，已正式上线运行）

- **P0（连通）**：✅ 已上线。OneBot11（NapCat / LLOneBot）收发、准入、去重、补齐、撤回、转发展开、维护者命令、告警、状态文件、安装脚本，以及 LLOneBot 离线健康检查与受控自愈重启（`OPS-10`）。
- **P1（对话与多大脑）**：✅ 已上线（[P0-P1 代码评审](docs/reviews/qq-agent/2026-11-08-P0-P1代码评审/)与[API 适配器评审](docs/reviews/qq-agent/2026-12-08-API适配器代码评审/)已全部闭环）。
  - 唤醒判断（02，含 3s/10s 输入短防抖与群聊沉默 60s 等待窗口）、唤醒编排（03）、上下文组装（04）、回复发送与长文转图（06）、用量账本（00 §6）、定时任务（09）、关系网 `<people>`、积压概要、回放评估（11）。
  - 多大脑适配器（05）：支持 `claude` CLI、`antigravity` CLI（`agy`）与 `api:*` 原生 Gemini/OpenAI 驱动，支持独立配置 `digest_provider` 与独立 Web 设置端（`bridge webui`）保存热重载。
  - 工具网关（05 §7）：`history_search`、`web_search`（open-webSearch）、`/check` 等。
- **基础看图（10）**：✅ 已上线（[看图评审](docs/reviews/qq-agent/2026-12-10-基础看图代码评审/)闭环）。收图原图落盘与容量管理、`view_image` 压缩看图工具、`api:*` 驱动首轮自动内联看图（1-Hop Vision）及 `antigravity` 离线 offload 兼容。
- **P2-a（长期记忆与可见性，07 v0.5）**：✅ 已上线（Schema 14，[记忆评审](docs/reviews/qq-agent/2026-12-11-记忆与向量代码评审/) M-C01～M-C10 闭环）。结构化长期记忆与版本化、严格会话/人物可见性隔离、FTS5/向量混合检索、`memory_save`/`memory_search`/`note_save`/`note_archive`。
- **P2-b（复盘与摘要，08 v0.4）**：✅ 已上线（Schema 15，评审 R-01～R-15 闭环）。会话摘要（`episodes`）、每日 04:00 零外发复盘、`mind_write`（日记/总览/自我认知）版本化导出、每日统计（`daily_stats`）与 `/reflect retry` 补跑。
- **运行观测与实测修复（OBS-1 / OPS-01～16）**：✅ 已上线。零侵入只读观测脚本 `scripts/observe.sh`（[15-运行观测与监测方案](docs/详细设计/15-运行观测与监测方案.md)），以及 16 项线上问题修复与调优记录（[实测问题与修复方案](docs/详细设计/实测问题与修复方案.md)），含 `summarize` 兼容 `antigravity`、`agy` 首轮预加载看图提速及升级 `agy 1.6.1`。
- **P3-a（自主能力第一阶段，14 v0.3.1）**：✅ 已上线运行（Schema 16，独立复核 P1/P2 全部闭环）。作息窗口（`[schedule]`）、两级比例预算护栏（直接聊天 20% / 复盘 7%）与 T-49 Pro 三档制动、群注意力巡群（`chat_check` / `attention_set` / `attention_list`）及单群限频主动回话。
- **P3-b（自主能力第二阶段，14 v0.3.1）**：✅ 已实现、全量 `-race` 通过并上线（Schema 17，新子开关默认关闭按需灰度）。通用接触集全链路（`session_exposures` / `attempt_exposures`）、计划完整版本化与主动找人（`plans` / `chat_plan` / `plan_create|update|cancel|list` / 对账与无人回应退避）、自由时间零外发路径（`free_time` / `mind_write` 硬限 `diary+append`）与维护者纯数字每日简报（`daily_brief`）、好友/进群申请三段式审核（OneBot11 `request` / `/pending` / `/approve` / `/reject` / `/approve-resolve` / 10 群容量共享）。
- **后续规划**：
  - **P2-c（记忆演进与熟悉度）**：已完成两轮设计讨论并归档，待离线 2×2 实验定稿后进入开发（见 [16-记忆演进与熟悉度构想](docs/详细设计/16-记忆演进与熟悉度构想.md)）。
  - **P4（语音） / P5（Windows 能力节点）**：待后续阶段推进。

## 开发

```bash
go test ./...                         # 全部测试（28 包），不连真实服务，不花额度
CGO_ENABLED=1 go test -race ./...     # 加上数据竞争检测
go build ./cmd/bridge
```

本机的 Go 版本较旧时，`go.mod` 中的 `toolchain` 会让 Go 自动下载固定的版本。

| 目录 | 内容 |
| --- | --- |
| `cmd/bridge` | 入口：`run`、`ctl`、`doctor`、`health`、`webui` |
| `internal/app` | 组装各模块、启动和停止（`Build`、`Run`）、定时任务的处理器 |
| `internal/config`、`internal/core` | 配置和凭证；共用的类型、编号、原因码登记（`reasons.go`） |
| `internal/channel/onebot` | OneBot11（NapCat / LLOneBot）通道连接（01 §2–§3） |
| `internal/ingest` | 消息入口（01 §4–§7） |
| `internal/router` | 唤醒判断、输入短防抖与跟进/沉默窗口（02） |
| `internal/wake` | 唤醒编排、作息与 Pro 制动、会话管理（03） |
| `internal/ctxbuild` | 上下文组装（04） |
| `internal/brain` | 多大脑适配器与运行器：`claude`、`antigravity`、`api:*`（05） |
| `internal/gateway` | 工具网关（05 §7）：令牌、每次尝试的工具范围、调用的公共流程 |
| `internal/tools` | 工具集合：`history`、`web`、`media`、`memory`、`reflect`、`autonomy` |
| `internal/relations` | 关系网文件的读取和检查（04 §4.5、12 §7.1） |
| `internal/digest` | 积压概要与会话摘要调用（04 §4.7、05 §6.5） |
| `internal/media` | 收图原图落盘、压缩与容量管理（10） |
| `internal/memory`、`internal/visibility` | 长期记忆、便签、向量/FTS5 混合检索与可见性隔离（07） |
| `internal/reflect` | 会话摘要、每日复盘、思维文档版本化与导出（08） |
| `internal/autonomy` | P3 群注意力调度、计划与主动找人、每日简报与主动发送限频/结算（14） |
| `internal/scheduler` | 定时任务（09） |
| `internal/replay` | 回放评估（11） |
| `internal/usage` | 用量账本、预留结算与比例保护护栏（00 §6、14） |
| `internal/output` | 校验、防泄漏过滤、分条、文转图与 outbox 发送（06） |
| `internal/ops` | 运维命令、告警、状态、本机控制接口（12） |
| `internal/webui` | 独立 Web 设置端与配置热重载（`bridge webui`） |
| `internal/store` | 唯一接触数据库的包：模型、通用增删改查（`crud.go`）、迁移（`migrations/0001`–`0017`）、FTS5（`search.go`） |
| `internal/testing/fakenapcat`、`fakeclaude` | 测试用的假通道、假大脑 |
| `scripts/` | 零侵入只读运行观测脚本（`observe.sh` / `observe.py`，OBS-1） |
| `deploy/` | Dockerfile、LLOneBot 健康检查、安装脚本、示例配置与固定版本 |

从一个行为找到代码、新增表或工具的步骤，见 [开发说明](docs/开发说明.md)。

## 部署与运维

在 WSL/Linux 项目目录运行 `bash deploy/install.sh`，按提示操作（12 §10）。运行时的文件都在 `runtime/` 下（`runtime/bridge/`、`runtime/llbot/` 等），不进 git。常用命令：

```bash
./ctl status                # 运行状态
./ctl chats                 # 列出会话
./ctl allow 3               # 准入一个会话
./ctl doctor                # 自检
./scripts/observe.sh --days 7   # 生成只读运行观测 L0/L1 报告
```
