# 004-t2-3-prompt

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 004-t2-3-prompt` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 任务 **T2.3（固定 Prompt 模板）**，覆盖 `AC-04` 与 `AC-06` 输出格式契约。
- `internal/prompt` 本体零内部包依赖、零磁盘 I/O，全纯函数渲染。

## 实现取舍与上下文笔记

- 实现 `RenderDesign`、`RenderDesignReview`、`RenderDev`、`RenderCodeReview`、`RenderFix` 五个渲染函数，统一使用动态反引号围栏 `fenceBlock` 防止 diff/正文围栏逃逸。
- 评审输入结构体从类型层面隔离开发历史对话，`HandoffMD` 明确标注“仅供参考，不作为已验证事实”，`ExpectedReviewerModel` 与目标哈希精确注入输出 Schema，并由 `prompt_test.go` 联动 `internal/validator` 验证契约一致。
