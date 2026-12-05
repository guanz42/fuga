# 003-t2-2-provider

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 003-t2-2-provider` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 任务 **T2.2（Provider 与进程组控制）**，严格按 `002-m2-tech-design` 详细方案与 [Q-004](../../questions/Q-004.md) 落地 `internal/provider`。
- 零第三方依赖，仅依赖标准库与 `internal/config`。

## 实现取舍与上下文笔记

- `process.go` 使用磁盘文件承接 stdout/stderr/stdin 与 `SysProcAttr{Setpgid: true}`，结合 macOS `kern.bootsessionuuid`，已覆盖父退子存孤儿清理、`onStart` 登记失败即时回滚及忽略 `SIGTERM` 时 `SIGKILL` 升级测试。
- `codex.go` 仅从 `OpenAI Codex v...` 首个运行头块提取 `model:` / `session id:` 并仅读取 `-o <outFile>`，屏蔽 hooks 日志与正文伪造；`claude.go` 反向扫描末行 JSON envelope 并仅在 `modelUsage` 唯一归属单一归一化模型时确认身份，未知用量/费用保持 `nil`。
