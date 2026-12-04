# 任务状态与安全恢复（`task-state-recovery`）

覆盖 `TaskState` 生命周期与质量状态、`state.json` 原子持久化、`events.jsonl` 追加、输入哈希失效与 `resume` 最早阶段计算。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)

## 代码与规格锚点

- `docs/TECH_DESIGN.md`：第 5 节状态数据模型、事件流与核心算法
- `docs/IMPLEMENTATION.md`：`internal/state` 接口契约
- `internal/state/**`、`internal/engine/**`
