# PRD v0.3｜Fuga Remote 飞书交互卡片按钮遥控

**项目名称**：Fuga（赋格）｜**新增能力**：飞书出站通知卡片内嵌交互按钮（一键 `Resume` / `Export`）
**版本**：v0.3（正式基线）· 2026-12-06
**上游基线（保持冻结）**：[PRD.md](PRD.md)（v0.1）· [PRD_v0.2.md](PRD_v0.2.md)（v0.2）
**关联技术设计**：[TECH_DESIGN_v0.3.md](TECH_DESIGN_v0.3.md)
**立项与架构决策**：[Q-009](../.ket/questions/Q-009.md) · [ADR-002](../.ket/decisions/ADR-002.md) · [Q-005](../.ket/questions/Q-005.md) · [Q-008](../.ket/questions/Q-008.md)

---

## 1. 背景与动机

v0.2 已交付 `fuga serve` 本地/局域网 Web 控制台与飞书自建应用 WebSocket 长连接双向通知/文本遥控（`list`/`status`/`resume`/`ignore`/`export`）。在真实手机端使用场景中，用户收到阻塞或完成卡片后仍需手动键入 `resume <task-id>` 或 `export <task-id> --force`，在移动端输入任务 ID 与参数体验偏重。

**v0.3 目标是在不引入公网回调服务器、不破坏既有状态机与安全红线的前提下，让用户直接在飞书通知卡片内一键完成高频动作（`Resume` / `Export`），并及时看到 Toast 提示与原卡片状态回刷。**

## 2. 目标与非目标

**目标用户**：v0.1/v0.2 的同一批个人开发者（单用户、单机 + 飞书移动端/桌面端）。

**目标（Goals）**
- **G1**：在飞书出站通知卡片上按任务真实状态渲染受控交互按钮（`Resume`、`Export` 或带原生二次确认弹窗的 `强制导出 (--force)`）。
- **G2**：继续通过飞书 WebSocket 长连接接收 `card.action.trigger` 卡片回调（免公网域名/回调 URL）。
- **G3**：严格防止历史旧卡片误触（绑定 `task_id` + `transition_seq` 校验）与未授权点击（完全复用白名单 Fail-Closed + `event_id` 持久化去重）。
- **G4**：在飞书 3 秒回调超时窗口内提供即时 `Toast` 与原卡片状态回刷（大仓库 `Export` 采用快速受理 + 异步更新原卡片，不报回调超时）。

**非目标（Non-Goals）**
- 不在卡片内嵌表单输入框执行 `Ignore`（因 `ignore` 须填写人工 `--reason` 且可能涉及 `--report` 消歧，继续沿用飞书文本指令与 Web 控制台，见 Q-009）。
- 不做远程 `init` / 创建新任务、不做代码 Diff 审批或自动 `merge`/`push`。
- 不改变核心 8 包与 `internal/serve` 零第三方依赖红线（ADR-002），不引入公网 HTTP 回调端口。

## 3. 功能需求（FR）

| 编号 | 需求 | 说明 |
| :--- | :--- | :--- |
| C-FR-01 | 状态感知卡片按钮渲染 | `BuildCardContent` 根据 `TaskStatus`、`QualityStatus` 与 `CandidateAvailable` 渲染操作按钮：`WAITING_USER`/`FAILED` 显示 `Resume`；存在候选快照时，`COMPLETED` 且通过（`PASSED`/`ACCEPTED_WITH_RISKS`）显示 `Export`，未通过或未完成显示带飞书原生 `confirm` 二次弹窗的 `强制导出 (--force)`；`RUNNING` 态不渲染写按钮。 |
| C-FR-02 | 长连接 `card.action.trigger` 回调接入 | 升级边缘适配层 `oapi-sdk-go/v3` 至 `v3.14.0`，在同一 WebSocket 长连接 `EventDispatcher` 上注册 `OnP2CardActionTrigger`，统一交由 `ActionService` / `CommandService` 执行。 |
| C-FR-03 | 陈旧卡片防误触 | 每个按钮 `value` 携带发卡时的 `task_id`、`transition_seq`、`fuga_action` 与 `force`。回调执行前读取最新 `state.json`，若 `current.TransitionSeq != cardSeq`，直接拒绝执行并返回 `Toast`（「卡片已过期，请查看最新状态」）同时回刷移除该旧卡片的按钮。 |
| C-FR-04 | 3 秒响应与原卡片回刷 | `Resume` 在回调内完成前置锁/守卫校验后同步返回 `Toast` 并回刷原卡片（移除按钮、附加触发结果说明）；`Export` 在短同步窗口内完成则直接返回终态 `Toast` + 更新卡片，超时未完则先返回「已受理导出」`Toast` 与进行中卡片，完成后异步调用飞书消息更新接口（失败降级补发文本消息）写回结果与补丁路径，遵守 Q-005 状态语义。 |
| C-FR-05 | 对称安全链与防重放 | 卡片回调严格按序执行：`HasProcessedEvent(event_id)` → `allowed_open_ids`（空即 Fail-Closed 拒绝）→ 可选 `allowed_chat_ids` → `ClaimEvent(event_id)` 原子落盘 `~/.fuga/serve-state.json` → 业务执行。未授权点击仅返回错误 `Toast`、**不更新原卡片、不泄露任务信息**，并在本地 stderr 通过 `slog` 打印 `open_id`/`chat_id`。 |

## 4. 核心验收标准（AC）

- **C-AC-01（按钮渲染与原生二次确认）**：`WAITING_USER` 有候选卡片包含 `Resume` 与带 `confirm` 弹窗的 `Export --force`；`COMPLETED` 且 `PASSED` 卡片仅包含普通 `Export`；`RUNNING` 卡片不含写按钮；所有按钮 `value` 均包含准确的 `task_id` 与 `transition_seq`。
- **C-AC-02（陈旧卡片拦截）**：向回调处理器提交 `transition_seq` 落后于当前 `state.json` 的点击事件时，不触发任何 `StartResume`/`Export` 写操作，返回过期 `Toast` 且回刷卡片移除操作按钮。
- **C-AC-03（安全链与防重放）**：`allowed_open_ids` 为空、非白名单 `operator.open_id`、非白名单 `context.open_chat_id` 点击按钮全部拒绝并返回错误 `Toast`、不返回更新卡片；相同 `event_id` 重放（含重启重载 `serve-state.json` 后）不重复执行写操作。
- **C-AC-04（`Resume` 与 `Export` 回调体验及 3s 超时兜底）**：点击 `Resume` 正常返回受理 `Toast` + 更新卡片（并发锁冲突返回错误 `Toast` 且 Fail-Closed）；快速 `Export` 同步返回终态 `Toast` + 更新卡片（`--force` 严格遵守 Q-005 保留 `WAITING_USER`/`FAILED`）；慢速 `Export` 在短超时窗口内及时返回受理 `Toast` 并于后台完成后异步回刷原卡片/补发结果，且优雅停机等待在途异步导出完成。
- **C-AC-05（架构与依赖边界）**：升级 `oapi-sdk-go/v3` 至 `v3.14.0` 后，自动化边界测试 `TestArchitectureAndDependencyBoundaries` 仍全绿（核心 8 包与 `internal/serve` 零第三方依赖，`internal/engine` 不依赖 `internal/serve`，无 `os.Stdin`/`os.Exit`）。
- **C-AC-06（真实飞书联调）**：在飞书后台开通 `card.action.trigger` 长连接回调并发布版本后，实测点击卡片 `Resume` / `Export --force`（确认弹窗）均能收到 `Toast` 与原卡片更新。

## 5. 飞书开放平台前置配置说明

除 v0.2 已配置的事件订阅（`im.message.receive_v1`）与权限（`im:message:send_as_bot`、`im:message.p2p_msg:readonly`）外，启用 v0.3 卡片按钮只需在飞书开放平台补充一步：
1. 进入 **事件与回调 → 回调配置** → 订阅方式选 **「使用长连接接收回调」** → 保存；
2. 点击 **添加回调** → 勾选 **`card.action.trigger`**（卡片回传交互）；
3. 在 **版本管理与发布** 中发布一次新版本。
