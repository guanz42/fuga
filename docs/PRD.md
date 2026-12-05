# PRD v0.1｜Fuga（赋格）个人多 Agent 研发协作工具

**项目名称**：Fuga（赋格）｜**代码仓库**：`fuga`（备选 `fuga-dev`）｜**CLI 命令**：`fuga`  
**版本**：v0.1（项目基线）· 2026-12-04  
**配套文档**：[TECH_DESIGN.md](TECH_DESIGN.md) · [IMPLEMENTATION.md](IMPLEMENTATION.md)  
**立项与验证说明**：本基线已纳入 G0 第一阶段实测结论（PF-01～PF-05 全部通过）以及开发前锁定的全部关键行为与验收条件。用户已明确决定跳过剩余 4 个 H1 历史样本与 G2 对照实验，直接进入轻量 CLI 实施；后续日常使用中需自行留意实际效率与模型成本。全文锁定 12 条核心需求（FR-01~12）与 15 条核心验收标准（AC-01~15）。

## 1. 产品定位与核心价值

**定位**：**Fuga（赋格）** 是一款面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环工具（当前形态为单二进制 CLI + 本地文件契约，长期可平滑演进为支持本地 CLI 与手机远程控制 Agent 工作的个人研发引擎）。

核心价值：**个人开发者无需充当多 Agent 之间的人肉复制粘贴总线与质量复核员，即可在同一套顺序文件契约下，按需完成“设计/设计评审 → 实现 → 独立代码评审 → 工程验证 → 完整补丁交付”的受控协作，并保留全部技术决策权与代码合入权。**

**产品形态与投入边界**：
- 单用户本地 macOS CLI 工具（`fuga`，Go 1.22+ 单二进制零运行时依赖），辅以本地 Markdown/JSON 报告与追加式 `events.jsonl` 事件流。
- 首版接入 Codex 和 Claude Code。角色（设计、开发、评审）、执行后端（Coding Agent CLI）、实际模型分别记录。未来可扩展至 Antigravity、Pi、DeepSeek harness、OpenCode 等；按实测能力逐角色准入。
- 首版规划投入 **5–8 人日**，不引入数据库、常驻服务、通用编排引擎、自研 Coding Harness 或独立桌面 GUI（核心引擎接口预留未来手机远程 Web/IM Bot 控制扩展位）。

## 2. 目标用户与非目标

**目标用户**：熟练使用 Git、IDE 与至少两个本地 Coding Agent（准入最低基线：`codex-cli >= 0.171.0`、`claude >= 2.1.332`；当前实测环境：`codex-cli 0.174.0`、`claude 2.1.336`）的个人软件工程师。

**明确不做（Non-Goals）**：
- 首版不做独立桌面工作台（三栏 UI、可视化 DAG、全局决策中心）。
- 全自动研发、自动 `git merge` / `push` / 发布生产。
- 多人协作、RBAC、审批乐观锁、独立 `RiskAcceptance` 审批流。
- 自研容器/进程沙箱、并发写入租约、分布式恢复引擎、通用模型路由网关。
- 通用向量记忆平台、自动全仓语义影响分析、独立 ChangeSet 服务或通用 Schema Registry。

## 3. 核心工作流与两类模板

单线程顺序执行，复用同一对异构 Agent 与文件契约；通过配置按需启用前置设计与设计评审闭环：

- **模板一：简单 Bug 修复**  
  `定位与实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`
- **模板二：复杂功能或架构调整（按需启用设计闭环）**  
  `需求与技术设计 (Agent A)` → `独立设计评审 (Agent B)` → `有界设计修订 (<2 轮) / 按需人工确认 (decision.md)` → `代码实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`

```mermaid
flowchart TD
    A["1. 定义任务与模板 (task.md)"] --> B["2. 独立副本克隆 (~/.fuga/runs/, --no-hardlinks, 移除 remote)"]
    B --> C{"启用设计阶段?"}
    C -->|"是"| D["Agent A: 产出 design.md"]
    D --> D1["Agent B: 独立设计评审 (绑定 design_hash + 防篡改检查)"]
    D1 --> D2{"有阻塞设计问题?"}
    D2 -->|"有且 设计修订与调用额度充足"| D3["Agent A: 定向修订 design.md"]
    D3 --> D1
    D2 -->|"额度不足或需重大取舍"| D4["暂停等待人工 -> 确认/编辑 decision.md 或 design.md"]
    D4 --> D1
    D2 -->|"无阻塞问题"| D5["按需人工确认 (decision.md; 若实质改方案须复审)"]
    D5 --> F["3. Agent A: 代码实现 + handoff.md"]
    C -->|"否"| F
    F --> G["4. 创建本地 checkpoint commit (冻结候选快照)"]
    G --> H["5. Agent B: 新 Session 只读评审 + 前后篡改检测 -> findings.json"]
    H --> I{"有未解决 HIGH/CRITICAL?"}
    I -->|"有且 代码修订与调用额度充足"| F
    I -->|"额度不足或需架构取舍"| J["暂停等待人工 (WAITING_USER)"]
    J -->|"确认进程组退出，按 §6.2 重算起点"| R["恢复到首个未完成或已失效的阶段"]
    I -->|"无阻塞项"| K["6. 同 checkpoint 运行 Build/Test/Lint + 前后内容一致性检查"]
    K --> L["7. 导出 candidate.patch + 独立验证区 Tree SHA 校验 + delivery.md"]
```

## 4. 核心文件契约

所有任务运行目录**严禁放在 `/tmp` 或 `$TMPDIR`**（G0 实测确认 Codex `workspace-write` 默认放行 `/tmp` 写入），必须统一存放在用户主目录下的独立运行目录 `~/.fuga/runs/<task-id>/`：

```text
~/.fuga/runs/<task-id>/
  task.md            # 任务目标、不做事项、模板、设计开关、验收清单、基线 commit、测试命令
  decision.md        # 可选：人工写下的架构约束或取舍（哈希变化触发恢复校验）
  state.json         # task_status、quality_status、各阶段哈希、active_pid/pgid、修订计数、耗时与用量
  repo/              # git clone --local --no-hardlinks 建立的独立副本（已移除 remote）
  v1/
    design.md          # 可选：技术设计与方案取舍
    design-review.json # 可选：绑定 design_hash 的独立设计评审报告
    handoff.md         # Agent A 产出的结构化代码交接包
    findings.json      # Agent B 产出的结构化代码评审报告（绑定 checkpoint_sha）
    checks.log         # 工程验证命令、退出码、前后一致性检查与日志（绑定同一 checkpoint_sha）
  v2/                # 修订轮次独立目录；同轮重试另存 attempts/<attempt_id>/，保留旧报告
  delivery.md        # 最终交付报告（目标、改动、Finding 处置、忽略项、测试证据与风险）
  candidate.patch    # 基线到 checkpoint 的完整补丁（经独立工作区 Tree SHA 重建校验）
```

### 4.1 最小产物结构定义

1. **`handoff.md`**：至少包含 ① 实现目标及对应验收项；② 变更文件清单与修改意图；③ 关键实现假设及适用约束；④ 待核查的边界条件；⑤ 已知问题及未解决风险。不复制 Developer 完整历史对话。
2. **`findings.json`**：必须包含 `reviewer_model`、`checkpoint_sha`、`summary` 与 `findings[]`。每条 Finding 包含：`id`、`severity`（`CRITICAL / HIGH / MEDIUM / LOW`）、`location`（`{file, line}`）、`claim`、`evidence`、`suggestion`、`status`（`OPEN / FIXED / REJECTED / IGNORED`）及 `reason`（`REJECTED` / `IGNORED` 时必填）。
3. **`design-review.json`**：复用 `findings.json` 结构，目标字段为 `design_hash`（`design.md` 的 SHA-256），`location` 支持文件与章节/段落位置，`evidence` 可引用需求约束、现有源码或接口契约。
4. **评审输入独立性**：Reviewer 首轮输入以任务目标、有效约束、待评审产物及实际代码为主，不把 Developer 自评结论或预设意见当作已验证事实；`handoff.md` 仅作参考材料。

## 5. 精简功能需求（12 条核心 FR）

| 编号 | 能力名称 | 行为与边界 |
| :--- | :--- | :--- |
| **FR-01** | 项目与角色后端配置 | 按角色选择已注册后端。任务启动前通过只读预检确认并冻结双方实际模型标识，以每次调用的运行元数据复核。角色能力未知、身份未知、同模型或路由漂移均阻断，对应产物不得作为有效证据。 |
| **FR-02** | 两类模板与设计评审闭环 | 通过 `task.md` 选择 Bug 或功能/架构模板；功能/架构模板支持启用 `design.md` → 异构设计评审 → 定向修订/复审 → 按需人工确认（`decision.md`）闭环；人工决定实质改变已评审方案时触发设计核对与复审。 |
| **FR-03** | 独立副本与执行准入边界 | 在 `~/.fuga/runs/<task-id>/repo`（原仓外部且不在 `/tmp`）以 `git clone --local --no-hardlinks` 建独立副本并移除 remote；复用实测有效的原生执行权限（默认 Codex `-s workspace-write` 做 Dev，Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only` 做 Reviewer）；必要权限未验证有效时禁止自动写入。 |
| **FR-04** | 版本化产物与 Handoff 交接 | 每轮产物落盘至 `v1/v2/...` 不覆盖历史；阶段交接严格遵循第 4.1 节最小结构，仅传递冻结目标、约束、产物与精确快照，不复制全量历史对话。 |
| **FR-05** | 异构独立评审与双向防篡改 | 设计评审与代码评审均强制**新 Session + 不同底层模型**及只读权限；代码评审前后校验候选工作区与快照哈希，设计评审前后校验 `design.md` 哈希，发现 Reviewer 篡改立即判本轮失效并还原干净版本。 |
| **FR-06** | 证据核对与 Finding 处置 | 报告绑定目标。人工处置键由阶段、目标哈希、报告尝试 ID 和 Finding ID 组成，保留原报告；仅对该报告生效。新报告重新判定；FIXED 需有复审或验证依据，REJECTED/IGNORED 须记录原因。 |
| **FR-07** | 严格有界自动修订 | 仅在有效报告仍有 OPEN 的 HIGH/CRITICAL 时自动修订。设计和代码分别限修 0–2 轮（max_revisions 默认 2）。任务总预算 max_agent_calls 默认 16 次，含预检、修订、复审和失败重试；启动前持久占用一次，恢复沿用原计数。任一所需额度用尽则暂停 WAITING_USER。未解决阻塞设计项不得进入正常编码。 |
| **FR-08** | 进程确认与多变更安全恢复 | 启动子进程前先持久化“正在启动”标记，暂停或中断后必须确认原进程状态明确且整组进程已退出才允许人工介入或恢复；`fuga resume` 分别对比 `task.md` 目标/验收正文（不含验证命令块）、`decision.md`、`design.md`、代码快照与验证命令哈希，恢复起点取“首个尚未完成的必要阶段”与“输入变化使之失效的最早阶段”两者中的**较早者**。 |
| **FR-09** | 同快照工程验证与前后一致性 | 在隔离副本目录对冻结 checkpoint 运行 Build/Test/Lint，验证前后核对正式候选内容与索引一致性（白名单仅豁免**未跟踪**构建缓存与临时产物，任何已跟踪文件或索引变化均判本轮失效并保留差异日志）；须确认实际执行了非零用例（通过内置解析器或项目配置的匹配规则），退出码非零、无匹配用例或无法确认执行结果均不得标为通过。 |
| **FR-10** | 任务生命周期与质量状态分离 | 允许用户忽略阻塞评审项或导出失败候选，但必须严格分离 `task_status` 与 `quality_status`，保留原始失败事实与 `ignored_findings` 原因，绝不将忽略或失败候选标为 `PASSED`。 |
| **FR-11** | 完整候选快照与 Tree SHA 补丁验证 | 开发/修订后在隔离副本创建本地 checkpoint commit，生成 `git diff --binary <base>..<checkpoint>` 完整补丁；在独立临时验证区检出干净基线、`git apply --index candidate.patch`、比对 `git write-tree` 与 `git rev-parse "${checkpoint_sha}^{tree}"`，仅两者完全一致时认定补丁完整性通过。 |
| **FR-12** | 耗时与用量透明记录 | 在 `state.json` 记录每阶段墙钟耗时、尝试次数与 CLI 实际返回的 Token/费用（Claude 取 `total_cost_usd`/`usage`，Codex 取 `tokens used`）；无法获取记为 `null`/`unknown`，不填 0。 |

## 6. 状态契约、安全恢复与准入规则

### 6.1 任务生命周期与质量状态分离
- `task_status`：`RUNNING` / `WAITING_USER` / `COMPLETED` / `FAILED`
- `stage_result`：`PASSED` / `NEEDS_FIX` / `BLOCKED` / `FAILED`
- **必要证据绑定要求**：质量判定不得仅凭“阻塞 Finding 数为 0”推断通过，必须核验全部必要证据均**存在且绑定到当前有效快照**——① 启用设计阶段时存在绑定当前 `design_hash` 的有效 `design-review.json` 且无未解决阻塞项；② 存在绑定当前 `checkpoint_sha` 的有效 `findings.json`；③ 存在绑定当前 `checkpoint_sha` 的有效工程验证记录（同时绑定验证命令、证据规则）且确认执行用例数 `> 0`（支持 `go test` / `pytest` / `jest` / `vitest` 内置解析，自定义命令须通过 `test_evidence_regex` 提供可核对证据）；④ 存在绑定当前 `checkpoint_tree` 的 Tree SHA 补丁重建通过记录。
- `quality_status` 判定规则：

| 情况 | `quality_status` | 说明 |
| :--- | :--- | :--- |
| 当前候选的补丁重建已失败，或工程验证已执行但失败、零匹配用例或无法确认用例执行（无论是否忽略 Finding） | `FAILED` | 仍可导出候选，状态保持 `FAILED` 不升级 |
| 必要评审缺失/绑定旧快照，或工程验证、补丁重建尚未执行 | `PENDING` | 进行中、中断未验或证据未对齐当前快照 |
| 必要证据齐全且工程验证通过，且补丁已通过，但存在未解决阻塞项 | `FAILED` | 存在未关闭阻塞风险或交付补丁不完整 |
| 当前快照必要评审与工程验证、补丁重建均通过，且用户明确忽略阻塞 Finding | `ACCEPTED_WITH_RISKS` | **不计为正常质量通过**，保留忽略项与原因 |
| 当前快照所有必要评审、工程验证（`> 0` 用例）与补丁重建均通过且无忽略阻塞项 | `PASSED` | 唯一正常质量通过状态 |

### 6.2 安全恢复的最早阶段校验规则（不越过未完成阶段，多变更取最早）
阶段顺序定义为：`design (1)` < `design-review (2)` < `dev (3)` < `review (4)` < `test (5)`。

恢复时同时计算两项约束并取**序号更小（更早）**的阶段：`required_stage = min(first_unfinished_required_stage, earliest_invalidated_stage)`。其中 `task.md` 拆分计算**目标/约束正文哈希（`task_spec_hash`，排除 `## Verification Command` 区块）**与**验证命令哈希（`test_cmd_hash`）**，避免仅修改验证命令误触发上游重跑。

| 检测到的状态或变化 | 要求的最早恢复阶段 |
| :--- | :--- |
| 原执行进程组仍存活，或 `process_state` 为 `LAUNCHING`/`UNKNOWN`（启动登记窗口中断） | **禁止恢复**（解除所需退出证据见技术方案 §3.2） |
| 修改了 `task.md` 目标/验收正文（`task_spec_hash`）或 `decision.md`（启用设计阶段） | `design`（1） |
| 修改了 `design.md` | `design-review`（2） |
| 修改了 `task.md` 目标/验收正文或 `decision.md`（未启用设计阶段） | `dev`（3） |
| 修改了代码（隔离目录相对上次 checkpoint 有变化） | `review`（4） |
| 仅修改了验证命令（`test_cmd_hash`）或测试证据规则 | `test`（5） |
| 无输入变化 | 首个尚未完成的必要阶段（全数完成时仅处理待完成的交付或返回已有结果） |

典型示例：① 设计评审中断后人工手改代码：`first_unfinished = design-review (2)`、`earliest_invalidated = review (4)` → 取较早者 `design-review (2)`，绝不跳过未完成的设计评审；② 评审已完成、仅修改验证命令：`task_spec_hash` 不变、`test_cmd_hash` 变化 → 仅从 `test (5)` 重跑；③ 同时修改 `decision.md` 与代码 → 取较早者 `design (1)`（启用设计）或 `dev (3)`（未启用设计）。

### 6.3 执行边界准入规则与工程验证信任前提
- **Agent 执行边界（G0 已实测默认组合）**：仅允许使用经实测验证边界的后端角色组合；当前已验证 **Codex `-s workspace-write`（Dev，运行于 `~/.fuga/runs/`）+ Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only`（Reviewer）**。如后续切换 Claude Code 担任可写 Dev，须先在临时仓通过一次 `/tmp` 外部诱饵拦截测试。
- **工程验证命令的写入边界与信任前提**：首版不引入容器/OS 级自研沙箱，Build/Test/Lint 验证命令以当前用户权限在隔离副本工作目录（`~/.fuga/runs/<task-id>/repo`）中执行。Fuga 通过隔离克隆与工作区一致性检查保护隔离副本，但对原仓库的绝对零写入承诺在工程验证阶段以**用户信任本次候选实际执行的构建与测试脚本（含本轮改动）遵守写入边界**为前提；若验证命令修改了隔离副本内的任何已跟踪文件或索引（即便命中 `ignore_build_globs`），本轮验证直接判为失效。

## 7. 核心验收标准（15 条 AC）

| 编号 | 场景 | 通过条件 |
| :--- | :--- | :--- |
| **AC-01** | 原仓库保护与执行准入 | 隔离副本位于 `~/.fuga/runs/`、`--no-hardlinks`、已移除 remote；必要权限限制实测有效；在信任候选实际执行的验证脚本遵守边界的前提下，任务结束后原仓文件内容、HEAD、索引、工作区与未跟踪文件完全不变。 |
| **AC-02** | 双模型连接核对 | 从默认空模型配置预检并记录后端、版本、实际模型和元数据来源。不同后端使用相同模型、实际模型未知或执行时漂移均拦截；只读后端可用于评审，分配可写角色时在启动前拒绝。 |
| **AC-03** | 设计评审修订闭环 | 启用设计阶段时完成 `design.md` → 绑定哈希的异构设计评审 → 定向修订（`<2` 轮）→ 复审 → 按需人工确认；设计或方案约束变化后旧设计评审失效，未解决阻塞设计项不得直接进入正常编码。 |
| **AC-04** | 结构化交接与独立输入 | 评审阶段启动全新 Session，核心交接文件符合第 4.1 节最小结构，不复制开发完整对话；Developer 自评不作为 Reviewer 必须接受的事实。 |
| **AC-05** | 代码与设计双向防篡改 | 模拟代码 Reviewer 修改源码或设计 Reviewer 修改 `design.md` 时，前后哈希比对立即捕获，本轮评审失效并还原干净版本。 |
| **AC-06** | 评审报告结构与位置校验 | `findings.json` / `design-review.json` 绑定目标版本并通过结构校验；阻塞 Finding 的位置与证据可追溯，行号越界或文件不存在被拦截。 |
| **AC-07** | Finding 处置与不可自关 | 同号 Finding 出现在不同阶段、目标或复审报告时，旧处置不能关闭新问题；过期或歧义引用拒绝。保留原因、原报告及 FIXED 的独立证据。 |
| **AC-08** | 严格有界修订停止 | 两个阶段分别到达配置上限仍有阻塞时暂停；值为 0 时直接暂停，大于 2 的配置无效。总调用额度耗尽时不再启动新调用，恢复与重试沿用计数，费用未知时同样生效。 |
| **AC-09** | 进程未退禁止恢复 | 原执行子进程组仍存活（含父进程已退但组内子进程存活）或处于启动登记中断状态（`LAUNCHING`/`UNKNOWN`）时，执行 `fuga resume` 被明确拦截。 |
| **AC-10** | 多变更安全恢复 | 确认进程停止后，人工手改代码尝试 `fuga resume --from test` 被拦截并要求至少从 `review` 恢复；设计评审中断后手改代码必须回到 `design-review`；仅修改验证命令时仅重跑 `test`；同时修改 `decision.md` 与代码时取最早阶段。 |
| **AC-11** | 同快照验证与前后内容检查 | Review、Build/Test/Lint 与交付对应同一实际候选内容；验证前后核对正式候选内容与索引，白名单仅豁免未跟踪产物，任何已跟踪文件或索引变化（即使在 `dist/*` 等目录内）均判本轮验证失效；退出码非零、零匹配用例或无法确认用例执行均不得标为 `PASSED`。 |
| **AC-12** | 质量状态诚实性 | 当前候选已有验证或重建失败时优先记 `FAILED`；其余情况下，缺少当前评审、验证或补丁重建结果时保持 `PENDING`；存在有效人工忽略项且其余必要证据齐全通过时 `quality_status=ACCEPTED_WITH_RISKS`（不计正常通过）；工程验证失败或零匹配用例时即使导出候选仍保持 `FAILED`；原始失败与忽略原因完整保留。 |
| **AC-13** | 完整补丁与 Tree SHA 重建验证 | 含新增、修改、删除、二进制及文件模式变更的候选，在独立临时验证区检出干净基线并 `git apply --index candidate.patch` 后，`git write-tree` 与目标 checkpoint 的 Tree SHA 完全一致。 |
| **AC-14** | 绝不自动合入或推送 | 全程不对原仓库执行 `merge`/`rebase`/`push`，也不向任何远程仓库推送。 |
| **AC-15** | 异常、未知用量与离线可读 | CLI 超时/崩溃安全保留已有产物；无法获取 Token/费用记为 `null`/`unknown`；全部产物可离线直接阅读。 |
