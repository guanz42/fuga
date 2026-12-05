# 008-t3-2-acceptance

[知识变更记录](00-knowledge-changes.md) · [AC-01 至 AC-15 验收记录](01-acceptance.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 008-t3-2-acceptance` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` 的 T3.2。将 AC-01 至 AC-15 映射到自动化证据，并记录全仓竞态回归结果。

## 实现取舍与上下文笔记

- 确定性编排使用假 Provider，工作区隔离、补丁、进程组和 CLI 边界使用真实系统组件验证。
- 报告引用、人工处置和强制导出通过状态与原始证据一起验收。测试入口、覆盖矩阵和结果见验收笔记。
