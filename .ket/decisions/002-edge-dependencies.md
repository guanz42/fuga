---
status: superseded
paths:
  - "go.mod"
  - "go.sum"
  - "internal/**"
  - "cmd/fuga/**"
  - "AGENTS.md"
tags:
  - dependencies
summary: "（已由 ADR-004 取代）早期边缘适配层第三方依赖边界"
---

# ADR-002: v0.2+ 边缘适配层克制引入第三方依赖与核心包零依赖边界

## 背景与来源问题

- Fuga v0.1 为确保单二进制快速交付与最小维护面，在 `AGENTS.md`、`docs/TECH_DESIGN.md` 中约定“零第三方依赖”（`go.mod` 无外部 `require`）。
- 进入 v0.2（现已归并到 [PRD](../../docs/PRD.md)）后，[Q-006](../questions/Q-006.md) 与 [Q-007](../questions/Q-007.md) 确定首版远程形态采用**飞书自建应用 + WebSocket 长连接**实现双向通知与受控遥控，避免在个人开发机上暴露公网 HTTPS 回调入口。
- Go 标准库不内置 WebSocket 客户端与 Protobuf 编解码；在边缘协议层手写 RFC 6455 与飞书私有长连接帧协议既脆弱又增加维护风险。

## 备选方案与取舍

- **方案 1（继续全局强制零第三方依赖）：** 迫使放弃飞书长连接（改为公网 HTTPS 回调或阉割飞书遥控），或手写非标 WebSocket/Protobuf 协议。前者损害个人开发机安全与易用性，后者带来高缺陷率。
- **方案 2（分层克制引入第三方依赖 — 采纳）：** 明确“零第三方依赖”为 v0.1 前期基线要求；v0.2+ 允许在**边缘适配层**（如 `internal/serve` 下的飞书长连接适配器）克制引入官方或成熟、维护活跃的第三方库，同时**核心包保持纯标准库零第三方依赖**。

## 决定与依据

- **技术决策（`written`、`accepted`）：**
  1. **核心包零第三方依赖不变**：`internal/config`、`internal/state`、`internal/gitops`、`internal/provider`、`internal/validator`、`internal/prompt`、`internal/engine`、`internal/report` 继续严格使用 Go 1.22+ 标准库，不引入第三方依赖。
  2. **边缘适配层克制准入**：仅当标准库确实缺失且自研成本/风险显著高于引入外部库时（如飞书自建应用 WebSocket 长连接 SDK/协议库），允许在边缘适配层（如 `internal/serve` 及其子包）引入第三方依赖，并通过接口隔离，不得反向泄漏到核心包。
  3. **仍禁止的重型组件不变**：继续坚持不引入数据库、常驻守护进程、桌面 GUI、自研容器沙箱、通用 Web 框架或前端 Node 运行时构建链（HTTP 服务与静态资源继续使用 `net/http` + `go:embed`）。
- **来源依据：** [Q-007](../questions/Q-007.md)（维护者 `guanz42` 于 2026-12-05 确认）。

## 受影响的场景与复核条件

- 影响 `AGENTS.md`、[PRD](../../docs/PRD.md)、[技术设计](../../docs/TECH_DESIGN.md) 及 `internal/serve` 依赖选型。
- 若未来新增其他第三方依赖（非飞书长连接相关）或拟在核心包引入外部依赖，须另行评审并更新本 ADR 或新立 ADR。
