# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- 对照 v0.1 基线代码评审 v0.2 PRD 后，识别出飞书双向遥控与零依赖/本机默认的架构冲突、`Engine` 单例与多仓库 `orig_repo` 适配问题、`ReconcileEvents` 重写与字节 offset 冲突以及本机写接口 CSRF 风险，全部通过 Q-007/Q-008/ADR-002 拍板并回写 `workflow-orchestration` 与 `task-state-recovery` 规则。
- 更新 `.ket/ket.json` 的 `impact_rules`，纳入 `docs/PRD*.md`、`docs/TECH_DESIGN*.md` 与 `internal/serve/**`，消除 `KET_IMPACT_UNMAPPED`。
- 同步更新 `AGENTS.md` 依赖克制条款，确保与 `ADR-002` 一致。

## 遗留风险与后续跟进

- 下一步立即开启迭代 `012-fuga-remote-impl`（以本次定稿提交作为 `knowledge_base_sha`），起草独立 `docs/TECH_DESIGN_v0.2.md` 并按 M-A → M-B → M-C 实施。
