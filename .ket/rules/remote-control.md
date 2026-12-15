---
status: active
paths:
  - "cmd/fuga/serve.go"
  - "internal/config/**"
  - "internal/serve/**"
verified_at: 9e9db3b29f621f6d3e03f959625d5eefbbe90d10
tags:
  - remote-control
summary: "多 IM 远程控制、渠道无关移动交互内核、飞书 Card 2.0、短效跳转票据与持久化去重"
---

# Fuga 远程控制与多 IM 移动交付

## 边界与异常

- **远程控制与多 IM 抽象边界（ADR-004 / ADR-009）：** `fuga serve` 提供移动优先 Web 证据工作台与多 IM 渠道接入，经 `internal/serve/mobile` 统一编排路由、鉴权、去重、陈旧卡片自愈、能力降级（原地两步确认与会话微向导）和四段式语义视图 `CardDoc`；各 IM 边缘适配器置于 `internal/serve/channel/<platform>`（本期落地 `channel/feishu`，Telegram / 钉钉官方 SDK / 企微免公网模式纳入配置与内核支撑，于后续阶段实现）。遵循 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md) 克制按需引入第三方依赖（不强制仅用标准库，但禁止随意 import 且严禁向任意 `internal/*` 导出接口泄漏第三方类型）。所有远程写操作必须复用 `internal/engine` 对应方法及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫（锁冲突映射 HTTP `409` 且 Fail-Closed），严禁绕过状态机、修订上限、调用预算与异构准入；远程 `create`/`resume` 按目标仓库路径动态构造 `Engine` 并在进程内异步执行（HTTP 返回 `202 Accepted`），`fuga serve` 退出时须取消并等待所有渠道与子进程组确认退出；`cancel` 仅允许中止当前 `serve` 进程托管的活跃任务；`commit` 仅限已通过质量门禁且补丁 Tree SHA 校验通过的任务在原仓本地合并提交或创建新本地分支，**全链路严禁 `git push`**（见 [ADR-006](../decisions/006-local-merge-commit-and-progress-cards.md)）。
- **鉴权、白名单与短效跳转票据：** 默认仅监听 `127.0.0.1`（本机免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` 或 CSRF 校验）；非回环监听强制通过 `--token-file`（默认 `~/.fuga/serve.token`，权限 `0600` 且非符号链接）或 `FUGA_SERVE_TOKEN` 鉴权，缺失则退出码 `2`。配置 `remote.console_base_url` 且 `remote.handoff_ticket_enabled`（默认 `true`）启用时，`GET /auth/handoff?t=<ticket>` 校验并单次消费 5 分钟有效 HMAC-SHA256 票据，在保持 `SameSite=Strict` `HttpOnly` Cookie 不降级的前提下完成同源跳转（强制 `Cache-Control: no-store`、`Referrer-Policy: no-referrer`，票据绝不写日志）。IM 入站事件按渠道强制校验 `remote.channels[].allowlist.users` 白名单（未配置则 Fail-Closed 拒绝全部指令）与 `<channel_id>:<event_id>` 持久化去重；`serve-state.json` 使用 `version: 2`（含 `task_routes` 与 `action_tokens`）。所有远程与渠道配置（含 `allowed_repos`、`discussion`、`channels`、`"env:VAR"` 密钥引用）仅限全局 `~/.fuga/config.json`，严禁项目级 `.fuga.json` 覆盖。`internal/engine` 不得反向依赖 `internal/serve`，engine、serve、mobile 与 channel 层均严禁读取 `os.Stdin` 或调用 `os.Exit`。
- **商业级卡片、实时脉搏与 UX 契约：** 阶段通知采用「单任务主进度卡原地刷新 + 阻塞/失败/确认/终态发新卡强提醒」模式；托管 `RUNNING` 任务由 Watcher 按 20 秒节流采集脱敏 `ActivityPulse` 原地刷新主卡（不支持原地刷新的渠道自动静默跳过）；任务列表提供「全部 / 待决策 / 运行中 / 已结束」筛选；快速建单默认展示 3 个核心字段并可按需展开高级选项；点击 `transition_seq` 落后的陈旧卡片拒绝过期写操作并原地自愈刷新为最新状态；忽略最后一条阻塞项后自动衔接「恢复任务」主操作。飞书适配器渲染 Card JSON 2.0（`schema: "2.0"`），双轴独立展示 `task_status` 与 `quality_status`，`WAITING_USER` 纯决策态使用紫色，`ACCEPTED_WITH_RISKS` 使用橙色并显式列出忽略项；工程验证事件遵循 [ADR-007](../decisions/007-feishu-verification-conclusion-only.md) 仅展示固定中文结论，完整 Diff、设计文档与验证日志由移动优先 Web 控制台的 `/api/tasks/{id}/{diff,design,test-log}` 提供。
- **多渠道隔离的需求与设计讨论（ADR-008 / ADR-009）：** 按 `Channel + Platform + App + Tenant + User + Chat` 隔离需求讨论与设计对话，`RouteHash` 包含 `ChannelID`；单仓库授权单聊首条普通需求直接开启讨论，讨论与正式研发预算分别计量；仅持有人确认最新版本后沿用同一任务号移交研发引擎；设计问答不写入待提交意见，仅核对后明确提交才追加 `decision.md` 并恢复执行。

来源见[工作流规则](workflow-orchestration.md#来源与未知项)与 [ADR-009](../decisions/009-mobile-channel-abstraction-and-ux.md)。
