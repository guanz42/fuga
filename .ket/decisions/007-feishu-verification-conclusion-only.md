---
status: active
paths:
  - "internal/serve/**"
  - "docs/PRD.md"
  - "docs/TECH_DESIGN.md"
  - "docs/USER_GUIDE.md"
summary: "飞书工程验证通知只展示结论"
---
# ADR-007：飞书工程验证通知只展示结论

## 背景

手机端用任务状态、质量结论和工程验证结论决定下一步操作。验证日志、用例统计和工作区差异由控制台及本地产物提供。事件原始摘要可能含有这类细节。

## 决定

- 仅替换 [ADR-006](006-local-merge-commit-and-progress-cards.md) 决定 3 中验证事件的截断原始摘要要求。适用范围为 `stage=test`（排除 `card_action`）的 Watcher 事件、`verification_failed` 和 `verification_tamper` 事件，以及带 `verification_*` 原因码的事件。主进度卡回刷与独立告警卡共用规则。
- 使用固定中文诊断区分缺少命令、执行失败、未确认测试执行、验证前或期间工作区不一致和取消。原因码为空或无法识别时按事件类型回退。无法区分失败和未确认执行的旧 `verification_failed` 使用通用诊断。其他无法识别的验证事件引导查看验证证据。各诊断均不读取原始 `Summary`。
- 非验证事件继续展示截断后的 `Summary`。完成卡从当前验证证据或该条完成事件自身的状态与质量事实取得验证结论。原始事件摘要、日志和交付报告继续供控制台及本机查阅。

## 来源与生效

维护者于 2026-12-14 确认 [Q-010](../questions/Q-010.md)，本 ADR 与修订后的[远程控制规则](../rules/remote-control.md)及飞书卡片渲染实现同步生效。来源为任务 `fuga-20261211-074425` 的已评审设计（D-001）。
