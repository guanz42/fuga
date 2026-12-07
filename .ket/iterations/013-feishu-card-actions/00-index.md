# 013-feishu-card-actions

[知识变更记录](00-knowledge-changes.md) · [评审前报告](02-review.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 013-feishu-card-actions` 可实时查看任务汇总。

## 背景与范围补充

- 本迭代为阶段 3（v0.3）的首个需求与设计迭代：在 v0.2 已交付的飞书出站通知卡片与文本遥控指令基础上，评估并设计**飞书交互卡片按钮遥控**（卡片内一键触发 `Resume` / `Export` 等受控动作，减少手打文本指令）。
- 坚持 v0.1/v0.2 既有架构红线：不引入公网回调服务器（继续使用飞书 WebSocket 长连接），不绕过 `internal/engine` 状态机、`task.lock`、`process_state`、修订上限、调用预算与异构准入，核心 8 包及 `internal/serve` 继续维持 Go 标准库零第三方依赖（ADR-002）。

## 实现取舍与上下文笔记

- 阶段 1 为 KET 评审前检查与决策拍板（见 [02-review.md](02-review.md)）；待 `ai_draft` 待决项拍板并登记 `Q-ID` 后，再定稿 `docs/PRD_v0.3.md` 与 `docs/TECH_DESIGN_v0.3.md`（或进入实施迭代）。
