# 工作流编排（`workflow-orchestration`）

覆盖 `fuga` 的顺序阶段编排、Bug/功能模板、设计/代码双评审有界修订、人工暂停、交付导出与 CLI 退出码。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)
- [Q-001：并发 run/resume 的陈旧写锁判定与自动恢复边界](../../questions/Q-001.md)

## 代码与规格锚点

- `docs/PRD.md`：第 2、4、6 节工作流、FR/R-FR/C-FR 与 AC/R-AC/C-AC
- `docs/TECH_DESIGN.md`：第 2.3、5–8 节引擎编排、`fuga serve` 与飞书长连接/卡片回调
- `cmd/fuga/**`、`internal/engine/**`、`internal/prompt/**`、`internal/report/**`、`internal/serve/**`
