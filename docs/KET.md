# Fuga 项目知识

Fuga 使用 KET v3（CLI `0.3.0`）。规则、ADR 和 Q-ID 位于仓库的 `.ket/`，每篇 Markdown 用 YAML frontmatter 声明状态和适用路径。项目约束见 [AGENTS.md](../AGENTS.md)，命令用法见 [KET Skill](../.agents/skills/ket/SKILL.md)。

## 开发与评审

```sh
ket version
ket context --files 'internal/engine/hooks.go,internal/state/state.go'
ket context --worktree
ket context --base BASE --head HEAD
ket check --worktree
```

`ket context` 默认从 `HEAD` 读取权威知识，也可用 `--rev SHA` 指定快照。`--include-drafts` 可预览未提交或处于 `draft` 的文档。修改规则后先运行 `ket check --worktree`，经评审并提交后再从该提交提取权威上下文。

用 `ket add rule <slug> --paths '<glob>' --draft` 和 `ket add adr <slug> --paths '<glob>' --draft` 建档。按来源确认规则或决策后改为 `active`。待确认行为用 `ket add q <slug> --paths '<glob>'` 登记，确认后把答复和回写位置保存在正文并更新为 `resolved`。规则正文和评审记录默认用简体中文。

`verified_at` 记录规则最近一次与源码核对的提交。能力规则的 `paths` 指向实现，文档与迁移沿用全局规则及适用的 ADR。运行 `ket check --strict` 检查核对点和待决问题，复核实现后再更新核对点。

## 知识导航

- [全局约束](../.ket/rules/global-conventions.md)
- [工作流编排](../.ket/rules/workflow-orchestration.md)与[远程控制](../.ket/rules/remote-control.md)
- [任务状态与恢复](../.ket/rules/task-state-recovery.md)
- [工作区完整性](../.ket/rules/workspace-integrity.md)
- [后端准入与调用预算](../.ket/rules/provider-governance.md)
- [报告校验](../.ket/rules/report-validation.md)
- [ADR](../.ket/decisions/)与 [Q-ID](../.ket/questions/)

Fuga 自身的钩子配置和使用方式见[用户指南](USER_GUIDE.md#与-ket-v3-联动)。旧迭代、配对元数据和配置可在迁移前的 Git 提交 `f557b3792e81e3d9c0a55d99c83cd0cf5d0a468e` 中查询，例如 `git show f557b379:.ket/iterations/015-readonly-hooks/00-index.md`。
