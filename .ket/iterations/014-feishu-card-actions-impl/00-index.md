# 014-feishu-card-actions-impl

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 014-feishu-card-actions-impl` 可实时查看任务汇总。

## 背景与范围补充

- 依据正式基线 `docs/PRD_v0.3.md`、`docs/TECH_DESIGN_v0.3.md` 与 [Q-009](../../questions/Q-009.md)，完成 T5.1–T5.4 全部实施与真实飞书客户端端到端交互联调。

## 实现取舍与上下文笔记

- 升级 `github.com/larksuite/oapi-sdk-go/v3` 至 `v3.14.0` 后，核实 `ws.Client.Start(callerCtx)` 已原生响应 `ctx` 取消并清理连接，移除 `longconn.go` 针对 v3.3.0 `select {}` 的外层 goroutine 补偿。
- 卡片 `Export` 回调采用 `1500ms` 同步窗口 + `sync.Mutex` 互斥切换到异步 `Im.Message.Patch`（失败降级发文本），消除超时边界竞态，并通过 `JobManager.Go` 纳入 `SIGTERM` 优雅停机等待。
