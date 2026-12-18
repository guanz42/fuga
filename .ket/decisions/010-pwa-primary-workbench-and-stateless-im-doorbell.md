---
status: active
paths:
  - "cmd/fuga/serve.go"
  - "internal/serve/**"
  - "internal/engine/**"
  - "internal/state/**"
  - "internal/gitops/**"
  - "internal/prompt/**"
  - "docs/PRD.md"
  - "docs/TECH_DESIGN.md"
  - "docs/USER_GUIDE.md"
  - "README.md"
summary: "以独立移动端 PWA 工作台（Tailscale 直连）为主阵地，将 IM 降维为静默无状态门铃，并引入 guidance.md 代码级前向修复闭环"
---
# ADR-010：独立移动端 PWA 工作台主阵地、无状态 IM 门铃与代码级前向修复闭环

## 背景

在 [ADR-008](008-feishu-requirement-discussion.md) 与 [ADR-009](009-mobile-channel-abstraction-and-ux.md) 落地后，移动端核心交互仍以飞书等 IM 聊天流作为主承载面。工程研发闭环属于典型的「长文档审阅 + 逐行 Diff 比对 + 多阶段状态决策」场景，IM 的线性消息流与卡片表单限制导致：长设计稿被拆成多页截断纯文本、设计问答要求记忆口令前缀（`问：` / `意见：` / `核对意见`）、代码评审阻塞与 Diff 跨端割裂、测试失败后无法一键附带日志打回开发修复、以及 IM 端维护复杂的会话草稿状态机与短句柄令牌表。

## 决定

1. **主次交互界面反转（Mobile PWA 主工作台 + Tailscale 直连）**：
   - 将 `fuga serve` 内置 Web 控制台升级为可安装至手机主屏幕的**独立移动端 PWA 工作台**（零前端构建链，`go:embed` 原生 HTML/CSS/JS + `/manifest.webmanifest` + 品牌矢量图标）。
   - 非回环监听保持默认缺失令牌退出码 `2` 的安全门禁（`R-AC-01`），新增显式 `--init-token` 首次自动创建 `0600` 令牌文件，并在启动时自动探测本机 Tailscale IPv4（`100.64.0.0/10` 优先）打印 5 分钟免密直达链接与 **6 位一次性数字配对码**（5 分钟有效、输错 5 次立即销毁，登录成功后签发 30 天 `HttpOnly; SameSite=Strict` 会话 Cookie），彻底消除手机端复制长 Token 的门槛。
   - PWA 工作台承接 100% 重度研发交互：按行动优先级分组的收件箱（`/`）、双模式需求工作台（`/new`：对话梳理需求 + 10 秒极速直启，基于 `gitops.DetectDefaultTestCmd` 自动探测默认验证命令）、内置零 XSS 安全 Markdown 与目录渲染、持久化设计副驾驶（`/api/tasks/{id}/design-copilot`，结构化提取 `suggested_note` 至待改清单）、评审阻塞内联 12 行代码 Diff 上下文、测试失败日志尾部直览与一键交回修复、基于 `gitops.InspectDeliveryTarget` 的本地合入预检，以及全局 `/api/events/stream` 实时脉冲与状态水合。
2. **IM 彻底降维为无状态随身门铃（取代 ADR-008 的 IM 会话模型）**：
   - 果断移除 IM 侧需求讨论会话机、口令式设计问答、多页分页卡片、内嵌建单/忽略表单、能力降级微向导（`CapabilityAdapter`）与状态短句柄存储（`ActionCodec`）。
   - **运行期零打扰**：任务处于 `RUNNING` 自动推进期间（`stage_started` / `stage_completed` / `stage_needs_fix` / `ActivityPulse`），IM 保持完全静默；仅在需要人类介入的卡点（`WAITING_USER`）、异常中断（`FAILED`）和完成/交付节点（`COMPLETED`、`local_committed`、`branch_committed`）推送一屏式通知卡。
   - **入站极简化**：在飞书单聊发送任意消息或点击任意机器人菜单，统一返回附带 5 分钟单次 HMAC 免密直达链接的「工作台传送门卡」；通知卡回调仅保留零输入的确定性快捷拍板（`approve_design`、`commit_merge`、`cancel`、`refresh`）与陈旧卡片原地自愈刷新。工程验证通知继续严守 [ADR-007](007-feishu-verification-conclusion-only.md)（仅展示固定中文结论）。
3. **代码级前向修复闭环（`guidance.md` 与 `Engine.SteerTask`）**：
   - 新增 `<task-dir>/guidance.md`（独立记录 `state.Hashes.GuidanceMD`），与代表架构设计决策的 `decision.md` 解耦：`guidance.md` 变更仅使 `dev` 及其下游阶段失效，**完整保留已确认通过的 `design.md` 与 `design-review.json`**。
   - 新增受控引擎方法 `Engine.SteerTask`（暴露为 `POST /api/tasks/{id}/steer`）：持 `task.lock` 并核验 `process_state=IDLE` 后，将人工修复指引、当前未关闭阻塞项及（可选）验证失败日志尾部原子写入 `guidance.md`；当人工显式授权（`GrantRevision: true`）且修订或调用预算触顶时，按单轮闭环所需最小额度受控递增（`MaxRevisions + 1`、确保剩余调用足够 `dev + review`），递增 `Version` 并写入 `human_steered` 审计事件后从 `dev` 阶段恢复执行。

## 生效

用户于 2026-12-16 确认上述全部决策（采用 Tailscale 直连独立移动端 PWA 工作台、彻底砍掉 IM 侧复杂会话与表单、IM 在 `RUNNING` 期间完全静默仅卡点响铃、引入保留已确认设计稿的 `guidance.md` 代码级前向修复闭环）。本决定正式取代 [ADR-008](008-feishu-requirement-discussion.md)，并演进 [ADR-006](006-local-merge-commit-and-progress-cards.md) 与 [ADR-009](009-mobile-channel-abstraction-and-ux.md) 中的 IM 进度卡与表单交互部分。
