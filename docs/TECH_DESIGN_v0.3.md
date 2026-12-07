# 技术方案与实施拆解 v0.3｜飞书交互卡片按钮遥控

**对应需求基线**：[PRD_v0.3.md](PRD_v0.3.md)
**上游基线**：[TECH_DESIGN_v0.2.md](TECH_DESIGN_v0.2.md)
**关联决策**：[Q-009](../.ket/questions/Q-009.md) · [ADR-002](../.ket/decisions/ADR-002.md) · [Q-005](../.ket/questions/Q-005.md) · [Q-008](../.ket/questions/Q-008.md)
**所属设计迭代**：`013-feishu-card-actions`（后续实施迭代：`014-feishu-card-actions-impl`）

---

## 1. 架构变更总览与依赖边界

```text
internal/serve
  ├── notifier.go      # Notification 新增 CandidateAvailable bool（复用 state.Load 事实）
  └── actions.go       # JobManager 增加 TrackAsync / 支持优雅停机等待在途异步导出

internal/serve/feishu（唯一允许引入 oapi-sdk-go/v3 的边缘适配层，ADR-002）
  ├── client.go        # BuildCardContent 升级：按状态渲染 action 按钮 + confirm 弹窗 + 支持渲染“已处理/已过期”无按钮态卡片
  ├── longconn.go      # 升级 oapi-sdk-go/v3 -> v3.14.0；核查新版 ws.Client.Start 的 ctx 取消行为
  ├── commands.go      # BuildEventDispatcher 同时挂载 OnP2MessageReceiveV1 与 OnP2CardActionTrigger
  └── card_actions.go  # 新增：CardActionHandler（白名单 Fail-Closed / event_id 去重 / transition_seq 过期校验 / Resume & Export 回调调度 / 3s 窗口与异步 Patch）
```

- **依赖边界零松动（ADR-002）**：仅 `go.mod` 将 `github.com/larksuite/oapi-sdk-go/v3` 从 `v3.3.0` 升级为 `v3.14.0`；核心 8 包与 `internal/serve` 保持 100% 标准库零第三方依赖，由 [boundary_test.go](../internal/serve/boundary_test.go) 自动回归守卫。

---

## 2. 卡片载荷与按钮渲染设计（`internal/serve/feishu/client.go`）

### 2.1 `serve.Notification` 最小扩展
在 `internal/serve/notifier.go` 的 `Notification` 结构体中新增 1 个字段：
```go
CandidateAvailable bool
```
在 `notificationForEvent` 中填充（与 `collectBlocking` 复用同一份 `state.Load(taskDir)` 读取，避免重复 IO）：`CandidateAvailable: st.CandidateAvailable && st.CheckpointSHA != ""`。

### 2.2 卡片按钮渲染矩阵（Card JSON 1.0 `action` 组件）
继续沿用飞书全端兼容的交互卡片结构（`config` / `header` / `elements`），并在 `elements` 末尾按状态追加 `action` 按钮组：

| 任务状态条件 | 渲染按钮 | 按钮样式与二次确认 |
| :--- | :--- | :--- |
| `TaskStatus ∈ {WAITING_USER, FAILED}` | **恢复任务（Resume）** | `type: "primary"`，无弹窗 |
| `CandidateAvailable && TaskStatus == COMPLETED && QualityStatus ∈ {PASSED, ACCEPTED_WITH_RISKS}` | **导出补丁（Export）** | `type: "default"`，无弹窗 |
| `CandidateAvailable && (TaskStatus != COMPLETED \|\| QualityStatus ∈ {FAILED, PENDING})` | **强制导出（--force）** | `type: "danger"`，附飞书原生 `confirm` 二次确认弹窗（提示质量未通过、导出后按 Q-005 保留原状态与 `quality_status=FAILED`） |
| `TaskStatus == RUNNING` | 不渲染按钮 | — |

### 2.3 按钮 `value` 载荷契约
所有按钮 `value` 字段使用扁平字符串 KV，避免数字精度与反序列化歧义：
```json
{
  "fuga_action": "resume",
  "task_id": "task-abc123",
  "transition_seq": "7",
  "force": "false"
}
```
若通知卡片处于阻塞态（`len(n.Blocking) > 0`），在正文保留 `finding_id` 与 `--report <attempt_id>` 提示（供需要填写 `--reason` 时复制发送 `ignore` 文本指令或去控制台操作）。

### 2.4 卡片回刷形态（`BuildCardContentWithNote`）
新增辅助函数 `BuildCardContentWithNote(n serve.Notification, actionNote string) (string, error)`（或 `BuildResolvedCard`）：
- 复用卡片头部与正文，**移除 `action` 按钮元素**，在底部追加 `note` 元素显示处理结果（例如 `✅ 已受理恢复（触发者：ou_xxx · 18:50:12）`、`⚠️ 卡片已过期（当前 seq=9），请查看最新状态`、`⏳ 正在重建并校验 candidate.patch…`）。
- 彻底消除同一张历史卡片上的重复误点。

---

## 3. 卡片回调处理管线与 3 秒超时保护（`internal/serve/feishu/card_actions.go`）

### 3.1 独立领域结构（便于全离线单测）
```go
type InboundCardAction struct {
	EventID       string
	OpenMessageID string
	OpenChatID    string
	OperatorOpenID string
	Value         map[string]string
}

type CardToast struct {
	Type    string // "info" | "success" | "warning" | "error"
	Content string
}

type CardActionResult struct {
	Toast       *CardToast
	UpdatedCard string // 非空时通过 callback.CardActionTriggerResponse.Card 同步回刷原卡片
}
```

### 3.2 严格安全与状态校验顺序（`HandleCardAction`）
1. **事件防重放预检**：`eventID != "" && deduper.HasProcessedEvent(eventID)` → 返回 `Toast(info: "该操作已处理，请勿重复点击")`，不执行写操作、不改卡片。
2. **白名单 Fail-Closed（与 `commands.go` 完全对称）**：
   - `len(allowedOpenIDs) == 0` → 本地 `slog.Info` 记录 `open_id`/`chat_id`，返回 `Toast(warning: "远程遥控未启用：请在全局配置设置 remote.feishu.allowed_open_ids")`，`UpdatedCard = ""`；
   - `operator.open_id ∉ allowedOpenIDs` → 本地 `slog.Warn` 记录，返回 `Toast(error: "无权限：当前操作者不在白名单内")`，`UpdatedCard = ""`；
   - `len(allowedChatIDs) > 0 && open_chat_id ∉ allowedChatIDs` → 本地 `slog.Warn` 记录，返回 `Toast(error: "无权限：当前会话不在白名单内")`，`UpdatedCard = ""`。
3. **载荷解析校验**：解析 `fuga_action`（仅限 `resume`/`export`）、`task_id`、`transition_seq`（非负整数）、`force`（`true`/`false`）；非法载荷直接返回错误 `Toast`。
4. **陈旧卡片过期校验（Q-009）**：
   - 读取 `detail, err := svc.TaskDetail(taskID)`；任务不存在则返回错误 `Toast`；
   - 若 `detail.State.TransitionSeq != cardSeq`：
     - **不消费写操作**，返回 `Toast(warning: fmt.Sprintf("卡片已过期（当前 seq=%d），请查看最新状态", detail.State.TransitionSeq))`；
     - 同步回刷原卡片移除按钮并附过期说明。
5. **原子持久化 `event_id` 去重**：调用 `already, err := deduper.ClaimEvent(eventID)`（写入 `~/.fuga/serve-state.json`），失败则 Fail-Closed 返回错误 `Toast`；若并发重投命中 `already == true` 则直接返回 info `Toast`。
6. **受控动作执行与 3 秒超时兜底**：
   - **`resume`**：调用 `svc.StartResume(taskID, "")`（内置 `150ms` `preflightWait` 远小于 3 秒）：
     - 成功 → `Toast(success: "已受理恢复 " + taskID)` + 回刷原卡片（移除按钮，追加「已受理恢复」说明）；
     - 失败（如 `409` 锁冲突或进程守卫拦截）→ `Toast(error: err.Error())`，不移除按钮或附加失败提示供人工排查。
   - **`export`**：在受管 goroutine（挂载至 `JobManager` 或独立 WaitGroup，随 `SIGTERM` 优雅等待）中执行 `svc.Export(taskID, force)`，回调主路径等待短同步窗口 `exportSyncWait`（默认 `1500ms`）：
     - **窗口内完成**：
       - 成功 → `Toast(success: "导出成功")` + 同步回刷原卡片（展示 `patch_path`、`task_status`、`quality_status`）；
       - 失败 → `Toast(error: err.Error())`（若为临时失败可保留按钮）。
     - **超过 `1500ms` 仍在执行（大仓库兜底）**：
       - 回调立即返回 `Toast(info: "已受理导出，正在重建并校验补丁…")` + 回刷卡片为「⏳ 正在导出…」状态（确保远在飞书 3 秒超时前响应）；
       - 后台 goroutine 完成后，调用 `PatchCardFunc(ctx, openMessageID, finalCardJSON)`（基于 `client.Im.Message.Patch`）更新原卡片；若 Patch 失败（例如卡片超过飞书可编辑时限或网络错误），降级通过 `SendTextFunc(ctx, openChatID, summary)` 补发文本结果通知。

### 3.3 `OnP2CardActionTrigger` 适配器映射
在 `BuildEventDispatcher` 中同时注册：
- `OnP2MessageReceiveV1`（既有文本指令）
- `OnP2CardActionTrigger`（新增卡片回调）：提取 `Header.EventID`、`Event.Operator.OpenID`、`Event.Context.OpenChatID`、`Event.Context.OpenMessageID`、`Event.Action.Value` → 调用 `CardActionHandler.HandleCardAction` → 映射为 `*callback.CardActionTriggerResponse{Toast, Card: &callback.Card{Type: "raw", Data: cardObj}}`。

---

## 4. 实施任务拆解（建议后续迭代 `014-feishu-card-actions-impl`）

- **T5.1 · 升级 `oapi-sdk-go/v3` 至 `v3.14.0` 与长连接核查**
  - 更新 `go.mod`/`go.sum`，核查新版 `ws.Client.Start(ctx)` 是否原生响应 `ctx.Done()`，验证 `TestArchitectureAndDependencyBoundaries` 与既有 11 包全绿。
- **T5.2 · `Notification.CandidateAvailable` 与交互卡片按钮渲染**
  - 扩展 `internal/serve/notifier.go` 与 `internal/serve/feishu/client.go`（按钮矩阵、`confirm` 弹窗、无按钮回刷态），补齐按钮/载荷/转义单元测试。
- **T5.3 · `CardActionHandler` 安全链、过期保护、3s 异步导出兜底与 CLI 接线**
  - 新增 `internal/serve/feishu/card_actions.go` 与 `card_actions_test.go`，接线 `BuildEventDispatcher` 与 `cmd/fuga/serve.go`（`Im.Message.Patch` + 优雅停机等待在途异步导出）。
- **T5.4 · 全量回归与真实飞书后台 `card.action.trigger` 联调验收**
  - `go vet ./...`、`go test -race ./...`、`ket validate` 全绿，实测真实飞书手机/桌面端点击按钮、弹窗确认与原卡片更新。
