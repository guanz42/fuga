# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- 版本准入规则已由 [Q-004](../../questions/Q-004.md) 明确为“最低兼容基线 + 实测版本冻结”，本迭代仅把散落文档（PRD / TECH_DESIGN / IMPLEMENTATION / G0 / README）的表述与之对齐，未新增规则语义，故不新增规则条目，仅关联 `provider-governance/rules.md` 作为依据。
- “文档基线版本 ≠ 当前实测版本”是常见的漂移点：统一写成“基线（准入下限）+ 当前实测（冻结进 state.json）”可长期避免误判为不一致。

## 遗留风险与后续跟进

- `go.mod` module 仍为 `fuga`；如需 `go install` 远端拉取须改名并同步全部 `internal/*` 导入，README 已留提示，待维护者决定是否公开发布。
- `fuga serve` / IM Bot 远程控制为下一形态能力，需另立 PRD 与迭代（`011-...`），不在本迭代范围。
