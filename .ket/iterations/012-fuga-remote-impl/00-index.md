# 012-fuga-remote-impl

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 012-fuga-remote-impl` 可实时查看任务汇总。

## 背景与范围补充

- 依据正式需求基线 `docs/PRD_v0.2.md` 与独立技术方案 `docs/TECH_DESIGN_v0.2.md`，按 **M-A（T4.1–T4.3）→ M-B（T4.4–T4.5）→ M-C（T4.6–T4.9）** 实施 `fuga serve` 本地 Web 控制台与飞书自建应用 WebSocket 长连接双向通知/遥控。
- 保持 v0.1 `docs/TECH_DESIGN.md` 与 `docs/IMPLEMENTATION.md` 冻结不变；研发阶段不为旧版 `events.jsonl` 保留后向兼容代码。

## 实现取舍与上下文笔记

- 严格遵守 [ADR-002](../../decisions/ADR-002.md)：核心包维持纯标准库零第三方依赖，仅边缘适配子包 `internal/serve/feishu` 引入飞书官方 Go SDK（`github.com/larksuite/oapi-sdk-go/v3`）。
- 写路径复用 `internal/engine` 并按任务 `st.OrigRepo` 动态构造 `Engine`；`resume` 进程内异步执行并支持优雅停机等待子进程组清理；安全底线与逻辑游标细节见 [Q-008](../../questions/Q-008.md) 与 `docs/TECH_DESIGN_v0.2.md`。
