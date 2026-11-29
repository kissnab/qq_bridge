# 大脑适配器重构与 Antigravity（路线 A）热切换接入方案

日期：2026-11-29 · 修订 v0.5（按 [2026-11-29 Codex 第三轮复核意见](reviews/qq-agent/2026-11-29-大脑适配器与Antigravity设计评审/2026-11-29-Codex第三轮复核意见.md) R2 历史回填与单源结算修订）  
相关代码：`internal/brain`、`internal/wake`、`internal/usage`、`internal/ctxbuild`、`internal/digest`、`internal/replay`、`internal/ops`、`internal/config`、`internal/store`、`internal/app`

---

## 1. 背景、分阶段策略与启用门槛（R3）

当前项目通过 `internal/brain.Runner` 直接以 `os/exec` 拉起本地 `claude` CLI 子进程（`-p --output-format stream-json`），并通过 stdin/stdout JSONL 和本地回环 HTTP MCP 网关（`internal/gateway`）交互。

### 1.1 分阶段实施顺序
1. **阶段 1（Claude 等价拆分）**：先把现有 `Runner` 拆为 `brain.Engine` + `driver/claude`，用现有 `fakeclaude` 回归全量测试，验证零行为回归。
2. **阶段 2（`agy` 容器最小验证）**：在目标容器内用锁定版本的 `agy` 实测并录制样本。
3. **阶段 3（先隔离回放，再开放热切正式群聊）**：首版先在跨驱动回放中对比评估；待满足全部正式群聊门槛并由维护者显式开启后，再开放正式群聊热切换。

### 1.2 三档启用门槛

| 档位 | 适用范围 | 必须满足的验证条件 |
| --- | --- | --- |
| **1. 容器验证** | 独立测试环境、合成输入、独立测试额度 | 锁定 `agy` 版本、认证方式（OAuth 或 API Key）、输入模式、工具列表及完整事件样本（`experiments/v0/fixtures/agy-*.stream.jsonl`）。 |
| **2. 隔离回放** | 合成样例库、回放只读 `history_search` 网关、正式账本回放额度 | 必须证明：**回放实际启用的工具隔离（内置危险工具彻底禁用）**、**取消/超时可干净退出进程组**、以及**可信的运行段结算或保守预留控制**。可选能力可关闭（如单点回放不要求续接）。 |
| **3. 正式群聊** | 正式群/私聊、热切换、正式工具链 | 在满足“隔离回放”基础上，再证明：**跨运行 `--conversation` 续接正确**、**正式工具链（含 `web_search`）无越权**、**热切换与 `A→B→A` 故障恢复**、**正式账本对账与限流信号完整**；并在配置中显式允许该驱动用于正式聊天（`allow_prod = true`）。 |

---

## 2. 总体架构与热切换不变量

### 2.1 包结构与依赖方向（AB-06）

```text
internal/app（唯一组装点：构建 Registry 并注入 Engine）
   ├──► internal/brain          （Engine、Driver 接口、Registry、Format/Parse、ErrorClass）
   ├──► internal/brain/driver/claude       （依赖 internal/brain 接口）
   └──► internal/brain/driver/antigravity  （依赖 internal/brain 接口）
```

- `wake`、`digest`、`replay` 仍只依赖 `Run(ctx, brain.RunSpec) brain.Result` 接口，**必须显式传入 `RunSpec.Provider`**，不允许在 `Engine` 内部隐式回退到“当前活动驱动”。

### 2.2 共享状态、私有状态分离与热切换不变量（R1）

1. **共享阻断与驱动私有状态彻底分离**  
   - **`brain_state`（`id = 1`）只保存全局共享阻断**：`gateway_down`、公共 `config_error`（如 `CTX_NO_IDENTITY`、`CTX_OVER_BUDGET`）或 `healthy`。不再混放活动驱动的私有状态。
   - **`brain_provider_states`（按 `provider` 主键）保存各驱动私有状态与租约**：`state`（`healthy` / `limited` / `proxy_down` / `auth_failed` / 驱动级 `config_error`）、`ver`、`since`、`reason`、`retry_at`、`probe_backoff_ms`、`probe_att`、`check_att`。
   - **合成有效状态**：调度与状态展示读取 `Effective(provider)`，当共享 `brain_state` 非 `healthy` 时以共享阻断为准，否则取 `brain_provider_states[provider]`；两层互不覆盖。
2. **准入与快照同事务绑定**  
   `wake.Orchestrator.start()` 与 `execute()` 中的 `gate()` 在同一个 SQLite 写事务内读取 `brain_runtime`、共享 `brain_state`、目标 `brain_provider_states[provider]` 及对应 `pro_windows`，取得该驱动的 `probe_att`（如适用）后，**将同一份 `RuntimeSnapshot` 传给本次尝试**，不在 `attempt()` 入口重新读取快照。重试（`seq > 1`）重新过 `gate()` 并取得新快照。
3. **在途旧尝试的后续检查与写回边界**  
   - **继续检查（`r1` 校正与概要后复查 `fixGate`）**：已准入的旧尝试保留原 `snap.Provider` 和原模型，检查**全局 `Paused` + 共享 `brain_state` + 原驱动 `brain_provider_states[snap.Provider]`**，不被活动 `gen` 变更或新驱动私有故障误拦。
   - **故障写回**：
     - 共享故障（`gateway_down`）按共享 `brain_state.ver` 做 CAS 更新，不受驱动 `gen` 影响；
     - 驱动私有故障按 `brain_provider_states[snap.Provider].ver` 做 CAS 写回原驱动行（真实限额/认证失效不丢失，也不会污染新驱动）；仅当 `snap.Gen == current.Gen` 时才触发当前调度/告警视角切换。
   - **在途检查/探测租约**：`probe_att` 与 `check_att` 按驱动各自保存在 `brain_provider_states` 中；同时在 `Switch()` 事务内检查若当前活动驱动或目标驱动仍有 `probe_att != ""` 或 `check_att != ""` 在途，**暂缓/拒绝本次切换并提示稍后再试**，防止并发竞态。
4. **`A → B → A` 切回、恢复优先级与改模型规则（R1）**  
   - 切到 B 时，A 的 `brain_provider_states` 原封保留；切回 A 时，保留 A 原有的私有故障状态与退避（不降级覆盖 `auth_failed`、`proxy_down` 或驱动级 `config_error`）。
   - **仅当目标驱动当前状态为 `healthy` 且 `pro_windows` 存在未过期的 `rejected` 窗口时**，才补设为 `limited` + `retry_at`，保证到期后经 `gate` 放行单次探测租约，不卡死在 `PRO_BRAKE`。
   - 同理，当 `auth_failed` / `proxy_down` / `config_error` 满足各自恢复条件准备恢复为 `healthy` 时（如 `RunRecovery` 恢复，或 `/check` 在准入后、完成前收到有效拒绝事件），若事务内查到 `pro_windows` 仍有有效 `rejected` 窗口，直接转为 `limited` + `retry_at` 而非 `healthy`。
   - 同驱动仅修改模型时，保留 `auth_failed` 与 `limited`，**仅清除与本次所改模型配置相关的驱动级 `config_error` 与对应 `digest_disabled`**。
5. **限流窗口按驱动隔离**  
   `pro_windows` 重建为 `(provider, name)` 联合主键。`RateLimitReport` 由驱动在解析层归一，账本不再要求非 Claude 驱动伪造 Claude 原始 JSON。
6. **无续接驱动前置对齐**  
   若 `Capabilities().SupportsResume == false`，`chooseSession` 每次按新建会话处理、`ctxbuild.Plan` 按全量新会话组装，且 `Engine` 在 `r0` 失败时不启动基于续接的增量 `format_fix`（直接按 `ErrInvalidOutput` 收尾）。

---

## 3. 数据库迁移与模型改动（`internal/store`）

### 3.1 新增迁移：`internal/store/migrations/0013_multi_brain.sql`

```sql
-- 1. 热切换运行时状态（以数据库事务为唯一发布点）
CREATE TABLE brain_runtime (
    id             INTEGER PRIMARY KEY CHECK (id = 1),
    provider       TEXT NOT NULL,              -- "claude" | "antigravity"
    gen            BIGINT NOT NULL DEFAULT 1,
    model_chat     TEXT NOT NULL,
    model_chat_low TEXT NOT NULL,
    model_digest   TEXT NOT NULL,
    model_check    TEXT NOT NULL,
    updated_by     TEXT NOT NULL DEFAULT '',
    updated_at     BIGINT NOT NULL DEFAULT 0
);

-- 2. 各驱动私有故障与租约状态（与共享 brain_state 分离）
CREATE TABLE brain_provider_states (
    provider         TEXT PRIMARY KEY,
    state            TEXT NOT NULL,            -- healthy、limited、proxy_down、auth_failed、config_error
    ver              BIGINT NOT NULL DEFAULT 0,
    since            BIGINT NOT NULL DEFAULT 0,
    reason           TEXT NOT NULL DEFAULT '',
    retry_at         BIGINT NOT NULL DEFAULT 0,
    probe_att        TEXT NOT NULL DEFAULT '',
    check_att        TEXT NOT NULL DEFAULT '',
    probe_backoff_ms BIGINT NOT NULL DEFAULT 0
);

-- 2a. 旧库升级接管：把原有 brain_state(id=1) 中的 Claude 私有故障迁入 brain_provider_states('claude')
INSERT INTO brain_provider_states (provider, state, ver, since, reason, retry_at, probe_att, check_att, probe_backoff_ms)
SELECT 'claude',
       CASE
           WHEN state IN ('limited', 'proxy_down', 'auth_failed') THEN state
           WHEN state = 'config_error' AND reason NOT IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET') THEN state
           ELSE 'healthy'
       END,
       ver, since,
       CASE
           WHEN state IN ('limited', 'proxy_down', 'auth_failed')
             OR (state = 'config_error' AND reason NOT IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET')) THEN reason
           ELSE ''
       END,
       retry_at, probe_att, check_att, probe_backoff_ms
FROM brain_state WHERE id = 1;

UPDATE brain_state
SET state = CASE
                WHEN state = 'gateway_down' THEN 'gateway_down'
                WHEN state = 'config_error' AND reason IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET') THEN 'config_error'
                ELSE 'healthy'
            END,
    reason = CASE
                 WHEN state = 'gateway_down' OR (state = 'config_error' AND reason IN ('CTX_NO_IDENTITY', 'CTX_OVER_BUDGET')) THEN reason
                 ELSE ''
             END,
    retry_at = 0, probe_att = '', check_att = '', probe_backoff_ms = 0
WHERE id = 1;

-- 3. 会话、尝试与运行段补充驱动归属、交付与用量完整性（R2）
ALTER TABLE sessions     ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempts     ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempt_runs ADD COLUMN provider    TEXT NOT NULL DEFAULT 'claude';
ALTER TABLE attempt_runs ADD COLUMN delivered   BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE attempt_runs ADD COLUMN usage_known BOOLEAN NOT NULL DEFAULT FALSE;

-- 3a. 正式账本内的运行段交付与用量完成记录（聊天、概要、/check、回放统一使用，R2）
CREATE TABLE reservation_runs (
    att_id      TEXT NOT NULL,
    run_no      INTEGER NOT NULL,
    delivered   BOOLEAN NOT NULL DEFAULT TRUE,
    usage_known BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at  BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (att_id, run_no)
);

-- 3b. 旧运行段回填：仅当段明确未启动进程时记 delivered=0；旧版本未保存“result.usage 是否存在”的证明，
--     因此对仍待恢复的开放预留（r.state='open'），已交付段一律保守设为 usage_known=0。
UPDATE attempt_runs
SET delivered = CASE
        WHEN init_ok IS NOT NULL THEN TRUE
        WHEN result_json != '{}' AND result_json != '' THEN TRUE
        WHEN error_class IN ('proxy_unavailable', 'delivery_record_failed', 'spawn_failed', 'config_error')
          OR local_stop LIKE 'proxy_unavailable%'
          OR local_stop LIKE 'before_deliver:%'
          OR local_stop LIKE 'spawn:%' THEN FALSE
        WHEN exit_status != '' OR local_stop != '' THEN TRUE
        ELSE FALSE
    END,
    usage_known = FALSE;

-- 3c. 为尚未结算的旧开放预留（r.state = 'open'）按逐段证据生成 reservation_runs：
-- 规则 1：attempt_runs 中已交付的段（不覆盖，也不受另一段未启动影响）
INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT ar.att_id, ar.run_no, TRUE, FALSE, ar.started_at
FROM attempt_runs ar
JOIN reservations r ON r.att_id = ar.att_id
WHERE r.state = 'open' AND ar.delivered = 1;

-- 规则 2：usage_requests 中已有记录但无对应段（如旧回放中断），按已交付但用量未知补齐
INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT ur.att_id, ur.run_no, TRUE, FALSE, MIN(ur.at)
FROM usage_requests ur
JOIN reservations r ON r.att_id = ur.att_id
WHERE r.state = 'open'
GROUP BY ur.att_id, ur.run_no;

-- 规则 3：完全没有 attempt_runs 记录的正式尝试，按 Attempt.Delivery != 'none' 兜底；
--         若 attempt_runs 已经明确记录 spawn_failed 等未启动结果，这里不再覆盖为已交付
INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT a.att_id, 0, TRUE, FALSE, a.started_at
FROM attempts a
JOIN reservations r ON r.att_id = a.att_id
WHERE r.state = 'open'
  AND a.delivery != 'none'
  AND NOT EXISTS (SELECT 1 FROM attempt_runs ar WHERE ar.att_id = a.att_id);

-- 规则 4：既无 attempt_runs、又无 attempts、也无 usage_requests 的旧开放预留（旧回放/概要中断且缺持久证据），
--         沿用旧版保守规则置为 delivered=1, usage_known=0（防止新规则误释放）
INSERT OR IGNORE INTO reservation_runs (att_id, run_no, delivered, usage_known, updated_at)
SELECT r.att_id, 0, TRUE, FALSE, r.created_at
FROM reservations r
WHERE r.state = 'open'
  AND NOT EXISTS (SELECT 1 FROM attempt_runs ar WHERE ar.att_id = r.att_id)
  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.att_id = r.att_id)
  AND NOT EXISTS (SELECT 1 FROM usage_requests ur WHERE ur.att_id = r.att_id);

-- 4. pro_windows 重建为按 (provider, name) 区分
CREATE TABLE pro_windows_new (
    provider    TEXT NOT NULL DEFAULT 'claude',
    name        TEXT NOT NULL,
    utilization DOUBLE PRECISION,
    status      TEXT NOT NULL,
    observed_at BIGINT NOT NULL,
    resets_at   BIGINT NOT NULL,
    att_id      TEXT NOT NULL,
    PRIMARY KEY (provider, name)
);
INSERT INTO pro_windows_new (provider, name, utilization, status, observed_at, resets_at, att_id)
SELECT 'claude', name, utilization, status, observed_at, resets_at, att_id FROM pro_windows;
DROP TABLE pro_windows;
ALTER TABLE pro_windows_new RENAME TO pro_windows;
```

### 3.2 Go 模型与测试同步

- `internal/store/wake_models.go`：新增 `BrainRuntime`、`BrainProviderState`；`Session`、`Attempt`、`AttemptRun` 增加 `Provider string`；`AttemptRun` 增加 `Delivered bool`、`UsageKnown bool`。
- `internal/store/usage.go`：新增 `ReservationRun`（对应 `reservation_runs`）；`ProWindow` 增加 `Provider string`（`primaryKey`）；`UpsertProWindow` 与查询按 `provider` 过滤。
- `internal/store/schema_test.go`：将 `&BrainRuntime{}`、`&BrainProviderState{}`、`&ReservationRun{}` 加入 `allModels`。
- `internal/store/upgrade_test.go`：补充旧库升级验收测试，明确覆盖：
  1. 旧版 `limited`（无窗口）、`gateway_down`、`config_error/CTX_NO_IDENTITY` 迁移；
  2. `Attempt.Delivery='intended'` 且 `attempt_runs` 明确 `spawn_failed`（迁移后不误计入）；
  3. 已有 `result_json` 且旧 Runner 按零输出写过 `provisional=0` 的开放预留（迁移后保守按未知结算）；
  4. 旧回放已写入暂记 `usage_requests` 但正式库无 `attempts`/`attempt_runs` 的开放预留（迁移后补齐段并保守结算）；
  5. 完全缺少持久证据的旧回放/概要开放预留（沿用旧版保守规则不释放）。

---

## 4. 配置、凭证与原因码（`internal/core`、`internal/config`）

### 4.1 原因码登记（`internal/core/reasons.go`）
- 新增：`BRAIN_SWITCHED`（"切换大脑驱动或模型"）、`BRAIN_RELOADED`（"从配置文件重载大脑设置"）。
- `SESSION_CLOSED` 新增关闭原因 `"provider_changed"`。

### 4.2 `config.toml` 与 `.env` 扩展（`internal/config/config.go`）

```toml
[brain]
provider = "claude"            # 默认驱动："claude" | "antigravity"
slots = 2

[brain.claude]
bin = "claude"
allow_prod = true
model_chat = "claude-opus-5-5"
model_chat_low = "claude-sonnet-5-5"
model_digest = "claude-haiku-5-5"
model_check = "claude-haiku-5-5"

[brain.antigravity]
bin = "agy"
allow_prod = false             # 仅当容器实测满足 §1.2 正式群聊门槛后由维护者开启
auth_mode = "oauth"            # "oauth" | "api_key"
model_chat = "gemini-2.5-pro"
model_chat_low = "gemini-2.5-flash"
model_digest = "gemini-2.5-flash"
model_check = "gemini-2.5-flash"
probe_url = "https://..."      # 探活目标（不发凭证）
```

- **向后兼容**：仅配置旧版 `[brain].claude_bin` / `model_chat` / `model_chat_low` 时自动回填到 `[brain.claude]`（`allow_prod = true`）。
- **单驱动启动**：只配置并启用一种驱动时，允许另一种驱动缺少凭证和二进制；仅在启动或热切到目标驱动时检查其 `ReadyCheck()` 与 `allow_prod`。
- **`CheckEnvironment()`**：保留禁止宿主环境出现 `ANTHROPIC_API_KEY` 的保护。

---

## 5. 核心抽象与双驱动实现（`internal/brain`）

### 5.1 驱动接口：`internal/brain/driver.go`

```go
package brain

import (
	"context"
	"encoding/json"
	"time"
)

type Capabilities struct {
	SupportsResume          bool // 是否支持外部会话续接
	SupportsSystemFile      bool // 是否支持独立 system prompt
	SupportsPerRequestUsage bool // 是否在流中逐请求上报增量
	SupportsHardOutCap      bool // CLI 是否硬性强制 MaxOutputTokens
	SupportsRateLimitWindow bool // 是否会上报类似 Pro 的使用率窗口
}

// RateLimitReport 是各驱动归一后的限流窗口事件。
type RateLimitReport struct {
	WindowName  string
	Status      string   // "allowed" | "allowed_warning" | "rejected"
	Utilization *float64 // nil 表示无使用率数值
	ResetsAt    time.Time
	Raw         json.RawMessage
}

type InvokeRequest struct {
	AttemptDir        string
	RunNo             int
	Kind              string // "main" | "format_fix"
	Model             string
	ExternalSessionID string
	BaselineUsage     ModelUsage
	SystemPrompt      []byte
	Prompt            []byte
	Deadline          time.Time
	MaxTurns          int
	MaxOutputTokens   int
	NoPersist         bool

	MCPServerURL   string
	MCPBearerToken string
	MCPTimeout     time.Duration
	AllowedTools   []string // 为空时不开放任何工具

	BeforeDeliver func(ctx context.Context, runNo int) error
}

type InvokeSink interface {
	OnSessionInit(externalSessionID string)
	OnRequestUsage(model, msgID string, u Tokens) error // 逐请求模式：返回 ErrOverBudgetSignal 时立即终止进程
	OnToolUse()
	OnRetry() error
	OnRateLimit(rep RateLimitReport)
}

type InvokeResult struct {
	ExternalSessionID string
	Text              string
	NumTurns          int
	Usage             Tokens     // 本段运行总增量
	UsageKnown        bool       // 只有实际拿到完整可用用量且记账成功后才为 true（R2）
	ModelUsageEnd     ModelUsage // 支持累计对账的驱动填写
	ErrorClass        ErrorClass
	Exit              string
	LocalStop         string
	InitOK            *bool
	Delivered         bool
	ResultJSON        json.RawMessage
	LogPath           string
}

type Driver interface {
	Name() string
	Capabilities() Capabilities
	ReadyCheck() error
	CheckHealth(ctx context.Context) error
	Invoke(ctx context.Context, req InvokeRequest, sink InvokeSink) InvokeResult
}
```

### 5.2 通用引擎与统一用量完整性契约（R2）

- **所有入口统一写入 `reservation_runs`**：
  - 聊天（`wake`）、`/check`、积压概要（`digest`）、回放（`replay`）在取得正式账本 `Tracker` 后，**每段运行启动子进程之前**在 `BeforeDeliver(ctx, runNo)` 中调用 `tracker.MarkDelivering(ctx, runNo)`，向正式账本的 `reservation_runs` 写入 `(att_id, run_no, delivered=true, usage_known=false)`（`wake` 与 `check` 同时在同一事务更新 `Attempt.Delivery`）。若该步返回错误，禁止启动子进程。
  - **已确认 `cmd.Start()` 失败时的关闭**：若 `BeforeDeliver` 已执行但 `cmd.Start()` 返回错误（即 `InvokeResult.Delivered == false` 且确定子进程未启动），`Engine` 调用 `tracker.CancelDelivering(ctx, runNo)` 将该段的 `reservation_runs.delivered` 置为 `false`（或删除该段意图），使后续统一结算准确释放该段。
- **双路径记账与完成标记**：
  1. `SupportsPerRequestUsage == true`（Claude）：沿用 `Request` + `RunEnd`；仅当收到完整 `result.usage`（`InvokeResult.UsageKnown == true`）、**且** `RunEnd` 在同一账本事务中更新 `usage_requests` 成功并将 `reservation_runs.usage_known = true` 提交后，该段才算已知。
  2. `SupportsPerRequestUsage == false`（如仅返回段总量的驱动）：调用 `UsageSink.RunEndTotal(ctx, run, model, segmentDelta Tokens) error`；仅当 `InvokeResult.UsageKnown == true` 且 `RunEndTotal` 在同一账本事务中落库 `usage_requests` 并将 `reservation_runs.usage_known = true` 成功提交后，该段才算已知；遇到“有终止信封但缺失 `usage`”或“写库失败”时一律保持 `false`。
- **账本作为唯一裁定入口（正常结算 & 启动恢复 `settleOrphans`）**：
  - `Tracker.Settle(ctx)` 与 `wake.settleOrphans` **统一且唯一地依据正式账本的 `reservation_runs` 裁定 `unknown`**：
    - 若不存在任何 `delivered == true` 的行（确认未交付，如取消/启动前阻断/`cmd.Start()` 失败）：`unknown = false`，释放预留；
    - 若存在任意一条 `delivered == true && usage_known == false`（包括 `r0` 已完成、`r1` 刚交付即中断，或 `r0` 缺用量、`r1` 有用量）：`unknown = true`，按预留总额保守计入；
    - 若所有 `delivered == true` 的段均为 `usage_known == true`：`unknown = false`，按实际入账用量结算。
  - 聊天成功发布路径（原 `wake/attempt.go:343`）与失败/概要/回放/`/check` 路径均直接调用 `tracker.Settle(ctx)`（由账本自行裁定，不再由调用方硬编码 `false` 或传入 `res.UsageUnknown()`）。
- **禁止在未证明硬上限时跑 `digest`**：`Capabilities.SupportsHardOutCap == false` 时，直接禁用该驱动的 `digest`（回退为不带概要）。

### 5.3 Claude 驱动：`internal/brain/driver/claude/`
- 完整迁入现 `runner.go` 与 `stream.go` 的 CLI 执行、`writeMCP`、`env`、`args`、`handle`、`initCheck`、`classify`，以及 `BeforeDeliver` 在 `cmd.Start()` 前的调用、`CheckHealth`（探测 `https://api.anthropic.com/`）。
- 显式区分 `st.result.Usage != nil`：只有 `st.result != nil && st.result.Usage != nil && st.stop == ""`（或正常结束带完整 `usage`）时才设置 `InvokeResult.UsageKnown = true`；缺失 `st.result.Usage` 时即使 `st.result != nil` 也必须设为 `false`。

### 5.4 Antigravity 驱动：`internal/brain/driver/antigravity/`（路线 A）

- **配置隔离（AB-01）**：
  - 账户认证与会话存储放在驱动级独立目录 `data/agy/auth_home`；单次运行配置（含 MCP Bearer Token、工具白名单、最小权限规则）写入 `req.AttemptDir`；
  - 若目标 `agy` 版本不支持按尝试目录加载配置文件、只能读写公共配置根时，首版在 `driver/antigravity` 内使用**统一配置根互斥锁**串行化“写配置 → 启动 `agy` → 退出并清理配置”，且**加锁等待必须响应 `ctx.Done()` 与 `req.Deadline`**，覆盖共享同一配置根的所有入口（聊天、概要、检查、回放）。
- **工具禁用与实测门禁（AB-04、AB-05）**：
  - 严禁 `--dangerously-skip-permissions`；
  - 在目标容器实测锁定版本 `agy`，确认禁用内置工具、输入方式（`-p` / stdin）、System Prompt 注入与 `--conversation` 续接、401 归因（账号 vs 本地 MCP）、`usage` 字段口径（含 `thinking_tokens`、缓存、增量/累计）及硬上限支持情况，沉淀 `experiments/v0/fixtures/agy-*.stream.jsonl`。

---

## 6. 业务模块与运维联动改动

| 模块 / 文件 | 修改细节 |
| --- | --- |
| `internal/wake/runtime.go`（新增） | 管理 `brain_runtime`（持久化配置与 `gen`）及 `Switch(ctx, provider, overrides, force, by)`：<br>1. 校验目标驱动已注册、`ReadyCheck()` 通过且（若用于正式聊天）`allow_prod == true`；除非 `--force`，先调 `CheckHealth`；<br>2. 在同一写事务内检查当前与目标驱动均无在途 `probe_att` / `check_att`（有则拒绝切换）；递增 `gen`、更新 `brain_runtime`、在 `brain_provider_states` 保留目标驱动原有私有状态（**仅当其为 `healthy` 且 `pro_windows` 存在有效拒绝窗口时**才补设为 `limited` + `retry_at`）、写入 `BRAIN_SWITCHED` 决策；<br>3. 事务提交后 `wakeUp()`。 |
| `internal/wake/orchestrator.go`<br>`internal/wake/attempt.go`<br>`internal/wake/recovery.go` | 1. `start()` 与 `execute()` 的 `gate()` 在同一写事务内读取并锁定 `RuntimeSnapshot` 传给 `attempt()`。<br>2. `chooseSession()` 检查 `cur.Provider != snap.Provider` 时以 `provider_changed` 关闭旧会话并新建；`SupportsResume == false` 时强制新建。<br>3. `model()` 仅在 `SupportsRateLimitWindow == true` 时读取 `Ledger.Pro(ctx, snap.Provider)`。<br>4. `r1` 与概要后 `fixGate` 读取全局 `Paused` + 共享 `brain_state` + 原驱动 `brain_provider_states[snap.Provider]`。<br>5. 正常成功/失败路径与 `settleOrphans` 统一由 `Ledger.Settle(ctx)` / `SettleAttempt(ctx, att)` 依据 `reservation_runs` 裁定 `unknown`；`RecordRuns` 落库 `Provider`、`Delivered`、`UsageKnown`；`Recover` 清空共享 `brain_state` 及所有 `brain_provider_states` 的 `probe_att`、`check_att`。 |
| `internal/wake/brainstate.go` | 拆分共享写入（`ReportShared`/`RecoverShared` 操作 `brain_state`）与驱动私有写入（`ReportProvider`/`ReportLimited`/`RecoverProvider`/`endProbe` 操作 `brain_provider_states` 并按 `(provider, ver)` 做 CAS）；从 `auth_failed`/`proxy_down`/`config_error` 恢复时检查有效拒绝窗口，有则转为 `limited` + `retry_at`；`RunRecovery` 对共享 `gateway_down` 检查网关，对当前活动驱动的 `proxy_down` 调 `drv.CheckHealth`。 |
| `internal/wake/check.go` | 移除 `checkModel` 常量；`StartCheck` 锁定 `snap.Provider`、`snap.Gen`、`snap.ModelCheck`，租约记在 `brain_provider_states[snap.Provider].check_att`；`finish` 按 `(provider, ver)` CAS 更新该驱动私有状态（恢复时检查拒绝窗口），结算走 `reservation_runs` 统一规则。 |
| `internal/ctxbuild/digest.go`<br>`internal/digest/digest.go` | 1. `BuildSpec` 与 `DigestInput` 显式传入 `Provider` 与 `DigestModel`，`chat_digests` 指纹纳入 `provider`。<br>2. `digest_disabled` 按 `(provider, model)` 隔离；对 `SupportsHardOutCap == false` 的驱动直接跳过 `digest`；`BeforeDeliver` 统一接入 `tracker.MarkDelivering`。 |
| `internal/usage/ledger.go` | `Pro(ctx, provider)`、`ProIn(ctx, q, provider)`、`SaveRateLimit(ctx, provider, att, rep RateLimitReport)` 按 `provider` 隔离；新增 `MarkDelivering`、`CancelDelivering`、`RunEndTotal` 及基于 `reservation_runs` 的 `Settle(ctx)` / `SettleAttempt(ctx, att)`。 |
| `internal/replay/run.go`<br>`internal/app/replay.go` | 1. `ParseCandidate` 主名支持 `claude:` 与 `antigravity:`（`agy:` 作为 `antigravity:` 别名），按对应驱动校验模型。<br>2. **固定回放概要生成方**：每次 `ReplayRun` 冻结独立的 `(digestProvider, digestModel)`，由其自身驱动检查授权、额度与 `SupportsHardOutCap` 能力，额度不足则该判断点统一无概要。<br>3. **回放闸门分层**：`replayGate` 检查全局暂停与正式保护阈值，候选执行与 `BeforeFix` 均检查候选所属驱动的 `Pro` 窗口与状态；`BeforeDeliver` 接入 `tracker.MarkDelivering`。 |
| `internal/ops/p1commands.go`<br>`internal/ops/status.go`<br>`internal/app/app.go`<br>`cmd/bridge/doctor.go` | 1. 新增 `/brain` 命令（`status` / `use` / `model` / `reload`），QQ 切换需 `/confirm` 确认。<br>2. `Status` 展示共享 `brain_state` + 当前活动驱动私有状态（`Provider`、`Gen`、`State`、`ModelChat`）。<br>3. `app.Build` 按配置注册各驱动；`TokenReminder` 仅在配置了 Claude 令牌时触发；`doctor` 按已启用驱动诊断。 |

---

## 7. 部署与测试验证

### 7.1 部署（`deploy/`）
- `deploy/versions.env`、`deploy/Dockerfile`：固定 `agy` 版本并校验，与 `deploy/vendor/claude` 并存；
- `deploy/install.sh`：支持单驱动安装或双驱动共存；
- `deploy/config.example.toml`：补充 `[brain.claude]` 与 `[brain.antigravity]` 示例。

### 7.2 测试矩阵
1. **旧库升级与切回边界（R1）**：
   - 0001～0012 迁移后写入旧 `limited`（无窗口）、`gateway_down`、公共 `config_error`，应用 0013 并验证切到 `antigravity` 启动时状态互不污染、切回后不丢失；
   - 目标驱动已有 `auth_failed` 且同时存在有效拒绝窗口时，`A→B→A` 切回仍保持 `auth_failed` 不降级为 `limited`；验证恢复链（代理恢复，以及 `/check` 获准后完成前才收到拒绝事件）恢复时正确转为 `limited`。
2. **并发与隔离（AB-01）**：双聊天并行、聊天与无工具 `digest`/`format_fix` 并行，以及串行兜底锁响应取消与超时测试。
3. **准入、租约与状态归属（AB-02 / AB-03 / R1）**：`gate` 后热切换覆盖 `r1` 校正、旧尝试报 `auth_failed` 写回原驱动行而不污染新驱动、共享 `gateway_down` 与私有故障并存及恢复、在途 `probe_att`/`check_att` 期间阻断切换。
4. **用量完整性与中断恢复（AB-04 / R2）**：
   - 旧库开放预留升级覆盖 Codex 指出的全部 3 类场景（`Delivery='intended'` 但 `attempt_runs` 为 `spawn_failed` → 释放；有 `result_json` 且旧 Runner 曾写过 `provisional=0` → 保守结算；旧回放有 `usage_requests` 无 `attempts`/`attempt_runs` → 补入 `reservation_runs` 并保守结算）以及无任何持久证据的旧回放/概要预留（保守结算）；
   - 新运行时在写入段记录/写用量/关闭预留之间模拟中断、回放或概要交付前/CLI 启动后中断、`r0` 完成后 `r1` 启动即中断、`cmd.Start()` 失败关闭交付意图、以及成功路径由账本统一裁定。
5. **跨驱动回放（AB-07 / R3）**：同判断点跑 `claude:opus` 与 `antigravity:gemini-2.5-pro`（及 `agy:` 别名），验证固定概要复用、各自额度闸门与取消退出。
