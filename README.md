# claude_bridge

QQ 拟人 Agent “c小姐”的桥接程序。设计文档在 [docs/](docs/)，先读 [详细设计/README](docs/详细设计/README.md)。

## 进度

- **P0（连通）**：已接入真实 QQ 运行。QQ 收发、准入、去重、补齐、撤回、转发展开、维护者命令、告警、状态文件、安装脚本。
- **P1（对话）**：预定的功能都已实现，用假 claude 和假 NapCat 端到端测试通过；2026-11-08 代码评审（[意见](docs/reviews/qq-agent/2026-11-08-P0-P1代码评审/)）的问题已全部修复，Codex 收尾复核关闭；已部署，但基础身份还没放入，所以她暂时不会开口。
  - 已有：唤醒判断（02）、唤醒编排（03）、上下文组装（04）、大脑运行器（05 §3–§6）、回复的发送（06）、用量账本（00 §6）、维护命令、定时任务（09：推迟提交、隐私会话的定时关闭、到期数据清理、令牌到期提醒）、额度恢复的单次探测租约（03 §4.3）、工具网关（05 §7）、`history_search` 和 `web_search`（05 §7.5，后台 open-webSearch）、`/check`（05 §6.4）、关系网 `<people>`（04 §4.5，文件放在 `runtime/bridge/relations/`）、长内容文转图（06 §4.2）、回放评估（11：样例导入和匿名化、判断点、独立的回放空间、盲评页面和汇总）。
  - P1 预定的功能都已实现；另外做了收到图片时保存原图（P-32）和积压概要（P-33：积压很多消息后被叫到时，先用 haiku 把没放进上下文的消息写成一段概要）。还没有的属于后面的阶段：看图的其余部分（10）、记忆和日记（P2）等。
- **上线前**：基础身份已确认（v1.1，Q-01；v1.1 加入网页搜索）。维护者决定上线时，把正文放入 `runtime/bridge/identity/base.md`；目前暂不上线。

## 开发

```bash
go test ./...                         # 全部测试，不连真实服务，不花额度
CGO_ENABLED=1 go test -race ./...     # 加上数据竞争检测
go build ./cmd/bridge
```

本机的 Go 版本较旧时，`go.mod` 中的 `toolchain` 会让 Go 自动下载固定的版本。

| 目录 | 内容 |
| --- | --- |
| `cmd/bridge` | 入口：`run`、`ctl`、`doctor`、`health` |
| `internal/app` | 组装各模块、启动和停止（`Build`、`Run`）、定时任务的处理器 |
| `internal/config`、`internal/core` | 配置和凭证；共用的类型、编号、原因码登记（`reasons.go`） |
| `internal/channel/onebot` | NapCat 连接（01 §2–§3） |
| `internal/ingest` | 消息入口（01 §4–§7） |
| `internal/router` | 唤醒判断（02） |
| `internal/wake` | 唤醒编排（03） |
| `internal/ctxbuild` | 上下文组装（04） |
| `internal/brain` | 大脑运行器（05） |
| `internal/gateway` | 工具网关（05 §7）：令牌、每次尝试的工具范围、调用的公共流程 |
| `internal/tools` | 她能用的工具，按能力分子包：`history`、`web`（05 §7.4、§7.5） |
| `internal/relations` | 关系网文件的读取和检查（04 §4.5、12 §7.1） |
| `internal/digest` | 积压概要的运行（04 §4.7、05 §6.5）；取舍和缓存在 `ctxbuild` |
| `internal/media` | 收到图片时保存原图（10 的第一步，P-32） |
| `internal/scheduler` | 定时任务（09） |
| `internal/replay` | 回放评估（11） |
| `internal/usage` | 用量账本（00 §6） |
| `internal/output` | 发送（06） |
| `internal/ops` | 命令、告警、状态、本机控制接口（12） |
| `internal/store` | 唯一接触数据库的包：模型、通用增删改查（`crud.go`）、迁移（`migrations/`）；SQLite 专有的全文搜索在 `search.go` |
| `internal/testing/fakenapcat`、`fakeclaude` | 测试用的假 NapCat、假 claude |
| `deploy/` | Dockerfile、安装脚本、固定的版本 |

从一个行为找到代码、新增表或工具的步骤，见 [开发说明](docs/开发说明.md)。

## 部署

在 WSL 中的项目目录运行 `bash deploy/install.sh`，按提示操作（12 §10）。运行时的文件都在 `runtime/` 下，每个容器一个子目录（`runtime/bridge/`、`runtime/napcat/`），不进 git。之后：

```bash
./ctl status      # 运行状态
./ctl chats       # 列出会话
./ctl allow 3     # 准入一个会话
./ctl doctor      # 自检
```
