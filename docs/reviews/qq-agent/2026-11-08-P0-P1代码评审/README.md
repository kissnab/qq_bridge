# P0 / P1 代码评审

2026-11-08 · 基线提交 `e7b02e3`

- [本次审核意见](2026-11-08-Codex代码审核意见.md)：正确性、性能、架构、可维护性与修订顺序。
- [后续共同评审原则](../代码评审原则.md)：维护者要求的阶段判断、清晰度标准及适当放宽的边界。
- [复现记录](复现记录.md)：针对性用例的实际输出摘录。
- [复现用例.patch](复现用例.patch)：7 个临时测试文件，共 11 个行为用例。尚未修复的基线预期会失败，不属于正式测试集。

需要重新验证时，在仓库根目录、确认不存在同名 `review_probe_test.go` 文件后，可先检查并应用测试补丁：

```bash
git apply --check docs/reviews/qq-agent/2026-11-08-P0-P1代码评审/复现用例.patch
git apply docs/reviews/qq-agent/2026-11-08-P0-P1代码评审/复现用例.patch
go test ./internal/app ./internal/brain ./internal/output ./internal/wake ./internal/ctxbuild ./internal/scheduler ./internal/replay -run '^TestReview(Correction|Confirmed|Early|Recover|History|Busy|Persistent|Repeated|Global)' -count=1 -timeout=30s
go test ./internal/wake -run '^TestReviewRelationsCallbackDeadlock$' -count=1 -timeout=3s
CGO_ENABLED=1 go test -race ./internal/output -run '^TestReviewConcurrentTextImage$' -count=1 -timeout=20s
```

最后一项使用本机 `/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf`，其他环境可替换为可用的单字体路径；不必下载 Noto 才能复现共享 Face 的问题。3 秒用例会故意让 Go 的超时机制打印死锁栈。

测试完成后，如未修改这些临时用例，可用下面的命令移走补丁创建的文件：

```bash
git apply -R docs/reviews/qq-agent/2026-11-08-P0-P1代码评审/复现用例.patch
```

正式修复应自行整理行为测试，不必保持复现补丁中的测试组织方式。仅格式调整不影响这些复现；依赖被修改后，适配失败与问题本身是否解决应分开判断。
