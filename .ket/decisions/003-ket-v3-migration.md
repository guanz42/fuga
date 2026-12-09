---
status: active
paths:
  - "AGENTS.md"
  - ".agents/skills/ket/**"
  - ".ket/**"
  - ".fuga.json"
  - "docs/KET.md"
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
- 已完成的 v2 迭代由原 Git 提交保留。钩子联调记录并入[交接文档](../../docs/handoff-ket-v3-integration.md)。实现规则复核后，以包含引擎和 CLI 改动的提交作为 `verified_at`。

## 来源

维护者于 2026-12-09 在开发对话中要求完成 Fuga 的 KET v3 迁移。钩子行为与验收依据见[交接文档](../../docs/handoff-ket-v3-integration.md)，日常工作流见[知识导航](../../docs/KET.md)。
