---
status: active
paths:
  - "cmd/fuga/**"
  - "internal/engine/**"
  - "internal/prompt/**"
  - "internal/report/**"
  - "internal/serve/**"
verified_at: d424689a7ee3803a641cfd24f1b70cbb07a7019b
tags:
  - workflow-orchestration
summary: "顺序阶段编排、Bug/功能模板、双评审有界修订、人工暂停、交付导出与 CLI 退出码"
---

# 能力规则 — workflow-orchestration

## 适用范围与状态流转

覆盖 `fuga` 的顺序阶段工作流：`init` 冻结任务输入并建立独立副本，`run` 按 Bug 或功能/架构模板推进 `design → design-review → dev → review → test`（Bug 模板跳过设计两阶段），`resume` 从首个未完成或已失效阶段继续，`export` 生成 `delivery.md` 与 `candidate.patch`。

任务生命周期 `task_status` 与质量状态 `quality_status` 严格分离：`RUNNING / WAITING_USER / COMPLETED / FAILED` 只描述执行进度；`PENDING / PASSED / ACCEPTED_WITH_RISKS / FAILED` 只由绑定当前快照的结构化证据判定。CLI 退出码固定为 `0` 正常完成或质量通过、`1` 质量未通过/阻塞暂停/校验失败、`2` 参数或配置错误/安全拦截。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `bug-review-open` | `template=bug`, `gate=review_open` | 仅当有效 `findings.json` 仍有 OPEN 的 `CRITICAL/HIGH`，且 `code_revision_count < max_revisions` 时自动定向修复；修复后创建新 checkpoint 并重新评审。`max_revisions` 只接受 `0/1/2`，默认 `2`。 | `docs/PRD.md` FR-07、`docs/TECH_DESIGN.md` §5.2 |
| `bug-review-clear` | `template=bug`, `gate=review_clear` | 在冻结 checkpoint 上执行工程验证，验证前后核对工作区一致性；通过后重建并比对 `candidate.patch` 的 Tree SHA，再生成 `delivery.md`。只有当前评审、非零真实用例验证与补丁重建证据齐全才可 `PASSED`。 | `docs/PRD.md` FR-09/FR-11、`docs/TECH_DESIGN.md` §4.3 |
| `bug-revision-exhausted` | `template=bug`, `gate=revision_exhausted` | 达到 `max_revisions` 后仍有 OPEN 的 `CRITICAL/HIGH` 时立即暂停为 `WAITING_USER`，绝不执行第 3 轮自动修订；`status`、人工 `ignore` 与 `export` 仍可用。 | `docs/PRD.md` FR-07/FR-10、`AGENTS.md` 安全底线 |
| `bug-budget-exhausted` | `template=bug`, `gate=budget_exhausted` | `agent_calls_used == max_agent_calls`，或累计已知用量达到配置的 `max_task_tokens`/`max_task_cost_usd` 时，不再启动任何模型探测、生成、评审或重试，暂停为 `WAITING_USER` 并记录 `budget_exhausted`；本地 Git、验证命令、状态查看与导出不占模型额度。 | `docs/TECH_DESIGN.md` §5.2 |
| `feature-review-open` | `template=feature`, `gate=review_open` | 先完成 `design.md` 与绑定 `design_hash` 的异构设计评审；设计评审仍有阻塞时按 `design_revision_count < max_revisions` 定向修订。进入代码阶段后，代码评审阻塞按 `bug-review-open` 相同规则处理。 | `docs/PRD.md` FR-02/FR-07、`docs/TECH_DESIGN.md` §5.2 |
| `feature-review-clear` | `template=feature`, `gate=review_clear` | 设计评审无阻塞后默认自动进入 `dev`（支持可选 `--pause-after-design` 暂停等待人工审阅）；人工修改 `decision.md` 或 `design.md` 后通过 `fuga resume` 触发复审。代码阶段完成后与 Bug 模板相同：同快照验证、补丁 Tree SHA 校验与交付。 | `docs/PRD.md` 第 3 节、`docs/TECH_DESIGN.md` §4、[Q-002](../questions/Q-002.md) |
| `feature-revision-exhausted` | `template=feature`, `gate=revision_exhausted` | 设计与代码分别计数并分别受 `max_revisions` 约束；任一阶段耗尽仍阻塞即 `WAITING_USER`，不得用另一阶段的剩余额度越过上限。 | `docs/PRD.md` FR-07、AC-08 |
| `feature-budget-exhausted` | `template=feature`, `gate=budget_exhausted` | 设计与代码阶段共享同一持久化调用预算；预算耗尽后保留当前候选、报告与事件流，等待人工决策或重新初始化任务，不擅自续借额度。 | `docs/TECH_DESIGN.md` §5.2 |

## 边界与异常

- **初始化与任务运维：** `--goal` 和 `--goal-file` 二选一。初始化时登记 `--decision-file` 哈希并持久化 `--env`，任务变量只传给钩子且不能覆盖保留键。`list` 和 `prune` 支持显式 `--runs-root`。
- **状态与证据诚实：** 缺少当前快照评审、验证或补丁重建证据时保持 `PENDING`；已有失败验证或重建失败证据时优先记 `FAILED`。未知用量或费用记 `null`/`unknown`，绝不填 `0`。
- **人工处置不可自关：** 报告绑定阶段、目标哈希、`attempt_id` 与 Finding ID；新报告的同号 Finding 初始为 OPEN，旧处置不能关闭新问题。重复相同决定幂等，过期或歧义引用拒绝。
- **强制导出失败候选**。`export --force` 生成经过 Tree SHA 校验的补丁与交付报告，保留现有 `task_status`、`quality_status=FAILED` 和原始验证失败记录（见 [Q-005](../questions/Q-005.md)）。
- **并发入口：** `run`、`resume`、`ignore`、`export` 均须获取 `<task-dir>/task.lock` 的非阻塞 `flock(LOCK_EX|LOCK_NB)` 本地独占写锁（任务存在期间保留锁文件，获锁后写入 `pid`/`command`/`started_at`/`boot_id` 仅作冲突诊断）；`status` 无锁只读原子 `state.json`。遇 `EWOULDBLOCK`/`EAGAIN` 或其他 `flock` 错误时 Fail-Closed，严禁修改 `state.json` 或 `events.jsonl`，输出提示并返回退出码 `2`（见 [Q-001](../questions/Q-001.md) 与 `docs/TECH_DESIGN.md` §3.2）。
- **退出码优先级：** 参数、配置或安全拦截返回 `2`，优先于质量失败或阻塞暂停的 `1`。
- **设计评审通过后的流转边界：** 启用设计阶段且有效 `design-review.json` 无 OPEN 阻塞项时，`fuga run` 默认自动继续进入 `dev`；仅当显式启用 `--pause-after-design` 时暂停 `WAITING_USER` 等待人工确认（见 [Q-002](../questions/Q-002.md)）。
- **内置 `go test` 非零用例判定边界：** `go test -json` 与 `go test -v` 按具名通过记录累计精确非零数；普通 `go test ./...`（无 `-v`/`-json`）在排除 `[no test files]`、`[no tests to run]` 与 `testing: warning: no tests to run` 后出现至少一个通过包行时，记 `ExecutedConfirmed=true`、`ExecutedCount=null`；若需严格识别全 `t.Skip`，应使用 `-v`/`-json` 或配置 `test_evidence_regex`（见 [Q-003](../questions/Q-003.md)）。
- **收敛型复审与设计评审粒度：** 修订递增版本并清空活跃 `evidence` 后，设计/代码复审仍从 `stage_history` 读取最近一轮 `NEEDS_FIX` 报告并向独立评审器注入未闭环阻塞项详情（保持盲审独立性，不传作者对话历史），要求优先核验旧阻塞项是否闭环；设计评审按架构与契约粒度定义严重度，避免把实现细节拔高为阻塞项，上一轮 `OPEN MEDIUM` 作为非阻塞建议透传至设计修订或初次 `dev` 阶段。
- **代码级人工介入前向修复（`Engine.SteerTask`，ADR-010）：** 代码评审触达 `max_revisions` 暂停或工程验证失败暂停时，人工可通过受控 `SteerTask` 将修复指引（及可选测试失败日志尾部）原子写入 `<task-dir>/guidance.md`（不污染 `decision.md`、不推翻已确认的 `design.md`）；当显式授权 `GrantRevision: true` 时，按单轮修复闭环所需最小幅度受控递增修订上限与调用预算并记录 `human_steered` 审计事件，随后从 `dev` 阶段恢复执行。
- 远程入口的鉴权、异步执行和移动端工作台规则见[远程控制](remote-control.md)。

## 跨能力约束

- 阶段跃迁依赖 `task-state-recovery` 的哈希失效与最早阶段计算。
- 验证与补丁交付依赖 `workspace-integrity` 的 checkpoint 与 Tree SHA 重建。
- 模型调用与预算依赖 `provider-governance` 的身份准入与进程组生命周期。
- 阻塞判定依赖 `report-validation` 的有效报告与 Finding 处置结果。

## 来源与未知项

- **权威来源（`written`）：** [docs/PRD.md](../../docs/PRD.md)、[docs/TECH_DESIGN.md](../../docs/TECH_DESIGN.md)、[AGENTS.md](../../AGENTS.md)、[ADR-002](../decisions/002-edge-dependencies.md)、[Q-001](../questions/Q-001.md)、[Q-002](../questions/Q-002.md)、[Q-003](../questions/Q-003.md)、[Q-005](../questions/Q-005.md)、[Q-006](../questions/Q-006.md)、[Q-007](../questions/Q-007.md)、[Q-008](../questions/Q-008.md)、[Q-009](../questions/Q-009.md)（均已确认并回写）。
- **待确认项：** 无。

原规则维护者 guanz42。v2 核对日期 2026-12-06。
