---
status: active
paths:
  - "cmd/fuga/serve.go"
  - "internal/config/**"
  - "internal/serve/**"
verified_at: d424689a7ee3803a641cfd24f1b70cbb07a7019b
tags:
  - remote-control
summary: "独立移动端 PWA 工作台（Tailscale 直连）、6 位一次性配对码、Web 需求工作台与设计副驾驶、静默无状态 IM 门铃与持久化去重"
---

# Fuga 远程控制、移动端 PWA 工作台与无状态 IM 门铃

## 边界与异常

- **移动端 PWA 主工作台与无状态 IM 门铃边界（ADR-004 / ADR-009 / ADR-010）：** `fuga serve` 以独立移动端 PWA 工作台（`internal/serve/web/`，`go:embed` 零前端构建链 + `/manifest.webmanifest`）作为唯一重度移动交互阵地，完整承载收件箱分诊（`/`）、双模式需求工作台（`/new`：自然语言需求梳理 + 10 秒极速建单）、实时全局 SSE 水合（`/api/events/stream`）、设计稿安全 Markdown 阅读与设计副驾驶（`/api/tasks/{id}/design-copilot`）、评审阻塞内联代码 Diff 与前向修复指引（`POST /api/tasks/{id}/steer`）、测试失败一键排障及本地 Git 交付预检。IM 渠道经 `internal/serve/mobile` 统一编排为**无状态随身门铃**（各平台边缘适配器置于 `internal/serve/channel/<platform>`，本期落地 `channel/feishu`）：`RUNNING` 自动执行期间 IM 完全静默零打扰，仅在 `WAITING_USER`、`FAILED`、`COMPLETED` 及本地提交节点推送通知卡；IM 单聊入站文字或菜单统一返回带免密直达链接的「工作台传送门卡」，卡片回调仅支持零输入的确定性快捷拍板（`approve_design`、`commit_merge`、`cancel`、`refresh`）与陈旧卡片自愈刷新。遵循 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md) 克制引入依赖且严禁向任意 `internal/*` 导出接口泄漏第三方类型。所有远程写操作必须复用 `internal/engine` 及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫（锁冲突映射 HTTP `409` 且 Fail-Closed），**全链路严禁 `git push`**（见 [ADR-006](../decisions/006-local-merge-commit-and-progress-cards.md)）。
- **鉴权、6 位配对码、白名单与短效跳转票据：** 默认仅监听 `127.0.0.1`（本机免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` 或 CSRF 校验）；非回环监听默认缺失令牌仍以退出码 `2` 拒绝启动（`R-AC-01`），支持显式传 `--init-token` 首次自动创建 `0600` 令牌文件。非回环登录支持完整服务令牌或 `PairingManager` 签发的 **6 位一次性数字配对码**（5 分钟有效、连续 5 次输错立即销毁），验证通过后签发 30 天 `SameSite=Strict` `HttpOnly` 会话 Cookie；仅公开静态样式与 PWA 图标/清单（`/static/app.css`、`/static/icon.svg`、`/manifest.webmanifest`）允许未登录 `GET` 读取以保障登录页与桌面图标正常渲染。`GET /auth/handoff?t=<ticket>` 单次消费 5 分钟有效 HMAC-SHA256 票据（支持跳转任务详情或根路径 `/`），强制 `Cache-Control: no-store`、`Referrer-Policy: no-referrer`，票据绝不写日志。IM 入站事件按渠道强制校验 `remote.channels[].allowlist.users` 白名单（未配置则 Fail-Closed 拒绝全部指令）与 `<channel_id>:<event_id>` 持久化去重。所有远程配置仅限全局 `~/.fuga/config.json`，严禁项目级 `.fuga.json` 覆盖；`internal/engine` 不得反向依赖 `internal/serve`，二者及 `mobile`/`channel` 层均严禁读取 `os.Stdin` 或调用 `os.Exit`。
- **双轴状态语义与验证结论铁律：** PWA 工作台与飞书 Card JSON 2.0（`schema: "2.0"`）均严格双轴独立展示 `task_status` 与 `quality_status`：`WAITING_USER` 纯决策态使用紫色，`ACCEPTED_WITH_RISKS` 使用橙色（绝不使用成功绿）并显式列出忽略项；飞书工程验证事件严格遵循 [ADR-007](../decisions/007-feishu-verification-conclusion-only.md) 仅展示固定中文结论，绝不拼接原始 `Summary` 或测试输出，完整 Diff、设计文档与验证日志由 PWA 工作台受限只读接口 `/api/tasks/{id}/{diff,design,test-log}` 提供。
- **Web 原生需求工作台与设计副驾驶（ADR-010）：** `DiscussionService` 以私有目录 `0700` + `0600` 原子快照与 `TaskLock` 独占锁持久化需求草稿与设计副驾驶会话，独立计量讨论调用额度并登记子进程 `Attempt/Boot/PGID` 以支持崩溃恢复；新建草稿自动通过 `gitops.DetectDefaultTestCmd` 探测仓库默认测试命令，确认最新版本后沿 `RESERVED → INIT_INTENT → INITIALIZED` 原子移交研发引擎并沿用稳定任务号 `disc-<id>`；设计副驾驶问答结构化提取 `suggested_note` 供用户暂存核对，仅用户明确点击提交才写入 `decision.md` 并触发重新设计。

来源见[工作流规则](workflow-orchestration.md#来源与未知项)、[ADR-009](../decisions/009-mobile-channel-abstraction-and-ux.md) 与 [ADR-010](../decisions/010-pwa-primary-workbench-and-stateless-im-doorbell.md)。
