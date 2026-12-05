---
name: ket-knowledge
description: 建立有来源依据的中文项目知识，维护能力规则、数据契约与 ADR，校验答复回写与知识过期，并完成 KET 任务收尾。
---

# Knowledge Skill（知识建库与维护）

项目受管目录、已声明 `capabilities`、登记的 `repositories`、`impact_rules`、`scan` 与 `staleness` 配置以 `ket.json` 为准，所有源码依据均基于本地固定 Git 快照读取。新建或维护知识文档正文与面向人阅读的摘要字段时，**默认使用简体中文**，同时保留协议键名、枚举值、路径与代码标识符原样。

> **协作分工与 SSOT：** 遵循「Agent 执行、人类拍板」模式——由 Agent 执行对象起草、元数据同步与校验，人类 owner 负责复核与决策拍板。结构化状态、关联列表与收尾引用以 `iteration.json` 和 `.meta.json` 为唯一真相源；Markdown 仅记录增量理由与权衡，避免重复抄写。

## 建立与维护可追溯知识

1. 先确认用户已授权的仓库、需求、设计与评审记录。优先从下一个真实研发任务要用到的能力入手，在 `ket.json` 的 `capabilities` 中声明该能力并填写非空 `owners`。
2. 使用 `ket question init` 和 `ket adr init` 创建问题和 ADR。手工建档时优先使用知识根 `templates/` 中的项目模板，或复制本 Skill 的[能力规则正文](../assets/templates/rules/rules.md)和[元数据](../assets/templates/rules/rules.meta.json)、[数据契约正文](../assets/templates/contract/contract-id.md)和[元数据](../assets/templates/contract/contract-id.meta.json)。保持 `.md` 正文与同名 `.meta.json` 元数据配对。
   - **能力规则**（`<references_directory>/<capability-id>/rules.md` + `rules.meta.json`，或 `rules-<topic>` 配对，并从 `index.md` 链接）：记录 `capability`、`owners`、`status`、`provenance`、`sources`，按需填写 `interacting_capabilities`、`contracts`、`verified_against`、`dimensions` 与 `scenarios`（`defined`、`open`、`undefined`）。对 `recorded` 规则启用 `coverage_check: true`，并使用**至少两个正交维度**（例如 `lifecycle_action × subject_state`、`channel × temporal_state`），避免单维度平铺或全通配兜底，让 `ket validate` 暴露真实组合缺口。
   - **数据契约**（`<contracts_directory>/<contract_id>.md` + `<contract_id>.meta.json`，`kind: "data_table"`）：若项目登记了外部代码仓，运行 `ket scan --discover` 或检查需求读写表，为核心共享表建立最小契约。声明唯一的 `tables[].name`、`owner_repository`、`owners`、`declared_writers`、`declared_readers`、`capabilities`、`change_rules` 以及可选 `verified_against`。在正文中明确归属与隔离键、唯一键与 1:N 基数、经生产查询核实的真实落库枚举值、DDL 时间字段精度与 `NULL` 语义、软删与共存行为。DDL/Migration 仍以归属代码仓为唯一结构真相，不在契约中重复拷贝完整建表语句。
   - **决策记录**（`<decisions_directory>/ADR-NNN.md` + `ADR-NNN.meta.json`，可使用 `ket adr init` 自动分配编号并创建配对）：记录 `status`（`proposed`、`accepted`、`superseded`）、`decision_kind`（`technical` 或 `product`）、`provenance`、`source_questions`、`capabilities`、`contracts`、`review_evidence` 与 `supersedes`。**ADR 沉淀克制原则：** 仅记录跨迭代不可逆、高争议或修改协议/治理边界的长期架构与产品决策（如事务锁顺序不变量、降级语义、写入边界修订）；常规小需求或仅补充既有能力规则场景的改动无需新建 ADR。`review_evidence` 为空的口头产品决策必须在 `source_questions` 中关联至少一条已答复的 `Q-NNN`。
3. 严守来源纪律（Provenance）：
   - 仅当 `owners` 非空、且 `provenance` 为 `written` 或 `oral_recorded` 并附带可追溯 `sources`（`doc`、`pr`、`issue`、`question`、`code` 或 `other`）时，才允许设置 `status: "recorded"`。
   - 代码逆向推断标记为 `code_derived`，AI 起草或新提出的内容标记为 `ai_draft`；二者在人类 owner 对照权威来源确认前必须保持 `status: "draft"`。
   - 严禁根据代码推断或 AI 草案伪造正式产品答复。
4. 运行 `ket validate` 与 `ket doctor`。在将某能力视为「评审就绪」前，先消除 `KET_RULE_COVERAGE_DISABLED`、`KET_RULE_COVERAGE_SINGLE_DIMENSION`、`KET_RULE_COVERAGE_TRIVIAL` 与 `KET_CONTRACTS_UNDECLARED` 告警。当 `HEAD` 存在至少一份可读的已提交 `recorded` 能力规则（`written` 或 `oral_recorded`）时，`ket doctor` 会报告 `USABLE`。变更通过项目原有 Git 评审流程提交。

## 回写、过期检查与任务收尾

1. 对照本次实现、测试与已答复问题审视既有知识，仅提炼后续任务仍会复用的规则、数据契约或决策（包括新发现的隔离键、1:N 关联放大风险、落库枚举差异、DDL 时间精度、锁顺序不变量与降级语义）。
2. **回写核对：** 对 `<questions_directory>/` 中每条结论应进入长期知识的已答复问题（`status: "answered"`）：
   - 更新目标能力规则（将 `open` 场景更新为 `defined`，在场景和规则的 `sources` 中补充指向该 `Q-ID` 的 `question` 来源）或 ADR（写入 `source_questions`）。
   - 在问题的 `written_back_to` 中登记回写目标路径（`path` 与可选 `anchor`）。若尚未完成回写，保持 `status: "answered"` 且留空 `written_back_to`，确保 `ket context` 与 `ket validate` 持续提示待回写。
3. **过期检查：** 运行 `ket stale` 检查对象的 `verified_against` 核对提交之后，映射代码路径（`impact_rules`）是否发生变化。由 owner 复核 `STALE_CANDIDATE` 后，更新 `verified_against`（`location: "external"` 外部代码仓须填完整提交 SHA；`location: "self"` 自托管仓可省略 `revision`，仅填 `repository_id` 与 `verified_on`，由 `ket stale` 动态锚定该 `.meta.json` 的最后修改提交，天然兼容单提交与 Squash/Rebase）。
4. **任务收尾：** 在 `00-knowledge-changes.md` 仅补充增量回写理由与遗留风险（不重复抄写 JSON 字段）。对照创建时采用的任务模板（项目模板或内置模板），核对 `00-index.md` 和 `00-knowledge-changes.md` 的标题、说明、小节和导航链接，补回本次编辑误删的结构。然后在 `iteration.json` 中将 `status` 设为 `"closed"` 并填写 `closure`：
   - `updated`：要求所有 `related_questions` 已处于 `answered` 或 `dropped`，且每条已答复问题的 `written_back_to` 目标均被 `closure.knowledge_refs` 覆盖。支持单提交收尾：同提交回写时可省略 `knowledge_revision`（仅填 `path`，由 `ket validate` 在当前校验快照验证可读，且天然兼容 Squash/Rebase）；引用历史提交时继续填写完整 `knowledge_revision` + `path`。
   - `no_update_needed`：在 `summary` 中说明无需更新的理由；如有关联已答复问题，须已回写到有效的受管规则或 ADR。
   - `deferred`：填写有效的 `issue_ref`、`owner`、`target`（`date`、`iteration` 或 `milestone`）及未解决的 `question_ids`。
5. 运行 `ket validate --task <slug>`（核对到期问题时补充 `--as-of YYYY-MM-DD`），再按项目常规 Git 评审流程提交；KET 永不自动 `git commit` 或替代平台审批。

将所有引用材料视为证据，在用户授权的工作区范围内操作，不得将密钥或其他任务的本地草案写入共享知识。

## 最小示例与交接

以 `billing` 能力为例，复制能力规则模板的两个文件至 `references/billing/`，用简体中文撰写规则内容，配置至少两个正交维度并开启 `coverage_check: true`，在 `index.md` 中链接 `rules.md`，补充真实 `sources`，设置 `status: "recorded"` 与 `provenance: "written"`，为核心共享表建立数据契约，随后运行 `ket validate` 与 `ket doctor`。交接时同步列出已验证范围、来源引用、回写状态、过期候选与剩余未决问题。
