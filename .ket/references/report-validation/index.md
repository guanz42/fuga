# 评审报告校验（`report-validation`）

覆盖 `findings.json` 与 `design-review.json` 的目标绑定、结构校验、严重度与状态枚举、处置原因与代码位置核对。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)

## 代码与规格锚点

- `docs/PRD.md`：第 3.1 节评审输出契约、FR-06、AC-06/AC-07
- `docs/TECH_DESIGN.md`：第 2.3、4.3、5.4、5.5 节
- `internal/validator/**`、`internal/prompt/**`
