---
status: active
paths:
  - "AGENTS.md"
  - ".agents/skills/ket/**"
  - ".ket/**"
  - ".fuga.json"
  - "docs/USER_GUIDE.md"
tags:
  - ket
summary: 采用 KET v3 单文件、路径路由和固定提交上下文
---

# ADR-003：使用 KET v3 管理 Fuga 项目知识

## 决定

采用 KET v3（CLI `0.3.0`）管理 Fuga 的项目规则、ADR 和 Q-ID。本决策取代 [ADR-001](001-ket-v2-bootstrap.md)，依赖边界仍由 [ADR-002](002-edge-dependencies.md) 定义。

- 各文档用 Markdown 正文保存来源和结论，用 YAML frontmatter 声明 `status` 与 `paths`。原有能力映射迁入各规则的路径，已答复且已回写的 Q-ID 转为 `resolved`。
- 按目标文件、工作区或 Git 提交区间加载上下文。只有固定 Git 提交中的 `active` 规则和 ADR 进入权威上下文。Fuga 钩子按同一契约调用 `ket context` 和 `ket check`。
- 已完成的 v2 迭代、配对元数据与旧配置保留在迁移前提交 `f557b3792e81e3d9c0a55d99c83cd0cf5d0a468e`（如 `git show f557b379:.ket/iterations/015-readonly-hooks/00-index.md`）。实现规则复核后，以包含引擎和 CLI 改动的提交作为 `verified_at`。

## 联调验证与来源

- 维护者于 2026-12-09 要求完成 Fuga 的 KET v3 迁移，日常工作流与知识导航收口于 [AGENTS.md](../../AGENTS.md)，钩子配置与用法见 [docs/USER_GUIDE.md](../../docs/USER_GUIDE.md#与-ket-v3-联动)。
- 2026-12-09 联调验证：使用 KET v3（CLI `0.3.0`）在隔离测试仓库完成 Bug 与功能两条流程（覆盖设计后暂停恢复与定向修复），真实 `ket context` / `ket check` 退出 `0`、上下文透传生效且补丁重建通过；并以迁移后提交为 `--base` 完成 Fuga 自身自举验证，三条真实 KET 钩子均退出 `0`、补丁重建通过。
