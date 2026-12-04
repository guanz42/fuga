# 工作流编排（`workflow-orchestration`）

覆盖 `fuga` 的顺序阶段编排、Bug/功能模板、设计/代码双评审有界修订、人工暂停、交付导出与 CLI 退出码。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)
- [Q-001：并发 run/resume 的陈旧写锁判定与自动恢复边界](../../questions/Q-001.md)

## 代码与规格锚点

- `docs/PRD.md`：第 3 节工作流、FR-02/FR-07/FR-09、AC-03/AC-08/AC-11
- `docs/TECH_DESIGN.md`：第 5 节状态模型与修订上限
- `docs/IMPLEMENTATION.md`：`internal/engine` 接口契约
- `cmd/fuga/**`、`internal/engine/**`、`internal/prompt/**`、`internal/report/**`
