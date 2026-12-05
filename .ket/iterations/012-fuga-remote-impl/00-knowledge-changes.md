# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- **`.fuga.json` 大小写绕过与结构性隔离**（回写 `workspace-integrity/rules.md`）：Go `encoding/json` 按大小写不敏感匹配结构体字段，单独检查 `probe["remote"]` 会被 `"Remote"` 绕过；实现中同时做顶层键 `strings.EqualFold` 拦截与不含 `Remote` 字段的项目配置视图解码，并统一了任务列表/详情/事件路径的 `safeTaskIDRe` + symlink + `st.TaskID` 一致性校验。
- **`serve-state.json` 单点原子写入与基线/停机边界**（回写 `task-state-recovery/rules.md`）：`TaskCursors` 与飞书入站 `ProcessedEvents` 必须共享 `Watcher` 的同一互斥锁与原子落盘路径，防止互相覆盖；仅启动首轮扫描为历史任务播种基线（`baselineSeeded`），确保运行期新任务从 seq 1 起完整送达；本机 `ctx` 取消停机中断批次时不提前推进游标，避免重启漏发。
- **飞书 SDK 边界与浏览器 SSE 实作约束**（回写 `workflow-orchestration/rules.md`）：`oapi-sdk-go/v3@v3.3.0` 的 `ws.Client.Start` 以无条件 `select {}` 结尾且默认 HTTP Client 无超时，必须在调用层补充 `10s` 单次超时 + `WithReqTimeout` 防止卡死 Watcher/SSE，并在 `LongConn.Start` 外层监听 `ctx.Done()` 保障优雅停机；浏览器 `EventSource.onmessage` 不接收具名 `event:` 帧，控制台改用 `fetch()` + `ReadableStream` 解析 SSE 帧。
- **依赖边界自动化守护**：在 `internal/serve/boundary_test.go` 中通过 `go list -json` + AST 检查固化 ADR-002 与 R-AC-07，后续迭代自动回归。

## 遗留风险与后续跟进

- **真实飞书租户线上联调**：当前飞书卡片发送、长连接指令解析、白名单 Fail-Closed 与 `event_id` 持久化去重均通过离线 Fake/单测验证，尚未在真实飞书开放平台自建应用下执行端到端线上冒烟，首次上线前需实测一次。
- **SDK 底层连接 goroutine 回收**：`oapi-sdk-go/v3@v3.3.0` 未暴露 `ws.Client.Close/Stop`，当前依赖进程退出回收底层 SDK 连接 goroutine；若后续升级新版 SDK 支持显式关闭或修复 `ctx.Done()`，可移除外层补偿包装。
