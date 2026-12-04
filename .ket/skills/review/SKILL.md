---
name: ket-review
description: 结合 context、validate、scan、impact 与基线代码/DDL 核对执行 KET 评审前检查，输出包含触发范围、ai_draft 缺口、参与人、责任人与截止日期的中文证据化评审报告。
---

# Review Skill（评审前检查与风险发现）

在需求评审、技术设计评审或变更/迁移评审前执行本检查，让参会者在会前就能看到权威规则、未决问题、覆盖缺口、基线代码矛盾以及跨仓触点。评审前报告**默认使用简体中文**撰写，同时保留协议诊断码、命令参数、文件路径、表名与代码标识符原样。

> **协作定位（Agent-Executed, Human-Decided）：** 本评审报告（`02-review.md`）是人类评审与拍板的核心入口——由 Coding Agent 执行确定性收集、基线源码核对与探针检查，人类聚焦审阅证据化缺口并决策拍板。无需把 `iteration.json` 字段反复抄写进其他笔记。

## Step 1 — 收集确定性 KET 输入

1. **任务上下文：** 运行 `ket context --task <slug> --format markdown`（排查 `draft`、`code_derived` 或 `ai_draft` 候选材料时追加 `--include-candidates`）。如需可复现的评审回放，固定 `--knowledge-rev <full-SHA>`（仅在同时审阅当前未提交任务草案时追加 `--include-worktree`）。务必关注摘要中的 `Rule coverage` 与 `Readiness notices` —— `Discovery: COMPLETE` 并不代表数据契约或规则维度覆盖已经齐备。
2. **校验与到期检查：** 运行 `ket validate --task <slug> --as-of YYYY-MM-DD --json`（日期填评审当天），识别以下问题：
   - Schema、配对文件或失效链接错误。
   - `rule_coverage` 报告的未覆盖场景组合（`KET_RULE_COVERAGE_GAP`），或覆盖盲区告警（`KET_RULE_COVERAGE_DISABLED`、`KET_RULE_COVERAGE_SINGLE_DIMENSION`、`KET_RULE_COVERAGE_TRIVIAL`）。
   - 多仓项目缺少数据契约（`KET_CONTRACTS_UNDECLARED`）。
   - 已答复但尚未回写的问题（`written_back_to` 为空）。
   - 已超期的未决问题（`due < as-of`，标记 `REVIEW_REQUIRED`；`due == as-of` 仍属窗口期内）。
3. **跨仓表扫描与变更影响（涉及共享表或代码改动时）：**
   - 运行 `ket scan --runtime-only`（按需指定 `--contract <id>`、`--table <name>`、`--repo <id>` 或 `--discover`），排除测试/文档噪声后比对声明读写方与静态运行时代码观测。注意 `scan` 恒定报告 `coverage=PARTIAL`，并列出 `omitted`（未检索仓库/过滤/预算省略）与静态方法 `limitations`（动态 SQL、视图、触发器、存储过程、同步/报表任务、ORM 映射）。
   - 运行 `ket impact --repo <id> --base <SHA> --worktree`（或 `--head <SHA>`，按需配合 `--search-repo`），检查路径级影响规则以及启发式表级触点（`extraction=heuristic`、`impact_assessment=UNDETERMINED`、`unknown_tables` 与未检索仓库）。
4. **知识过期信号（可选）：** 运行 `ket stale` 检查 `impact_rules` 映射的代码路径在规则或契约的 `verified_against` 提交之后是否已变更（`STALE_CANDIDATE`、`NO_MAPPED_CHANGE`、`UNKNOWN`）。

## Step 2 — 规格与基线代码/DDL 对照核查（Spec-to-Baseline Code & DDL Audit）

当目标代码仓的基线提交可读时，**切勿脱离基线代码孤立评审需求或设计文档**。凡需求/设计中出现以下任一情形：
- **复用**既有函数或工具方法（例如「复用 `hasRetainedSeat` / `cleanupScopedMainPackage`」），
- **扩展**既有分支至新渠道、新实例类型或新调用方（例如扩展延迟退订或生命周期清理），
- **修改**既有查询、聚合或过滤逻辑（例如拆分订单类型或新增过滤条件），或
- **读写、迁移**既有数据库表，

在提出 `ai_draft` 缺口前，必须先在固定基线提交下核对相关源码文件、对称路径、现有生产查询与表 DDL。若迭代中途需求扩围或设计稿改版，应重新执行本步骤。

## Step 3 — 执行四类跨域失效模式探针（P1–P4）

结合 KET 知识对象与 Step 2 的基线证据，逐一检验命中触发条件的探针：

- **P1 · 归属隔离与查询基数（Ownership Isolation & Query Cardinality）：**
  - 被查询或关联的表是否存放了共享定义或跨租户/跨实例记录，且缺少直接隔离键（必须通过关联或子查询限定租户、工作空间或实例）？
  - 是否存在 `LEFT JOIN` / `JOIN` 关联到 1:N 子表（同一快照/主体下存在多条供给、计划或关联记录），从而引发结果行翻倍或 `COUNT(*)` 虚高？
- **P2 · 落库真实值、时间精度与软删语义（Stored Values, Time Precision & Soft-Delete Semantics）：**
  - 代码中的状态/枚举常量是否与数据库真实落库值及既有生产 `WHERE` 条件一致（含大小写、空字符串、`NULL` 与零值/永久语义）？
  - 写入、比较或回读校验的时间字段是否混用不同 DDL 精度（`DATETIME` 与 `DATETIME(3)`/`DATETIME(6)`），或在序列化往返中丢失亚秒精度？
  - 当同一用户/主体存在历史软删记录（`is_delete != 0`）或跨租户/跨归属共存记录时，唯一性检查、前置校验与行锁是否仍行为正确？
- **P3 · 时效/生命周期状态与事务锁纪律（Temporal/Lifecycle States & Transaction Lock Discipline）：**
  - 资格判断与清理条件是否同时校验父记录（快照/方案）与子记录（席位/资源池）的时间边界（`effective_at <= now`、`expired_at IS NULL OR expired_at > now`），并清晰区分生效中、未来生效、已过期、已挂起与已软删状态？
  - 每个被复用或修改的写事务是否严格遵守仓库约定的加锁顺序，并在加锁后重新校验候选行集合（发现并发新行时回滚/重试，而非逆序补锁）？
- **P4 · 异常降级路径与对称路径一致性（Error/Degradation Paths & Symmetric Path Consistency）：**
  - 被修改函数中涉及批量查询、错误降级或空集合早退的分支，是否在失败/降级时保持与主路径一致的分片与回退语义？
  - 对称业务流（如立即退订与延迟退订、绑定与解绑、挂起与恢复、多处读入口）对边界状态（例如已软删成员仍持有有效资源）的处理是否一致？

## 证据门禁（Evidence Gate · 控制误报）

写入评审报告的每一条 `ai_draft` 缺口都**必须**包含：
1. 具体的**触发条件**（明确的状态、输入或并发交错场景），
2. **基线证据**（引用具体的规格章节、契约/规则，或基线 `file:line` / DDL 字段，证明缺口真实存在或尚未验证），以及
3. 明确的**待确认行为**。

严禁在未命中规格或基线触发条件时输出泛泛的通用检查清单。若某探针被触发但基线代码核查确认已妥善处理，仅在「已有权威依据」中简要记录并附上 `file:line` 即可，不要再提出 `ai_draft` 缺口。

## Step 4 — 输出五段式评审前报告

始终按以下五个章节组织中文评审前报告：

1. **触发条件与范围（Triggers & Scope）**
   - 列出任务 slug、固定知识提交 SHA、固定代码基线 SHA、受影响能力、数据契约/共享表、关联仓库、`Readiness notices`，以及是否出现 `Discovery: LIMITED` 或未检索/省略范围。
2. **已有权威依据（Existing Evidence）**
   - 汇总权威 `recorded` 规则（清晰区分 `written` 与 `oral_recorded` 并注明答复人/记录人）、已采纳 ADR、已声明数据契约，以及基线代码中已验证安全的探针项（附 `file:line`）。
   - 将 `draft`、`code_derived` 与 `ai_draft` 材料与权威规则严格分区展示。
3. **冲突、覆盖缺口与跨仓触点（Conflicts, Coverage Gaps & Cross-Repo Touchpoints）**
   - 列出规则冲突、`validate` 报出的覆盖缺口或覆盖盲区告警、Step 2 发现的基线代码/DDL 矛盾、`scan`/`impact` 发现的未声明表读写方或 `unknown_tables`，以及 `STALE_CANDIDATE` 规则或契约。
4. **待确认问题（Questions to Confirm）**
   - 列出直接关联与相关的 `open` `Q-ID`（突出超期项及代码中已存在的 `interim_assumption`）以及已答复待回写项。
   - **强制 `ai_draft` 标记：** 对所有由 AI/Coding Agent 新提出的场景、边界或问题显式标注 `ai_draft`（并附触发条件、基线证据与待确认行为），确保评审人清晰区分既有记录依据与新增讨论项；绝不可将 `ai_draft` 或 `code_derived` 建议伪装为已确认产品规则。
5. **参与人、责任人与截止日期（Required Participants, Owners & Due Dates）**
   - 列出应到场参与人（能力 owner、表 owner、受影响仓库维护人与产品对接人）。
   - 为每条未决问题或待办项指派明确的 `owner` 与 `due` 日期（`YYYY-MM-DD`）。

## 交接

- 将新发现的缺口交由 [Development Skill](../development/SKILL.md) 复用或新建 `Q-NNN`、登记 `interim_assumption` 并在原沟通渠道跟踪答复。
- 将评审确认后的结论交由 [Knowledge Skill](../knowledge/SKILL.md) 完成长期知识回写与任务收尾。
