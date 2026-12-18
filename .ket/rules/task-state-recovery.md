---
status: active
paths:
  - "internal/engine/**"
  - "internal/state/**"
  - "internal/serve/**"
  - "cmd/fuga/tasks.go"
verified_at: d424689a7ee3803a641cfd24f1b70cbb07a7019b
tags:
  - task-state-recovery
summary: "任务生命周期与质量状态、原子状态持久化、events.jsonl、哈希失效与安全恢复"
---

# 能力规则 — task-state-recovery

## 适用范围与状态流转

覆盖任务状态权威源 `state.json`、追加式审计流 `events.jsonl`、输入与产物哈希、阶段完成判定，以及 `fuga resume` 的最早必要阶段计算。

`state.json` 经 `.tmp → fsync → os.Rename` 原子替换，是恢复与状态判定的唯一权威源；`events.jsonl` 仅用于通知与审计。每次跃迁先原子提交 `state.json`，再追加事件；若两者之间崩溃，下次恢复以 `state.json` 为准并补写 `state_reconciled` 事件。

`task.md` 拆为两个独立哈希：`task_spec`（剔除 `## Verification Command` 区块后的目标/不做事项/验收清单）与 `test_cmd`（验证命令）。`decision.md`、`design.md`、`guidance.md` 与工作区脏状态分别参与失效判定。恢复起点始终取“首个尚未完成的必要阶段”与“输入变化使之失效的最早阶段”两者中的较早者。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `idle-none` | `process_state=idle`, `change_set=none` | 确认原进程组已退出且无输入变化后，从首个尚未有效完成的必要阶段继续；Bug 模板必要阶段为 `dev/review/test`，功能模板为 `design/design-review/dev/review/test`。全部完成时只补做当前候选尚未完成的补丁重建与导出。 | `docs/TECH_DESIGN.md` §5.3 |
| `idle-task-spec` | `process_state=idle`, `change_set=task_spec` | `task_spec` 或 `decision.md` 变化使设计与实现失效：启用设计时回到 `design`，未启用时回到 `dev`；不得越过尚未完成的更早阶段。 | `docs/TECH_DESIGN.md` §5.3、AC-10 |
| `idle-guidance` | `process_state=idle`, `change_set=guidance` | `guidance.md`（代码级人工修复指引）变化仅使 `dev` 及其下游阶段失效，保留已确认的 `design.md` 与 `design-review.json`（若设计阶段尚未完成则仍取更早未完成阶段）。 | [ADR-010](../decisions/010-pwa-primary-workbench-and-stateless-im-doorbell.md) |
| `idle-test-cmd` | `process_state=idle`, `change_set=test_cmd` | 仅 `test_cmd` 或测试证据规则变化时从 `test` 重跑；保留已有评审与补丁证据，但必须使旧测试结果失效。 | `docs/TECH_DESIGN.md` §5.3、AC-10 |
| `idle-code-dirty` | `process_state=idle`, `change_set=code_dirty` | 人工手改代码后，恢复起点至少回到 `review`：先为当前工作区创建新 checkpoint，再要求新评审覆盖该快照；拒绝直接跳到 `test`。 | `docs/TECH_DESIGN.md` §5.3、AC-10 |
| `running-any-change` | `process_state=running`, `change_set=*` | 原执行子进程组仍存活（含父进程已退但同组子进程存活）时拒绝 `resume`，退出 `2` 并保留任务与日志；不向身份未经确认的历史 PGID 发送终止信号。 | `docs/TECH_DESIGN.md` §3.2、AC-09 |
| `launching-unknown-any-change` | `process_state=launching_or_unknown`, `change_set=*` | `LAUNCHING` 或 `UNKNOWN` 状态一律阻断恢复并退出 `2`。仅已确认系统重新启动可证明旧组已退；对缺少启动标识的历史未知状态，保留现场供人工核实，不得靠重试或编辑计数解除。 | `docs/TECH_DESIGN.md` §3.2、AC-09 |

## 边界与异常

- **事件补齐与去重：** 每次跃迁分配单调递增的 `transition_seq`；恢复时先补齐缺失事件，重复恢复按序号去重，不得产生重复轨迹。
- **质量状态纯函数：** `ComputeQualityStatus` 只读取绑定当前快照的结构化证据。已有失败验证或重建失败优先 `FAILED`；证据不全为 `PENDING`；有忽略阻塞项为 `ACCEPTED_WITH_RISKS`；全部满足才 `PASSED`。
- **哈希拆分：** 验证命令变化不得使评审证据失效，目标或验收变化不得只重跑测试；两类变化同时发生时取更早阶段。
- **活跃设计稿单一路径：** `state.json` 通过 `active_design_path` 记录当前生效设计稿的唯一相对路径（如 `v2/design.md`），不额外维护根目录副本；`resume` 哈希比对与 `status` 展示均以该路径为准。
- **远程事件游标与 `state.Event` 演进（v0.2）：** `events.jsonl` 中的 `state.Event` 直接包含必填字段 `task_status`（研发阶段不做旧格式后向兼容，避免遗留技术债务）。`fuga serve` 的增量时间线与通知消费必须以 `(task_id, transition_seq)` 作为权威逻辑游标（持久化至独立的 `~/.fuga/serve-state.json`，权限 `0600`，不污染任务目录），禁止仅依赖文件字节 offset；`TaskCursors` 与飞书 `ProcessedEvents` 须共用同一把互斥锁与单点原子写入器，避免多写者互相覆盖。读取时须容忍并发半行写入并在 `ReconcileEvents` 原子重写后按 `transition_seq` 去重；仅启动首轮扫描为历史任务播种基线（运行期新任务从 seq 0 正常投递），且本机停机（`ctx` 取消）中断批次时不得提前推进游标（见 [Q-008](../questions/Q-008.md) 与 `docs/TECH_DESIGN.md` §5.1、§7.1）。
- **并发写锁与进程组守卫分层：** `<task-dir>/task.lock` 通过非阻塞 `flock(LOCK_EX|LOCK_NB)`（任务存在期间保留锁文件，Go 默认 `O_CLOEXEC` 不被子进程继承）负责 CLI 进程间并发互斥，覆盖 `run`/`resume`/`ignore`/`export`（`status` 无锁只读）；进程退出、`SIGKILL` 或系统重启由内核自动释放，不存在手工陈旧锁清理。子进程组存活与 `LAUNCHING`/`UNKNOWN` 启动窗口拦截仍由 `state.json`（`process_state`/`active_pgid`/`active_boot_id`）负责；若主进程在子进程存活时崩溃，下次 `resume` 获锁后立即进入进程组核验并被拦截。锁冲突或 `flock` 错误时 Fail-Closed，严禁改写 `state.json` 或 `events.jsonl`，返回退出码 `2`（见 [Q-001](../questions/Q-001.md) 与 `docs/TECH_DESIGN.md` §3.2）。

- **前置上下文证据：** `pre_context` 的执行结果及渲染文件相对路径随任务状态保存。设计、设计评审、开发和修复使用同一份快照。任务目标或人工决策变更使入口阶段失效时，清除当前引用并重新采集。评审和验证单独重跑时沿用现有引用。
- **终态任务清理：** `fuga prune` 只处理超过保留期的 `COMPLETED` 或 `FAILED` 任务。清理前必须取得任务锁并重读 `state.json`，确认状态仍符合条件且 `process_state=IDLE`。持锁期间整体移出任务目录再删除，防止锁和任务目录分离。

## 跨能力约束

- 与 `workflow-orchestration` 共享阶段顺序与暂停语义。
- 与 `workspace-integrity` 共享 checkpoint、脏工作区与补丁重建证据。
- 与 `report-validation` 共享“报告是否绑定当前快照”的有效性判定。

## 来源与未知项

- **权威来源（`written`）：** [docs/TECH_DESIGN.md](../../docs/TECH_DESIGN.md)、[docs/PRD.md](../../docs/PRD.md)、[AGENTS.md](../../AGENTS.md)、[Q-001](../questions/Q-001.md)、[Q-008](../questions/Q-008.md)（已确认并回写）。
- **待确认项：** 无。
- [docs/USER_GUIDE.md](../../docs/USER_GUIDE.md)（前置上下文快照的复用与失效，以及终态任务清理条件）

原规则维护者 guanz42。v2 核对日期 2026-12-05。
