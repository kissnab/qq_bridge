# claude_bridge

QQ 拟人 Agent “c小姐”的桥接程序。设计文档在 [docs/](docs/)，先读 [详细设计/README](docs/详细设计/README.md)。

## 进度

- **P0（连通）**：代码已完成，用假 NapCat 测试通过；还没有接真实的 QQ。包括 QQ 收发、准入、去重、补齐、撤回、转发展开、维护者命令、告警、状态文件、安装脚本。
- **P1（对话）**：设计已完成，还没开始写代码。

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
| `internal/channel/onebot` | NapCat 连接（01 §2–§3） |
| `internal/ingest` | 消息入口（01 §4–§7） |
| `internal/output` | 发送；P0 只有系统消息（06 §2.1） |
| `internal/ops` | 命令、告警、状态、本机控制接口（12） |
| `internal/store` | 唯一接触数据库的包：模型、通用增删改查（`crud.go`）、迁移（`migrations/`）；SQLite 专有的全文搜索在 `search.go` |
| `internal/testing/fakenapcat` | 测试用的假 NapCat |
| `deploy/` | Dockerfile、安装脚本、固定的版本 |

## 部署

在 WSL 中的项目目录运行 `bash deploy/install.sh`，按提示操作（12 §10）。运行时的文件都在 `runtime/` 下，每个容器一个子目录（`runtime/bridge/`、`runtime/napcat/`），不进 git。之后：

```bash
./ctl status      # 运行状态
./ctl chats       # 列出会话
./ctl allow 3     # 准入一个会话
./ctl doctor      # 自检
```
