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

- **远程控制形态边界（v0.2–v0.4）：** `fuga serve` 提供本机只读控制台 + 飞书通知，并经 Web HTTP 与飞书自建应用 WebSocket 长连接开放受控遥控操作（含飞书菜单建单、选择任务、查看仓库与帮助，以及任务卡片只读查看和受控写操作）。所有远程写操作必须复用 `internal/engine` 对应方法及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫（锁冲突映射 HTTP `409` 且 Fail-Closed），严禁绕过状态机、修订上限、调用预算与异构准入；远程 `create`/`resume` 须按目标仓库路径动态构造 `Engine` 并在进程内异步执行（HTTP 返回 `202 Accepted`），`fuga serve` 退出时须取消并等待子进程组确认退出；`cancel` 仅允许中止当前 `serve` 进程托管的活跃任务；`commit` 仅限已通过质量门禁且补丁 Tree SHA 校验通过的任务在原仓本地合并提交或创建新本地分支，**全链路严禁 `git push`**（见 [ADR-006](../decisions/006-local-merge-commit-and-progress-cards.md)）；远程 `ignore` 须支持 `finding_id`、`--reason` 与消歧用 `--report <attempt-id>`。出站通知单次调用与飞书 SDK HTTP 客户端均须配置有界超时（防止卡死 Watcher 与 SSE），边缘层飞书 SDK 为 `oapi-sdk-go/v3@v3.14.0`。默认仅监听 `127.0.0.1`（本机免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` 或 CSRF 校验）；非回环监听强制通过 `--token-file`（默认 `~/.fuga/serve.token`，权限 `0600` 且非符号链接）或 `FUGA_SERVE_TOKEN` 鉴权，不提供命令行明文 `--token`，缺失则拒绝启动（退出码 `2`）。飞书入站指令与卡片回调强制校验 `allowed_open_ids` 白名单（未配置则 Fail-Closed 拒绝全部指令）与 `event_id` 持久化去重；飞书凭据与远程配置（含 `allowed_repos`）仅限全局 `~/.fuga/` 或环境变量，严禁项目级 `.fuga.json` 覆盖。核心业务包与 `internal/serve` 维持 Go 标准库零第三方依赖，仅适配层（如 `internal/serve/feishu`、`internal/provider`）可按 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md) 克制引入必要依赖且严禁向公开接口泄漏第三方类型；`internal/engine` 不得反向依赖 `internal/serve`，engine 与 serve 层均不读 `os.Stdin`、不 `os.Exit`（见 [Q-006](../questions/Q-006.md)、[Q-007](../questions/Q-007.md)、[Q-008](../questions/Q-008.md) 与 `docs/TECH_DESIGN.md` §7–§8）。

- **飞书交互卡片与阶段通知边界（v0.3–v0.4）：** 阶段通知采用「单任务主进度卡原地 `Patch` 刷新 + 阻塞/失败/确认/终态发新卡强提醒」模式：`models_admitted`/`resume_started`/`stage_started`/`stage_completed`/`stage_needs_fix`/`finding_ignored` 原地更新主卡（呈现任务标题、适用阶段进度与执行 Agent/模型、耗时与预算，托管 `RUNNING` 态提供带二次确认的「中止任务」按钮）；所有失败、阻断、等待确认、取消与完成事件必须发新告警卡（过滤 `task_initialized`，同批折叠紧邻终态的冗余 `stage_completed`）且保留中文诊断与 `Summary` 原文；飞书建单任务通知优先回推发起会话，回退全局 `notify_chat_id`。飞书默认注册菜单推送与卡片回调。飞书通道默认额外接收授权单聊文字，可在全局关闭讨论。无参数操作通过 `new`、`list`、`repos`、`help` 菜单触发，有参数操作绑定所选任务并通过卡片完成。单聊文本与群聊 @ 都不触发指令。卡片交互支持 `new` 表单建单（`repo_alias`/`mode`/`title`/`goal`/`base_ref`/`test_cmd`/`target_files`）、阻塞卡内嵌 `fuga_ignore_form`、`Resume`、`Cancel`、`Export`（未通过或未完成候选的 `Export --force` 附原生 `confirm` 弹窗）以及完成通过卡的「本地合并提交」/「新建本地分支」（均附原生 `confirm` 弹窗、严禁 `git push`）。按钮与阻塞表单载荷绑定发卡时的 `task_id` 与 `transition_seq`，点击陈旧卡片直接拒绝并弹 `Toast` 提示过期同时移除控件；慢操作（`create_task`/`export`/`commit_local`）均采用短同步窗口 + 异步 `Patch` / 文本降级回刷以防触碰飞书 3 秒回调超时（见 [Q-009](../questions/Q-009.md)、[ADR-006](../decisions/006-local-merge-commit-and-progress-cards.md)、`docs/PRD.md` §4.3 与 `docs/TECH_DESIGN.md` §8）。

- **任务查看**：飞书任务列表展示任务标题、状态、当前阶段和质量结论。详情卡展示工程验证结论、待处置阻塞项，并仅提供当前设计稿预览。通知卡和详情按同一规则展示主要动作，强制导出、恢复设置和自定义提交放入「更多操作」。提交回执例外按 ADR-006 执行。旧 Diff、验证日志和交付报告预览按钮通过鉴权后仅返停用提示。详细证据仍通过控制台及本机任务产物查阅。工程验证事件在主进度卡回刷与告警卡遵循 [ADR-007](../decisions/007-feishu-verification-conclusion-only.md)，仅展示固定中文诊断，不读取或回退到原始 `Summary`；非验证事件继续按 ADR-006 展示截断摘要（见 [Q-010](../questions/Q-010.md)）。

- **任务第一阶段的需求讨论（ADR-008）：** 按应用、租户、用户和单聊隔离讨论。没有活动讨论时，单仓库的首条普通需求可直接开启讨论。多仓库或已知控制短语只给限频入口且不保存正文。入站认领与领域变更同次落盘。将固定提交的授权资料提供给全局配置选定的受限 Agent，讨论与正式研发预算分别计量。开启即进入任务列表，查看记录不会切换活动讨论。只有持有人确认最新版本后才沿用同一任务号预留研发执行。先登记原会话，再交给现有引擎。建单结果不明时禁止重新建单或自动启动。正文默认 7 天无活动后清理，进程或建单等待核对时保留现场。见 [ADR-008](../decisions/008-feishu-requirement-discussion.md) 和 [Q-011](../questions/Q-011.md)。

- **设计意见单聊**：由等待确认设计的任务显式开启，绑定持有人、单聊、任务、卡片、状态序号和设计版本。与需求输入互斥。受限 Agent 仅回答明确提问，问答独立计量且不得写入待提交意见。可用单聊请求核对卡。意见有变动时旧核对失效。仅原卡明确确认提交后，才可持任务锁复核当前设计和决策文件哈希并追加决策，随后按已有恢复规则重跑。

来源见[工作流规则](workflow-orchestration.md#来源与未知项)。
