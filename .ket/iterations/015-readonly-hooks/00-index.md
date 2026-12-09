# 015-readonly-hooks

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 015-readonly-hooks` 可实时查看任务汇总。

## 背景与范围补充

- 根据本次交接实现 `hooks.pre_context` 与 `hooks.pre_code_review`。Fuga 在隔离副本内按顺序运行配置的命令，将限长输出注入 Prompt，并在交付报告链接当前 checkpoint 的评审钩子日志。

## 实现取舍与上下文笔记

- 钩子复用既有进程组登记、整组退出检查和任务锁，使用本地命令的预算口径。遇到工作区变更时，先保存差异，再恢复原本干净的快照。若钩子运行前已有人工编辑，则保留工作区并暂停。
- 项目配置以列表为单位覆盖全局钩子。完整日志写入版本目录，Prompt 只读取受字节预算限制的 UTF-8 摘要。交付报告以 checkpoint SHA 筛选钩子证据。
