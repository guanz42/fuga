# 011-fuga-remote-prd

[知识变更记录](00-knowledge-changes.md)

> 结构化状态、关联能力/契约/问题与 `knowledge_base_sha` 以 `iteration.json` 为唯一真相源；运行 `ket task status 011-fuga-remote-prd` 可实时查看任务汇总。

## 背景与范围补充

- 依托 v0.1 `internal/engine` 无终端耦合与 `events.jsonl` 能力，正式确立 v0.2 远程形态需求基线 `docs/PRD_v0.2.md`（`fuga serve` 本地 Web 控制台 + 飞书自建应用 WebSocket 长连接双向通知/遥控）。
- 本轮完成需求评审与基线源码核对，并逐项拍板 [Q-006](../../questions/Q-006.md)、[Q-007](../../questions/Q-007.md)、[Q-008](../../questions/Q-008.md) 与 [ADR-002](../../decisions/ADR-002.md)。
- **不做**：本次不改 Go 代码；技术设计与实现在后续独立迭代 `012-fuga-remote-impl` 推进。

## 实现取舍与上下文笔记

- **依赖分层（ADR-002）**：核心包继续保持 Go 1.22+ 标准库零第三方依赖；边缘适配层允许克制引入飞书长连接依赖，避免个人开发机暴露公网 HTTPS 回调。
- **执行与安全底线（Q-008）**：远程 `resume` 进程内异步执行 + 按 `orig_repo` 动态构造 `Engine` + 优雅停机；本机写接口防 CSRF；非回环改用 `--token-file`（`0600`）/ `FUGA_SERVE_TOKEN`；飞书入站强制 `allowed_open_ids` 白名单 Fail-Closed + `event_id` 去重；全局凭据禁止项目 `.fuga.json` 覆盖。
- **事件模型与文档组织（Q-008）**：采用 `(task_id, transition_seq)` 逻辑游标；`state.Event` 直接新增必填 `task_status`（研发阶段不做旧格式后向兼容）；独立编写 `docs/TECH_DESIGN_v0.2.md`，保持 v0.1 设计文档冻结。
