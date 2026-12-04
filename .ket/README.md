# KET — fuga

KET 方法版本 0.1.0

本文件是 Fuga 的 KET 项目知识导航入口；可被 Codex 自动加载的标准 Skill 位于 `.agents/skills/ket/SKILL.md`。

## 协作定位（Agent-Executed, Human-Decided）

- KET 采用 **「Agent 执行、人类拍板」** 协作模式：由 Coding Agent 负责加载上下文、运行校验、维护任务与 `.meta.json` 元数据同步、起草评审报告与知识回写；人类聚焦审阅 `02-review.md` 与拍板业务/架构决策。
- **单一真相源（SSOT）：** 结构化状态、关联列表、答复元数据与收尾引用以 `iteration.json` 及各 `.meta.json` 为唯一真相源；`00-index.md` 与 `00-knowledge-changes.md` 仅记录增量背景、权衡理由与阶段链接，避免重复抄写。随时运行 `ket task status <slug>` 查看实时汇总。

## 内置 Skill

- [Knowledge Skill](skills/knowledge/SKILL.md)：负责可追溯知识建库、能力规则/数据契约/ADR 维护（含克制沉淀原则）、答复回写、过期检查与单提交任务收尾（`ket adr init`、`ket validate`、`ket doctor`、`ket stale`）。
- [Development Skill](skills/development/SKILL.md)：负责加载任务上下文、查看实时任务进度、快速检索/脚手架登记 `Q-ID` 缺口、记录先行假设与 PR 引用、核对真实答复并衔接知识收尾（`ket task init`、`ket task status`、`ket question init`、`ket context`、`ket validate`）。
- [Review Skill](skills/review/SKILL.md)：负责评审前检查（`ket context`、`ket validate --as-of`、`ket scan --runtime-only`、`ket impact`）、基线代码与 DDL 核对、P1–P4 失效模式探针、结构化评审报告、`ai_draft` 标记与责任归属。

## 对象模板与受控脚手架

新建知识对象时，优先使用只增不改脚手架命令（`ket task init`、`ket question init`、`ket adr init`，均优先读取知识根目录 `templates/` 自定义模板）或从 `templates/` 复制对应模板，保持 `.md` 正文与 `.meta.json` 元数据同名配对：

- 能力规则：`templates/rules/rules.md` 与 `templates/rules/rules.meta.json`
- 待决问题：`templates/question/Q-000.md` 与 `templates/question/Q-000.meta.json`（`ket question init`）
- 决策记录（ADR）：`templates/decision/ADR-001.md` 与 `templates/decision/ADR-001.meta.json`（`ket adr init`）
- 数据契约（`data_table`）：`templates/contract/contract-id.md` 与 `templates/contract/contract-id.meta.json`
- 任务工作区：`templates/task/00-index.md`、`templates/task/00-knowledge-changes.md` 与 `templates/task/iteration.json`（`ket task init`）

## 文档语言约定

- 生成和维护面向团队阅读的知识文档（能力规则、待决问题、决策记录、数据契约、任务笔记）及评审前报告时，**默认使用简体中文**撰写。
- 保留 KET 协议字段名、JSON 枚举值（如 `recorded`、`written`、`oral_recorded`、`code_derived`、`ai_draft`）、命令行参数、文件路径、表名及代码标识符原样，不翻译标识符。

项目受管目录、已声明能力、关联仓库、影响规则、扫描配置与过期检查设置以 `ket.json` 为准。
