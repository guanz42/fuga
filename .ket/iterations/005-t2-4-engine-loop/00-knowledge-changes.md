# 知识变更记录

> 收尾状态、处置方式（`closure.disposition`）、摘要与引用路径以 `iteration.json` 为唯一真相源；无需在此重复抄写 JSON 字段。

## 可复用发现与回写理由

- 完全按既有 5 份能力规则、`002-m2-tech-design` 与 Q-001..Q-004 落地，并修正了 `internal/state/state.go` `InvalidateFromStage(StageTest)` 与 `idle-test-cmd` 规则的偏差，无新增产品语义缺口。

## 遗留风险与后续跟进

- `Resume` 安全恢复、进程组存活/重启核验与多变更最早阶段校验在下一迭代 `006-t2-5-engine-resume` 落地。
