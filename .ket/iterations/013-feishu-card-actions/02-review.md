# 评审前检查报告 — 013-feishu-card-actions（飞书交互卡片按钮遥控）

## 1. 触发条件与范围（Triggers & Scope）

- **任务 slug：** `013-feishu-card-actions`
- **固定知识提交 SHA：** `396d2684e180d5d413472834be0a49bd68955325`
- **固定代码基线 SHA：** `396d2684e180d5d413472834be0a49bd68955325`
- **受影响能力：** `workflow-orchestration`、`task-state-recovery`、`workspace-integrity`
- **关联仓库：** `main`（`self`）
- **数据契约 / 共享表：** 无（纯本地文件系统 + `state.json` / `events.jsonl` / `~/.fuga/serve-state.json`）
- **Discovery & Readiness notices：**
  - `Discovery: COMPLETE`，`Known omissions: 0`，`Rule coverage: enabled (3/3 recorded rule(s))`，`Open questions: 0`，`Pending writebacks: 0`。
  - `Readiness notices`: No data contracts linked (`Related tables: none`)；已直接核对基线源码与当前 `go.mod` 中 `oapi-sdk-go/v3@v3.3.0` 源码。
  - `ket validate --task 013-feishu-card-actions --as-of 2026-12-06`：0 error / 0 warning / 0 review_required。

## 2. 已有权威依据（Existing Evidence）

### 权威 `recorded` 规则与已采纳 ADR（均为 `written`）
- **`workflow-orchestration`（owner: `guanz42`）：**
  - 所有远程写操作仅限 `resume` / `ignore` / `export`，必须复用 `internal/engine` 对应方法及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫；严禁绕过状态机、修订上限、调用预算与异构准入（来源：`docs/PRD_v0.2.md`、`Q-006`、`Q-008`）。
  - 远程 `resume` 按 `st.OrigRepo` 动态构造 `Engine` 并进程内异步执行，停机须等待子进程组清理；`ignore` 须提供非空 `--reason` 与消歧 `--report <attempt-id>`；`export --force` 保留原 `task_status` 与 `quality_status=FAILED`（来源：`Q-005`、`Q-008`）。
  - 飞书入站指令强制校验 `allowed_open_ids` 白名单（空则 Fail-Closed 拒绝全部指令）与 `event_id` 持久化去重（来源：`Q-008`）。
- **`task-state-recovery`（owner: `guanz42`）：**
  - `state.json` 为唯一状态权威源；`~/.fuga/serve-state.json`（权限 `0600`）同时存放 `TaskCursors` 与 `ProcessedEvents`，必须共用同一把互斥锁与单点原子写入器（来源：`Q-008`、`docs/TECH_DESIGN_v0.2.md` §3）。
- **`workspace-integrity`（owner: `guanz42`）：**
  - 飞书凭据与白名单仅限全局 `~/.fuga/` 或环境变量加载，严禁项目级 `.fuga.json` 覆盖（来源：`Q-008`）。
- **`ADR-002`（`accepted`，`written`，来源 `Q-007`）：**
  - 核心 8 包与 `internal/serve` 保持 Go 标准库零第三方依赖；仅边缘适配层 `internal/serve/feishu` 允许克制引入飞书官方 Go SDK；`internal/engine` 严禁反向依赖 `internal/serve`，serve 层严禁 `os.Stdin`/`os.Exit`。

### 基线代码中已验证安全的探针项
- **写路径守卫复用（P3）：** `internal/serve/actions.go:L152-L246`（`ActionService.Ignore` / `Export` / `StartResume`）已全部复用 `internal/engine` 锁与进程组守卫；卡片回调只需调用同一 `serve.CommandService` 接口即可保持对称安全语义。
- **凭据隔离与依赖边界（P1 / ADR-002）：** `internal/config/config.go:L158-L221` 已做大小写不敏感 `remote` 拦截与结构视图解码；`internal/serve/boundary_test.go` 已自动化校验包依赖与无终端耦合。
- **单点去重存储（P3）：** `internal/serve/watcher.go:L251-L283` 的 `EventDeduper`（`HasProcessedEvent` / `ClaimEvent`）已与 `TaskCursors` 共用 `w.mu` 与原子落盘。

### 候选/新增草案材料（非权威）
- 见第 4 节全部标注 `ai_draft` 的待确认项。

## 3. 冲突、覆盖缺口与跨仓触点（Conflicts, Coverage Gaps & Cross-Repo Touchpoints）

- **规则冲突与覆盖缺口：** `ket validate` 无规则冲突或覆盖缺口告警（3/3 关联能力规则已启用 `coverage_check` 且全覆盖）。
- **关键基线代码阻塞发现（Step 2 源码核查命中）：**
  - `go.mod:L5` 当前锁定 `github.com/larksuite/oapi-sdk-go/v3 v3.3.0`。核查 SDK 源码确认：
    1. `event/dispatcher` 包中**不存在** `OnP2CardActionTrigger` 方法；
    2. `ws/client.go:L418-L425` 中 `handleDataFrame` 遇到 `case MessageTypeCard:` 直接执行 `return` 丢弃！
  - 因此在当前 `v3.3.0` 基线上**无法通过 WebSocket 长连接接收卡片交互回调**，必须将边缘适配层 SDK 升级至支持长连接 `card.action.trigger` 的稳定版（当前模块代理最新可用版本为 `v3.14.0`）。
- **代码触点范围（均在 `main` 仓）：** `go.mod` / `go.sum`、`internal/serve/feishu/client.go`、`internal/serve/feishu/longconn.go`、`internal/serve/feishu/commands.go`（及新增 `card_actions.go`）、`cmd/fuga/serve.go`、`internal/serve/notifier.go`（若卡片需携带 `checkpoint_sha`/可导出状态标志）。

## 4. 待确认问题（Questions to Confirm）

当前仓库无既有 `open` 或待回写 `Q-ID`。以下 3 项均为本轮核查基线后新提出的 `ai_draft` 待确认决策：

### 1. `[ai_draft]` 卡片按钮动作集合、强制导出确认与旧卡片防误触边界（对应 P3 / P4）
- **触发条件：**
  1. 聊天历史中保留着旧通知卡片，任务已在终端或新轮次推进至更高 `transition_seq` 或新 `checkpoint_sha`，用户误点旧卡片上的按钮；
  2. 任务处于 `WAITING_USER` 且测试/评审未通过时，卡片上点击导出涉及 `--force` 语义；
  3. 阻塞卡片包含 `finding_id`，但权威规则要求 `ignore` 必须附带非空人工原因（`--reason`）。
- **基线证据：**
  - `internal/serve/feishu/client.go:L79-L120` 当前 `BuildCardContent` 仅输出静态 `lark_md` 文本，未包含交互按钮与快照版本绑定载荷。
  - `internal/serve/actions.go:L152-L246` 中 `Ignore` 强制校验非空 `reason`，`Export(false)` 拒绝未通过候选，`Export(true)` 保留 `task_status` 与 `quality_status=FAILED`（`Q-005`）。
- **待确认行为：**
  1. 首版卡片按钮范围：是否采用**方案 A（克制版）**——卡片仅放 **`Resume`**（任务 `WAITING_USER`/`FAILED` 且空闲时）与 **`Export`**（`COMPLETED` 放普通导出；`WAITING_USER` 且有候选时放带飞书原生 `confirm` 二次弹窗的 **`强制导出 (--force)`**），而需要写理由的 **`Ignore`** 仍保持文本指令 / Web 控制台（或卡片内附带快捷复制提示）？还是**方案 B**——在卡片内嵌表单输入框支持直接填写 `reason` 执行 `Ignore`？
  2. 旧卡片防误触策略：按钮载荷绑定发卡时的 `task_id` + `transition_seq`（及可选 `checkpoint_sha`）；若点击时 `state.json` 的 `transition_seq` 已前进，是否**直接拒绝并 Toast 提示「卡片已过期，请查看最新状态」**？

### 2. `[ai_draft]` 飞书 SDK 升级与卡片回调 3 秒超时 / 原卡片回刷策略（对应 ADR-002 / P4）
- **触发条件：**
  1. 现有 `oapi-sdk-go/v3@v3.3.0` 在 `ws/client.go:L421-L422` 丢弃 `MessageTypeCard` 且缺少 `OnP2CardActionTrigger`；
  2. 飞书 `card.action.trigger` 回调要求 **3 秒内返回响应**，而 `engine.Export` 需在 `verify-tmp/` 执行 `git clone` + `git apply` + `git write-tree`，大型仓库耗时可能接近或超过 3 秒；`StartResume` 当前同步 `preflightWait` 为 `150ms`。
- **基线证据：**
  - `go.mod:L5` 依赖 `github.com/larksuite/oapi-sdk-go/v3 v3.3.0`；`ws/client.go:L125` 存在 `select {}` 停机限制、`L421-L422` 丢弃 `MessageTypeCard`。
  - `internal/serve/actions.go:L125,L238-L245`（`preflightWait = 150ms`）与 `internal/engine/delivery.go:L179-L239`（同步 `Export`）。
- **待确认行为：**
  1. 确认允许按 ADR-002 将边缘层 `github.com/larksuite/oapi-sdk-go/v3` 升级至支持长连接卡片回调的稳定版本（如 `v3.14.0`，核心 8 包与 `internal/serve` 保持零第三方依赖，并同步核查新版是否已修复 `ws.Client.Start` 响应 `ctx.Done()`）。
  2. 确认按钮点击反馈形态：
     - **`Resume`**：在 3 秒内完成前置校验并返回 `Toast`（「已受理恢复」或锁冲突/拦截原因）+ **同步更新原卡片**（禁用按钮并附带触发人/时间/结果摘要）；
     - **`Export`**：若同步导出在短超时内完成则直接 `Toast` + 更新原卡片；还是统一采用「快速 `Toast` 受理 + 后台执行后异步补发消息/更新卡片」以彻底规避大仓库 3 秒回调超时？

### 3. `[ai_draft]` 卡片回调安全链对称性与飞书后台回调配置前提（对应 P1 / P4）
- **触发条件：**
  1. 卡片投递到群聊时，群内任意非白名单成员或未配置 `allowed_open_ids` 时点击按钮；
  2. 网络重试或用户双击按钮导致同一 `event_id` 重投（或两次连续点击产生不同 `event_id`）。
- **基线证据：**
  - `internal/serve/feishu/commands.go:L77-L115` 已实现文本指令的 `HasProcessedEvent` → `allowed_open_ids`（空则 Fail-Closed）→ `allowed_chat_ids` → `ClaimEvent` 先落盘再执行流水线。
  - `internal/serve/watcher.go:L251-L283` `ServeState.ProcessedEvents` 已与 `TaskCursors` 共享单锁原子落盘。
- **待确认行为：**
  1. 确认卡片回调**严格复用**文本指令的同一套 Fail-Closed 安全链（空 `allowed_open_ids` 拒绝、`operator.open_id` 白名单、可选 `context.open_chat_id` 白名单、`ClaimEvent(event_id)` 先落盘防重放），未授权点击仅返回错误 `Toast`、**不更新原卡片、不泄露任务详情**，同时在本地 stderr 记录 `open_id`/`chat_id`。
  2. 确认用户接受飞书开放平台侧的前置操作：在飞书后台 **事件与回调 → 回调配置** 选择「使用长连接接收回调」并添加 **`card.action.trigger`**，然后重新发布一次应用版本。

## 5. 参与人、责任人与截止日期（Required Participants, Owners & Due Dates）

- **应到场参与人：** `guanz42`（项目负责人 & `workflow-orchestration` / `task-state-recovery` / `workspace-integrity` 能力 owner & `main` 仓库维护人）
- **待拍板项与责任人：**
  | 编号 | 事项 | Owner | 建议截止日期 |
  | :--- | :--- | :--- | :--- |
  | `ai_draft #1` | 卡片按钮动作集合（是否含表单 `Ignore` / `Export --force` 弹窗）与旧卡片 `transition_seq` 过期拒绝策略 | `guanz42` | `2026-12-13` |
  | `ai_draft #2` | `oapi-sdk-go/v3` 升级至 `v3.14.0` 与按钮回调反馈 / `Export` 3 秒超时处理策略 | `guanz42` | `2026-12-13` |
  | `ai_draft #3` | 卡片回调复用白名单 Fail-Closed + `event_id` 去重及飞书后台开启 `card.action.trigger` 长连接回调 | `guanz42` | `2026-12-13` |
