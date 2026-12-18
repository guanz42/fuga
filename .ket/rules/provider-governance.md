---
status: active
paths:
  - "internal/provider/**"
verified_at: d424689a7ee3803a641cfd24f1b70cbb07a7019b
tags:
  - provider-governance
summary: "多 Agent（Codex/Claude/Agy/Pi/DSH）流式适配、模型身份准入与复核、进程组生命周期与调用预算"
---

# 能力规则 — provider-governance

## 适用范围与状态流转

覆盖 `Provider` 接口、多 Agent 原生流式适配器（`codex`、`claude`、`agy`、`pi`、`dsh`）、角色准入、模型身份冻结与复核、进程组启动/终止，以及持久化调用预算。

引擎只依赖角色能力与标准化结果，不依赖具体 CLI。后端在编译期注册，适配器负责命令、权限映射、产物提取与身份归一化；引擎负责选择角色、预占额度、复核身份与准入。

2026-12-12，用户要求将各阶段的 Agent 和模型抽离为独立配置。`~/.fuga/agents.json` 可分别指定需求讨论、设计、设计评审、设计问答、开发和代码评审。下表的异构要求分别适用于设计和代码两对角色。同角色且探测设置一致可复用身份探测，单独探测均计入预算。所有启用阶段准入通过后再整体更新绑定。旧任务缺少设计绑定时沿用原角色绑定。受限问答不参与正式阶段的异构准入。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `distinct-admission` | `identity=distinct_known`, `moment=admission` | 首次业务调用前分别只读探测开发与评审后端，记录后端、版本、请求模型、归一化实际模型与可信元数据来源；双方身份明确且不同时冻结到任务，并校验角色能力（开发可写、评审只读）。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `distinct-execution` | `identity=distinct_known`, `moment=execution` | 每次调用复核实际身份与冻结值；一致才允许该阶段产物入账为有效证据，并记录本次实际模型、会话标识与可空用量。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `same-admission` | `identity=same_model`, `moment=admission` | 双方实际模型相同即拒绝任务初始化或角色分配，退出 `2`；不得以不同后端名或提示正文自述冒充异构。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `same-execution` | `identity=same_model`, `moment=execution` | 执行时发现与对方模型相同，保留原始日志并暂停当前阶段，相关产物不入账为有效证据；可写调用已改动副本时隔离该次改动并恢复阶段前候选。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `unknown-admission` | `identity=unknown`, `moment=admission` | 缺少可信元数据、出现多个不可唯一归属模型或无法排除同一模型时视为未知，拒绝准入并退出 `2`。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `unknown-execution` | `identity=unknown`, `moment=execution` | 状态保留 `unknown`，产物不得作为有效阶段证据；保留原始日志与可空用量，暂停等待人工排查，禁止猜测模型或费用。 | `docs/TECH_DESIGN.md` §3.1、FR-12 |
| `drifted-admission` | `identity=drifted`, `moment=admission` | 已有冻结身份且未显式重绑时，配置后端与冻结值不一致即默认拒绝继续（Fail-Closed）；仅当用户显式传 `--rebind-models` 恢复时才重新只读探测，仍须满足已知且异构约束，通过后更新冻结绑定并记录 `models_rebound` 审计事件（不通过则保留原绑定与 `WAITING_USER` 并记 `rebind_rejected`）。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |
| `drifted-execution` | `identity=drifted`, `moment=execution` | 预检后执行路由漂移时，本次调用产物不入账；保留日志、恢复阶段前候选并暂停。后续恢复须满足原身份约束。 | `docs/TECH_DESIGN.md` §3.1、AC-02 |

## 边界与异常

- **进程组生命周期：** 启动前原子记录 `attempt_id`、系统启动标识与 `LAUNCHING`；使用 `SysProcAttr{Setpgid: true}` 启动，成功登记 `pid/pgid` 为 `RUNNING`。终止时向整组发送 `TERM`，宽限期后仍存活则 `KILL` 并限时复核；仅 `ESRCH` 表示组不存在，权限错误等归入 `UNKNOWN`。
- **启动登记失败：** `Start` 成功后若持久化登记失败，立即终止新组、回收子进程并复核退出；无法持久化结果时保留预登记，恢复按未知处理。
- **调用预算与 Provider 无关护栏：** 每次探测、生成、评审与重试都占一次额度；在同一次启动预登记中持久增加计数。已预占额度在启动失败或中断后保留，不自动返还。引擎层支持可选 `max_task_tokens`、`max_task_cost_usd`（仅汇总已知非 `null` 用量，达上限在预占前拦截并置 `WAITING_USER`）、分阶段硬兜底超时 `stage_timeouts` 与无输出空闲超时 `stage_idle_timeout_sec`（监听 `stdout.log`/`stderr.log` 字节增长，持续输出不打断，仅静默超时终止并报 `ErrIdleTimeout`）；单次调用通过统一 `RunRequest.Budget`（`MaxBudgetUSD`、`Effort`）与 `RoleCapabilities`（`SupportsMaxBudgetUSD`、`SupportsEffort`）做适配器按能力映射（Claude 映射 `--max-budget-usd`/`--effort`，Codex 映射 `-c model_reasoning_effort=...`，Agy 映射 `--effort`，Pi 映射 `--thinking`，DSH 暂由引擎守卫兜底；`Probe` 不附带额外预算或高推理强度，默认不覆盖各 Agent 自身档位配置）。
- **用量诚实与流式落盘：** 未知 Token 或费用记 `null`/`unknown`（如 Pi 仅当 `totalFromProvider=true` 才计入 `cost_usd`）；不得从提示正文、模型自述或 hooks 同名字段推断可信身份。执行过程采用 File-Backed 增量行尾随输出 `stream.jsonl`（保持不引入 OS 管道防孙进程挂死），并实时反馈到 CLI `stderr` 与 Web SSE。
- **适配器输出与可信身份来源：** Codex 产物读取 `-o` 文件（身份取 `codex_header`）；Claude 使用 `--output-format stream-json --verbose` 并解析末条 `result` 信封（身份仅取 `modelUsage` 唯一归一化模型）；Agy 使用 `--output-format stream-json --log-file`（身份取 `agy-cli.log` 的 `agy_cli_log`）；Pi 使用 `-p --mode json --no-session`（身份取 `turn_end` 唯一归一化模型 `pi_json_stream`）；DSH 使用 `--profile headless --json --permission-mode <preset> --approval-policy never -`（身份取 `$DSH_HOME/storages/session_projcache/sessions/<id>.json` 的 `dsh_session_projcache`）。自定义 `command` 仅允许全局 `~/.fuga/config.json`，项目级 `.fuga.json` 严禁声明（见 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md)）。
- **CLI 版本准入粒度：** 后端准入采用经验证的最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`、`agy >= 1.5.0`、`pi >= 1.0.0`、`dsh >= 0.2.2`）+ 必需权限参数组合 + 首次探测可信元数据可解析校验，实测版本号原样冻结写入 `state.json`；不锁死 patch 版本，若升级破坏元数据格式则按 `unknown` Fail-Closed 拦截（见 [Q-004](../questions/Q-004.md)）。
- **评审模型字段对齐：** `NormalizeModelID` 统一剥离路由前缀、`[1m]` 上下文后缀、`:high` / `(High)` 推理后缀并将空格归一为连字符；Prompt 向 Reviewer 明确注入冻结的归一化 `ActualModel`，报告校验保持精确字符串匹配。

## 跨能力约束

- 为 `workflow-orchestration` 提供角色能力、调用预算与阶段结果。
- 向 `task-state-recovery` 提供进程状态与尝试记录。
- 为 `workspace-integrity` 提供“可写调用是否改动副本”的事实，用于隔离与还原。
- 评审报告的有效性由 `report-validation` 判定，身份不符时不得补签。

## 来源与未知项

- **权威来源（`written`）：** [docs/TECH_DESIGN.md](../../docs/TECH_DESIGN.md)、[docs/PRD.md](../../docs/PRD.md)、[AGENTS.md](../../AGENTS.md)、[Q-004](../questions/Q-004.md)（已确认并回写）。

原规则维护者 guanz42。v2 核对日期 2026-12-06。
