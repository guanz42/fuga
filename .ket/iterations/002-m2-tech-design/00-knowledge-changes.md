# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- **建 Q-ID 沉淀（3 项治理/产品边界权衡）：**
  - [Q-002](../../questions/Q-002.md)：明确启用设计阶段且设计评审 0 阻塞时 `fuga run` 默认自动推进 `dev`（可选 `--pause-after-design` 显式暂停），消除 PRD 流程图 D5 与 T3.3 端到端烟雾之间的交互歧义，回写至 `workflow-orchestration` 规则与 `docs/TECH_DESIGN.md`。
  - [Q-003](../../questions/Q-003.md)：明确内置 `go test` 非零用例解析三档规则（`-json`/`-v` 精确计数，普通 `go test ./...` 过滤无测试/零匹配后有通过包行记 `ExecutedConfirmed=true, ExecutedCount=null`），兼顾默认命令可用性与零用例防线，回写至 `workflow-orchestration` 规则与 `docs/TECH_DESIGN.md` §5.4。
  - [Q-004](../../questions/Q-004.md)：明确 CLI 后端准入采用最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`）+ 权限与可信元数据契约，避免常规 patch 升级误阻断，同时在元数据格式不兼容时自动 Fail-Closed，回写至 `provider-governance` 规则与 `docs/TECH_DESIGN.md` §3.1。
- **直接回写（2 项工程契约细化，不额外建单）：**
  - `active_design_path` 单一活跃设计稿路径（回写 `task-state-recovery` 规则与 `docs/TECH_DESIGN.md` §5.1）。
  - Prompt 注入冻结归一化 `ActualModel`、`validator.CheckReviewerModel` 保持精确匹配（回写 `provider-governance`、`report-validation` 规则与 `docs/TECH_DESIGN.md` §3.1）。
- **过期候选复核：** 已对照 `9404c94` 核查全部 5 份能力规则并刷新 `verified_against`（`verified_on: "2026-12-05"`）。

## 遗留风险与后续跟进

- 代码基线修正项：`internal/state/state.go:779` `InvalidateFromStage(StageTest)` 清空 `Evidence.Patch` 与 `idle-test-cmd` 规则存在偏差，且 `TaskState` 需补 `ActiveDesignPath` 字段；两项均纳入 T2.4 实施迭代一并落地并补单测。
- T2.2 实施阶段须通过真实进程组与实测 CLI 格式样本验证 Codex 运行头块与 Claude `modelUsage` 解析边界。
