# 010-v0-1-release-polish

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 010-v0-1-release-polish` 可实时查看任务汇总。

## 背景与范围补充

- `docs/IMPLEMENTATION.md` 的 M1–M3 共 12 个原子任务已全部收尾（对应迭代 001–009 均为 `closed`）。本迭代处理 v0.1 发布前的两项收尾工作，不属于原 12 任务范围：
  1. `internal/report` 是唯一无测试文件的包，补最小单测；
  2. 文档中的 CLI 版本表述与实际实测环境存在漂移，按 [Q-004](../../questions/Q-004.md) 已采纳口径对齐。
- 本次不做：`fuga serve` / IM Bot 远程控制等下一形态能力（需另立 PRD 与迭代），以及 `go.mod` module 路径改名（取决于是否公开发布，本次仅在 README 留提示）。

## 实现取舍与上下文笔记

- **report 补测**：新增 `internal/report/report_test.go`，覆盖 `Status` 的阻塞/忽略处置渲染与过期评审屏蔽，以及 `WriteDelivery` 在已知费用 + 未知 token 混合时的 `unknown` 聚合诚实性（绝不把 `nil` 当 0）、PASSED/FAILED 分支、空改动占位与路径越权拒绝。
- **版本口径**：准入始终是“最低兼容基线 `codex >= 0.171.0` / `claude >= 2.1.332` + 实测版本冻结”，G0 记录保留为历史快照并加注说明；当前实测与 T3.3 烟雾为 `0.174.0` / `2.1.336`。改动仅涉及文案，不改代码行为。
- 验证：`go vet ./...` 无告警；`go test -race ./...` 9 包全绿（含新增 report 包）；`ket validate` 0 error / 0 warning。
