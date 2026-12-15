---
status: active
paths:
  - "go.mod"
  - "go.sum"
  - "internal/provider/**"
  - "internal/config/**"
  - "AGENTS.md"
tags:
  - dependencies
  - provider-governance
summary: "不限制仅用 Go 标准库，禁止随意引入第三方依赖并严守公开接口隔离与项目级配置安全边界"
---

# ADR-004：克制按需第三方依赖准入与多 Agent 流式适配架构

## 背景

- [ADR-002](002-edge-dependencies.md) 仅允许边缘适配层（如 `internal/serve/feishu`）引入第三方库，核心包继续要求绝对零第三方依赖。
- 随着 Fuga 扩展接入更多 Coding Agent（`codex`、`claude`、`agy`、`pi`、`dsh` 等）及未来可能的协议客户端（如 ACP），绝对“零第三方依赖”不再作为硬性约束，应转为务实的**克制按需准入**。
- 同时，接入更多原生 CLI 与可选自定义可执行路径后，必须守住项目级 `.fuga.json` 防任意命令执行（RCE）的安全边界。

## 决定

本决策取代 [ADR-002](002-edge-dependencies.md) 中“核心包绝对零第三方依赖”条款，确立以下长期原则：

1. **克制按需第三方依赖准入（不限制仅用标准库，但禁止随意 import）**：
   - 仓库不强制“仅限纯 Go 标准库”。任何包在确有实际收益时均可按需引入权威、维护活跃、开源协议兼容（MIT/Apache-2.0/BSD）且传递依赖轻量的第三方 Go 库；反对为了引入而引入或随意 import 不成熟/重型依赖，标准库已足够清晰可靠时优先使用标准库。
   - **封装与隔离边界不变**：第三方库类型严禁泄漏至任意 `internal/*` 包的导出公开接口（由 `internal/serve/boundary_test.go` 自动化检查），须封装在内部实现或适配层中。
   - **重型组件红线不变**：继续严禁引入数据库、常驻守护进程、桌面 GUI、自研容器沙箱、通用 Web 框架或前端 Node 构建链，维持单二进制 `go build` 交付。
2. **多 Agent 原生流式接入架构**：
   - `codex`、`claude`、`agy`、`pi`、`dsh` 统一作为一等公民原生薄适配器注册在 `internal/provider`，共享 File-Backed 进程组增量行流式底座（`StreamEvent` + `stream.jsonl`），暂不实现 ACP 接入。
   - 全部适配器继续严格执行 `Setpgid: true` 进程组隔离、可信运行时模型身份提取与异构准入（拿不到可信实际模型时 Fail-Closed，未知费用/用量记 `null`）。
3. **项目级配置安全红线（防恶意仓库 RCE）**：
   - `ProviderConfig.Command`（自定义可执行路径与固定参数）仅允许在全局 `~/.fuga/config.json` 中配置；项目级 `<repo>/.fuga.json` 严禁声明 `dev_provider.command` 或 `review_provider.command`（大小写不敏感拦截），与 `remote` 凭据隔离原则一致。

## 来源与验证

- 维护者于 2026-12-10 批准修订版 Fuga Agent 接入改进方案，并于本机完成 `agy` (`1.5.25`)、`pi` (`1.6.1`)、`dsh` (`0.2.2-rc.5`) 与 `claude --output-format stream-json --verbose` 只读探针验证。
