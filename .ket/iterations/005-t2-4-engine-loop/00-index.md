# 005-t2-4-engine-loop

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 005-t2-4-engine-loop` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 任务 **T2.4（顺序编排双闭环）**，并同步落地 `002-m2-tech-design` 识别的 `internal/state` 两处最小衔接（`ActiveDesignPath`、`PauseAfterDesign`、`InvalidateFromStage(StageTest)` 保留有效补丁）与 `internal/gitops` 辅助查询函数（`DiffRange`/`DiffWorkingTree`/`WorkspaceSnapshot`）。
- 严格遵循无终端耦合（零 `os.Stdin`/`os.Exit`）与零第三方依赖约束。

## 实现取舍与上下文笔记

- `lock.go` 按 [Q-001](../../questions/Q-001.md) 使用 `syscall.Flock(fd, LOCK_EX|LOCK_NB)` 独占写锁，永不 `unlink`，锁冲突 Fail-Closed 且字节零改动 `state.json`/`events.jsonl`。
- `workflow.go` 完整落地 Bug / Feature 双模板、双模型预检冻结与每次调用身份复核（漂移自动隔离并还原）、双向防篡改、`max_revisions` 与共享 `max_agent_calls` 预占预算（启动前原子落盘 `LAUNCHING` + 轮次分配）、同快照验证前后一致性（已跟踪 `dist/*` 零豁免且保留差异不 reset）与 [Q-003](../../questions/Q-003.md) 三档 `go test` / `pytest` / `jest` / `vitest` / 自定义正则解析器。
- 按 [Q-002](../../questions/Q-002.md)：设计评审 0 阻塞默认自动推进 `dev`，仅当 `PauseAfterDesign=true` 时主动暂停 `WAITING_USER` 且提前返回不触发补丁导出。
