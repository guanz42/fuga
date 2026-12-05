# 009-t3-3-real-cli-smoke

[知识变更记录](00-knowledge-changes.md) · [真实双 CLI 烟雾测试记录](01-smoke.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 009-t3-3-real-cli-smoke` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` 的 T3.3。用编译后的 Fuga 分别跑一个 Bug 任务和一个启用设计评审的功能任务。

## 实现取舍与上下文笔记

- 两个样例使用真实 Codex 和 Claude Code。用独立的干净基线重建补丁，并对照各自 checkpoint 的 Tree SHA。
- 实测环境、任务状态、重建结果、耗时、用量和本机产物路径见烟雾测试笔记。
