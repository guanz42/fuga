# 006-t2-5-engine-resume

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 006-t2-5-engine-resume` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 最后一个任务 **T2.5（进程检查与安全恢复）**，覆盖 `AC-09` 与 `AC-10`。
- 实现 `internal/engine/resume.go` 及 `internal/engine/resume_test.go`。

## 实现取舍与上下文笔记

- `verifyAndClearProcessGuard` 先于一切状态改写执行：存活进程组（含父退子存真实 OS 孤儿进程组）、同次启动 `LAUNCHING`/`UNKNOWN`、缺失 `active_boot_id` 的历史未知状态一律返回退出码 `2` 且绝不向未确认 PGID 发信号；仅 `ESRCH` 或双侧非空且不同的 `boot_id`（确认系统重启）可清回 `IDLE` 并记录 `process_exit_verified` / `process_cleared_after_reboot` 审计事件。
- 严格遵循 `required = min(first_unfinished, earliest_invalidated)`：禁止越级 `--from`（退出码 `2`）；人工手改代码在 `review` 阶段自动递增 `Version` 并创建新 checkpoint；仅改 `test_cmd`/`test_evidence_regex` 仅重跑 `test` 且复用评审与补丁证据（0 Agent 调用）；未完成修订重试沿用当前 `Pending*Revision` 轮次但重新消耗 1 次 `AgentCallsUsed`。
