# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- **`oapi-sdk-go/v3@v3.14.0` 原生停机与常量变更**（回写 `workflow-orchestration/rules.md`）：`v3.14.0` 已原生支持 `ws.Client.Start(callerCtx)` 优雅取消与长连接 `OnP2CardActionTrigger`，不再需要 v3.3.0 的外层 goroutine 补偿；另该版本移除了 `larkim.ReceiveIdTypeOpenId`/`ReceiveIdTypeChatId` 常量，需使用字符串字面量 `"open_id"`/`"chat_id"`。
- **3 秒回调同步/异步边界防竞态**：`CardActionHandler.handleExportAction` 以 `sync.Mutex + timedOut` 原子决定走同步回调返回或后台异步 `Im.Message.Patch` 回刷，防止在 `1500ms` 临界点出现卡片永不更新或双回刷。
- **真实飞书端到端实测通过（`C-AC-06`）**：已在真实飞书客户端实测 `task-card-live-1` 点击「强制导出 (--force)」弹出原生二次确认框、成功 `Toast`、原卡片自动回刷移除按钮及 Tree SHA 校验补丁生成（Q-005 保留 `WAITING_USER`/`FAILED`），并实测 `task-card-stale-1` 陈旧卡片拦截与零写入副作用。

## 遗留风险与后续跟进

- 真实长耗时 `Resume`（通过卡片触发真实 `codex`/`claude` CLI 跑完闭环）待日常实际需求中自然覆盖；并发锁冲突、异步导出超窗回刷与停机等待均已由 `-race` 单测覆盖。
