---
status: active
paths:
  - "internal/gitops/**"
  - "internal/engine/delivery.go"
  - "internal/engine/workflow.go"
  - "internal/serve/**"
  - "cmd/fuga/**"
  - "docs/PRD.md"
  - "docs/TECH_DESIGN.md"
  - "docs/USER_GUIDE.md"
tags:
  - architecture
  - remote-control
  - delivery
summary: 任务完成经人工二次确认支持在原仓本地合并提交（严禁 git push）与单任务主进度卡原地刷新
---

# ADR-006：原仓本地合并提交（严禁 `git push`）与单任务主进度卡原地刷新

## 背景

Fuga 在 ADR-005 采用 detached `git worktree` 隔离任务工作区，交付止步于 `~/.fuga/runs/<task-id>/candidate.patch`。实际移动端连续迭代使用中存在两项痛点：

1. **连续任务迭代中断**：仅导出 `candidate.patch` 时，原仓库本地分支 `HEAD` 不会前进，用户在移动端完成任务 1 后无法直接发起基于任务 1 成果的任务 2。
2. **阶段通知存在漏报与噪音**：引擎切入 `RUNNING` 未写事件且多个失败事件未入告警白名单，导致首次探测失败或 `resume` 后再失败静默漏报；同时卡片缺任务标题、阶段执行 Agent/模型与 `Summary` 详情，建单初态还会误发橙色阻塞卡。

## 决定

1. **受控本地合并提交（全链路严禁 `git push`）**：
   - 保持“全链路零 `git push`”与 Agent 子进程 `WithGitPushDisabledEnv` 物理禁推红线不动摇。
   - 仅当任务 `TaskStatus == COMPLETED && QualityStatus ∈ {PASSED, ACCEPTED_WITH_RISKS}` 且当前 `checkpoint_tree` 的补丁已通过 Tree SHA 校验后，允许人类经 CLI（`fuga commit`）、HTTP（`POST /api/tasks/{id}/commit`）或飞书带原生 `confirm` 二次确认的按钮执行：
     - **默认模式（`local_commit`）**：获取任务锁与原仓交付锁，校验原仓处于具名本地分支（拒绝 detached HEAD）、无已跟踪/暂存区未提交改动、`git apply --check --index` 零冲突预检通过后应用补丁并本地 `git commit`（`HEAD == base_sha` 时额外核验 `git write-tree == checkpoint_tree`）；任一步骤失败回滚至原状。提交后原仓 `HEAD` 前进，后续新建任务默认从 `HEAD` 启动即可连续迭代。
     - **兜底模式（`local_branch`）**：当原仓有未提交改动或存在冲突时，可通过 Git plumbing（`git commit-tree` + CAS `git update-ref`）零工作区触碰创建全新本地分支（默认 `fuga/<task-id>`，拒绝保护分支与已存在分支）。
2. **单任务主进度卡原地刷新 + 关键节点新卡强提醒**：
   - 引擎对 5 个主工作流阶段在持久化 `LAUNCHING` 时同步发射 `stage_started`，`Resume` 提交 `resume_started` 前置 `TaskStatus = RUNNING`，取消运行中任务发射 `task_cancelled`。
   - 常规进度事件（`models_admitted`、`resume_started`、`stage_started`、`stage_completed`、`stage_needs_fix`、`finding_ignored`）通过飞书 `Im.Message.Patch` 原地刷新该任务的主进度卡（`ServeState.TaskProgressCards`）；全部阻塞、失败、等待确认、取消与完成事件新发强提醒告警卡并同步刷新主卡；过滤 `task_initialized` 并折叠同批冗余终态前事件。
   - `local_committed` 和 `branch_committed` 默认单独提醒。飞书按钮已有同任务、同接收目标、同事件序号与提交 SHA 的成功回执时，只刷新主卡。没有回执、回执失败或进程中断时保留独立提醒。此例外不影响任务完成、阻塞与失败提醒。
   - 飞书建单登记发起会话（`ServeState.TaskNotifyChats`），任务通知优先回推发起会话，回退全局 `notify_chat_id`。
3. **任务标题与执行 Agent/模型透明化**：
   - `TaskState` 持久化 `title`（留空自动取 `goal` 首行派生），在飞书、CLI、Web 与默认本地提交说明中统一透出。
   - 飞书进度卡与告警卡补充当前阶段执行角色/后端/模型（来自 `StageHistory` 与冻结 `Models` 绑定）、阶段耗时、修订/预算用量与截断后的 `Summary` 原文。
