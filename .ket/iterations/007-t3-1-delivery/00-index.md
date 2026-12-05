# 007-t3-1-delivery

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 007-t3-1-delivery` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` 的 T3.1。接通六个 Fuga 子命令，实现人工处置、状态查询和离线交付。

## 实现取舍与上下文笔记

- 人工处置绑定评审阶段、目标哈希、报告尝试和 Finding ID。所有阻塞项处置完毕后可继续必要阶段。
- `status` 读取原子状态和已归档报告。`ignore` 与 `export` 使用任务写锁和进程守卫。
- 正常工作流和显式导出均生成 `delivery.md`。先在独立验证区核对重建 Tree SHA，再发布 `candidate.patch`。交付报告保留原始验证日志、忽略项、各次尝试和未知用量。
