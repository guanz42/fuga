# 001-t2-1-validator

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 001-t2-1-validator` 可实时查看任务汇总。

## 背景与范围补充

- 对应 `docs/IMPLEMENTATION.md` M2 首个原子任务 **T2.1（评审报告校验器）**，覆盖 `AC-06` 与 `AC-07` 中报告机器校验部分。
- 仅实现 `internal/validator` 包及单元测试，零第三方依赖，不依赖 `internal/state` 或 `internal/engine`（保持单向依赖）。

## 实现取舍与上下文笔记

- 遵循 `report-validation` 规则与 `docs/PRD.md` §4.1：按 `mode`（`code` / `design`）严格校验目标绑定（`checkpoint_sha` / `design_hash` 精确一致且禁止混用另一字段）、`reviewer_model`、`summary`、`findings` 数组、必填文本字段、严重度与状态枚举、重复 `id` 以及 `REJECTED`/`IGNORED` 必填 `reason`。
- `ExtractJSONText` 仅在整段文本以外层 Markdown 代码围栏包裹时剥离围栏，避免破坏 JSON 字段内部（如 `evidence`）包含代码块的合法 JSON。
- `code` 模式对 `location.file` 校验相对路径、词法防逃逸、符号链接防逃逸（`filepath.EvalSymlinks`）、禁止引用 `.git` 元数据、常规文件存在性及行号范围（`1..max(lines, 1)`）。
- `design` 模式禁止 `location.file` 指向代码或其他非设计文件（仅允许 `design.md` 或 `v<N>/design.md`），且要求至少提供 `section`、`paragraph` 或 `line >= 1` 之一。
- `BlockingFindingIDs()` 保留所有非 `FIXED`/非 `REJECTED` 的 `CRITICAL`/`HIGH`（包含模型在原始报告中自填 `IGNORED` 的条目），确保后续由 `state.TaskState.HasIgnoredFinding` 严格以用户 `fuga ignore` 处置为准，杜绝模型自忽略（AC-07）。
