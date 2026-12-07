# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- **基线 SDK 核查发现（`oapi-sdk-go/v3@v3.3.0` 阻塞项）**：实查当前 `v3.3.0` 源码确认 `event/dispatcher` 无 `OnP2CardActionTrigger` 且 `ws/client.go:L421-L422` 直接丢弃 `MessageTypeCard`；因此 v0.3 需按 ADR-002 仅将边缘层 `internal/serve/feishu` 的 SDK 升级至 `v3.14.0`。
- **卡片交互安全与过期边界（回写 `workflow-orchestration/rules.md`）**：拍板 [Q-009](../../questions/Q-009.md) 并沉淀至长期能力规则——卡片按钮仅开放 `Resume` 与 `Export`（`--force` 强制原生 `confirm` 二次弹窗，`Ignore` 保持文本/Web 控制台）、载荷绑定 `task_id`+`transition_seq` 拒绝陈旧卡片、回调对称复用白名单 Fail-Closed 与 `event_id` 持久化去重、采用短同步窗口 + 异步回刷规避飞书 3 秒回调超时。

## 遗留风险与后续跟进

- **飞书开放平台侧配置前提**：进入实施验收（`014-feishu-card-actions-impl`）联调前，需在飞书后台「事件与回调 → 回调配置」启用长连接回调并添加 `card.action.trigger` 后发布一次应用版本。
- **SDK 升级后 `ws.Client.Start` 行为复核**：升级到 `v3.14.0` 后需在 T5.1 核查新版 `ws.Client.Start(ctx)` 是否已原生响应 `ctx.Done()`，决定是否保留或精简 `longconn.go` 外层 goroutine 补偿。
