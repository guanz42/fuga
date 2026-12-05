# 002-m2-tech-design

- [M2 详细技术方案设计（T2.2–T2.5）](01-design.md)
- [M2 技术方案评审前检查报告](02-review.md)
- [知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 002-m2-tech-design` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 里程碑剩余 4 个原子任务的系统化技术方案设计：**T2.2（`internal/provider`）**、**T2.3（`internal/prompt`）**、**T2.4（`internal/engine` 双评审闭环）**与 **T2.5（`internal/engine` 进程检查与安全恢复）**（T2.1 `internal/validator` 已在 `001-t2-1-validator` 交付）。
- 2026-12-05 维护者 `guanz42` 已全部按推荐方案拍板确认评审缺口；本迭代已完成对应 `Q-ID` 沉淀与能力规则/技术文档回写并收尾，后续按 T2.2 → T2.3 → T2.4 → T2.5 拆分为独立实施迭代推进编码。

## 实现取舍与上下文笔记

- 严格遵循 `Q-001` 确认结论：`task.lock` 使用标准库非阻塞 `flock(LOCK_EX|LOCK_NB)`（永不 `unlink`、不继承给子进程），与 `state.json` 的子进程组守卫职责分层。
- 遵循克制沉淀原则：将涉及产品流转、质量判定边界与治理准入策略的 3 项拍板沉淀为 [Q-002](../../questions/Q-002.md)、[Q-003](../../questions/Q-003.md)、[Q-004](../../questions/Q-004.md)；将工程字段与接口对齐细化（`active_design_path`、`CheckReviewerModel` 精确匹配归一化 `ActualModel`）直接回写至能力规则与 `docs/TECH_DESIGN.md`。
- macOS 系统启动标识采用 `syscall.Sysctl("kern.bootsessionuuid")`，子进程输出统一绑定磁盘文件，根治管道挂死。
- 基线代码核查发现的 `internal/state/state.go:779` `InvalidateFromStage(StageTest)` 偏差已记录于 `01-design.md` §6，随 T2.4 实施迭代一并修正并补单测。
