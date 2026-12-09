---
name: ket
description: 在 Git 项目中按目标路径加载 KET v3 知识，检查规则、ADR 和待决问题，或将可复用的项目结论写入 .ket/。
---

# KET 项目工作流

在项目的 Git 工作树中用 `ket version` 确认使用 v3 CLI（`0.3.0`）。项目知识位于 Git 工作树根的 `.ket/`。需要指定其他工作树时使用 `--root DIR` 或 `KET_ROOT`。

## 初始化与维护

- 用户要求接入项目时运行 `ket init`。初始化会创建目录，在空规则目录生成一份草稿。现有 v2 项目需要先转换为 v3 单文件格式。
- 新建规则执行 `ket add rule <slug> --paths 'src/**' --draft`。新建 ADR 用 `ket add adr <slug> --paths 'src/**' --draft`。新建待确认问题用 `ket add q <slug> --paths 'src/**'`。
- 对可复用结论记录适用条件和可追溯来源，使用简体中文撰写本仓知识。由用户或权威来源确认后将规则或 ADR 设为 `active`。开放问题记录触发条件和待确认行为，落定后更新长期规则并将问题设为 `resolved`。
- 用 `ket ls --status open`、`ket ls --status draft` 或 `ket ls --tag TAG` 查看相关记录。

## 开发与评审

- 已知目标文件用 `ket context --files 'src/a.go,src/b.go'`。全局规则用 `ket context --files '**'`。
- 当前修改用 `ket context --worktree`。提交区间用 `ket context --base BASE --head HEAD`。用 `--rev SHA` 固定知识版本，用 `--max-bytes N` 控制输出。机器调用可加 `--json` 读取同一份 Markdown 和结构化结果。
- `AUTHORITATIVE` 仅包含固定提交中状态为 `active` 的规则和 ADR。查看建议时加 `--include-drafts`，将提交中的草稿及工作树改动作为候选证据。用 `OPEN_QUESTIONS` 定位风险，用 `Omitted (budget)` 定位需单独读取的文档。
- 变更后用 `ket check --worktree` 检查结构、过期和影响范围。复核后可更新对应规则的 `verified_at`。`ket check --strict` 将过期和开放问题升级为失败。
- Git 提交和评审走项目原有流程。
