# 工作区完整性（`workspace-integrity`）

覆盖 `runs_root` 路径红线、隔离克隆、checkpoint 快照、评审/验证前后一致性检测与 Tree SHA 补丁重建。

## 受管文档

- [能力规则](rules.md)
- [ADR-001：采用 KET v2 管理 Fuga 自举研发知识](../../decisions/ADR-001.md)

## 代码与规格锚点

- `docs/TECH_DESIGN.md`：第 4 节工作区隔离、快照与补丁验证
- `docs/IMPLEMENTATION.md`：`internal/config`、`internal/gitops` 接口契约
- `internal/config/**`、`internal/gitops/**`
