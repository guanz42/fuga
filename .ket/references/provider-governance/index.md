# 后端治理（`provider-governance`）

覆盖 Codex/Claude 适配器、模型身份准入与复核、进程组生命周期、角色能力匹配与 Agent 调用预算。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)

## 代码与规格锚点

- `docs/TECH_DESIGN.md`：第 3 节后端 CLI 接入契约与进程组生命周期
- `docs/IMPLEMENTATION.md`：`internal/provider` 接口契约
- `docs/G0_PREFLIGHT_RECORD.md`：本机双后端实测结论
- `internal/provider/**`、`scripts/g0/**`
