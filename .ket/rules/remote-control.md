---
status: active
paths:
  - "cmd/fuga/serve.go"
  - "internal/config/**"
  - "internal/serve/**"
verified_at: 9e9db3b29f621f6d3e03f959625d5eefbbe90d10
tags:
  - remote-control
summary: "远程执行、鉴权、飞书卡片与持久化去重"
---

# Fuga 远程控制与飞书卡片

## 边界与异常

- **远程控制形态边界（v0.2）：** `fuga serve` 提供本机只读控制台 + 飞书通知，并经 Web HTTP 与飞书自建应用 WebSocket 长连接开放受控遥控写操作（仅限 `resume` / `ignore` / `export`）。所有远程写操作必须复用 `internal/engine` 对应方法及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫（锁冲突映射 HTTP `409` 且 Fail-Closed），严禁绕过状态机、修订上限、调用预算与异构准入；远程 `resume` 须按任务 `st.OrigRepo` 动态构造 `Engine` 并在进程内异步执行（HTTP 返回 `202 Accepted`），`fuga serve` 退出时须取消并等待子进程组确认退出；远程 `ignore` 须支持 `finding_id`、`--reason` 与消歧用 `--report <attempt-id>`。出站通知单次调用与飞书 SDK HTTP 客户端均须配置有界超时（防止卡死 Watcher 与 SSE），边缘层飞书 SDK 已升级至 `oapi-sdk-go/v3@v3.14.0`（原生支持 `ws.Client.Start(ctx)` 优雅取消与长连接 `card.action.trigger` 卡片回调）。默认仅监听 `127.0.0.1`（本机免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` 或 CSRF 校验）；非回环监听强制通过 `--token-file`（默认 `~/.fuga/serve.token`，权限 `0600` 且非符号链接）或 `FUGA_SERVE_TOKEN` 鉴权，不提供命令行明文 `--token`，缺失则拒绝启动（退出码 `2`）。飞书入站指令强制校验 `allowed_open_ids` 白名单（未配置则 Fail-Closed 拒绝含只读查询在内的全部指令，仅保留出站通知）与 `event_id` 持久化去重；飞书凭据与远程配置仅限全局 `~/.fuga/` 或环境变量，严禁项目级 `.fuga.json` 覆盖。核心包维持 Go 标准库零第三方依赖，仅边缘适配层可按 [ADR-002](../decisions/002-edge-dependencies.md) 克制引入必要依赖；`internal/engine` 不得反向依赖 `internal/serve`，serve 层同样不读 `os.Stdin`、不 `os.Exit`（见 [Q-006](../questions/Q-006.md)、[Q-007](../questions/Q-007.md)、[Q-008](../questions/Q-008.md) 与 `docs/TECH_DESIGN.md` §7–§8）。

- **飞书交互卡片按钮边界（v0.3）：** 飞书通知卡片内嵌按钮首版仅开放 `Resume` 与 `Export`（未通过或未完成候选的 `Export --force` 强制附飞书原生 `confirm` 二次确认弹窗并沿用 Q-005 状态语义，`RUNNING` 态不渲染写按钮）；需要人工理由的 `Ignore` 维持文本指令与 Web 控制台。按钮载荷须绑定发卡时的 `task_id` 与 `transition_seq`，点击陈旧卡片（`state.json` 的 `transition_seq` 已前进）直接拒绝并弹 `Toast` 提示过期同时移除按钮。卡片回调（`card.action.trigger`）严格复用文本指令的白名单 Fail-Closed（空 `allowed_open_ids` 全拒绝）与 `event_id` 持久化去重，未授权点击仅返回错误 `Toast`、不改原卡片、不泄密；回调返回 `Toast` 并回刷原卡片，其中 `Export` 采用短同步窗口 + 异步回刷/补发消息以防触碰飞书 3 秒回调超时；边缘层 `oapi-sdk-go/v3` 升级至 `v3.14.0` 仍严格遵守 [ADR-002](../decisions/002-edge-dependencies.md)（见 [Q-009](../questions/Q-009.md)、`docs/PRD.md` §4.3 与 `docs/TECH_DESIGN.md` §8）。

来源见[工作流规则](workflow-orchestration.md#来源与未知项)。
