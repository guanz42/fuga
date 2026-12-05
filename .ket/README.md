# KET — fuga

KET 方法版本 0.1.0

本文件是 Fuga 的 KET 项目知识导航入口；可被 Codex 自动加载的标准 Skill 位于 `.agents/skills/ket/SKILL.md`。

## 协作定位（Agent-Executed, Human-Decided）

- KET 采用 **「Agent 执行、人类拍板」** 协作模式：由 Coding Agent 负责加载上下文、运行校验、维护任务与 `.meta.json` 元数据同步、起草评审报告与知识回写；人类聚焦审阅 `02-review.md` 与拍板业务/架构决策。
- **单一真相源（SSOT）：** 结构化状态、关联列表、答复元数据与收尾引用以 `iteration.json` 及各 `.meta.json` 为唯一真相源；`00-index.md` 与 `00-knowledge-changes.md` 仅记录增量背景、权衡理由与阶段链接，避免重复抄写。随时运行 `ket task status <slug>` 查看实时汇总。

## KET Skill 与对象模板

使用已安装的 `ket` Skill 加载评审、研发和知识维护工作流。项目级约定见本仓 `AGENTS.md` 与 `ket.json` 的 `knowledge.entrypoints`。

- 用 `ket task init`、`ket question init`、`ket adr init` 创建任务、待决问题和 ADR。CLI 优先读取知识根 `templates/` 下的对应自定义模板，缺失时使用内置模板。
- 能力规则和数据契约使用知识根 `templates/` 下的项目模板，或复制 `ket` Skill 的 `assets/templates/` 中的样例。保持 Markdown 正文与同名 `.meta.json` 元数据配对。

## 文档语言约定

- 生成和维护面向团队阅读的知识文档（能力规则、待决问题、决策记录、数据契约、任务笔记）及评审前报告时，**默认使用简体中文**撰写。
- 保留 KET 协议字段名、JSON 枚举值（如 `recorded`、`written`、`oral_recorded`、`code_derived`、`ai_draft`）、命令行参数、文件路径、表名及代码标识符原样，不翻译标识符。

项目受管目录、已声明能力、关联仓库、影响规则、扫描配置与过期检查设置以 `ket.json` 为准。
