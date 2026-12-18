---
status: active
paths:
  - "cmd/fuga/serve.go"
  - "internal/config/**"
  - "internal/serve/**"
  - "docs/TECH_DESIGN.md"
  - "docs/USER_GUIDE.md"
summary: "多 IM 移动端渠道抽象、语义卡片 IR、飞书 Card 2.0 与移动优先证据工作台"
---
# ADR-009：多 IM 移动端渠道抽象与商业级交付体验重构

## 背景

既有远程控制实现将配置、持久化路由、交互编排与飞书 Card JSON 1.0 渲染耦合在 `internal/config`、`internal/serve` 与 `internal/serve/feishu`，难以接入 Telegram、钉钉、企业微信等其他 IM 渠道；同时飞书单 `div` 文字墙卡片、缺少运行中实时脉搏、桌面风格裸表格 Web 控制台和手机端手输 Token 登录难以满足商业级移动端交付体验。

## 决定

1. **多 IM 抽象与零旧兼容架构**：
   - 全局配置升级为 `remote.channels`、`remote.discussion`、`remote.console_base_url` 与 `remote.handoff_ticket_enabled`（默认 `true`），支持 `"env:VAR_NAME"` 密钥引用；移除旧 `remote.feishu`、`FUGA_FEISHU_*` 与 `--no-feishu` 兼容层，改用 `--no-im` 与 `--channel <id>`。
   - 持久化状态 `serve-state.json` 升级至 `version: 2`（`task_routes`、`action_tokens` 与 `<channel_id>:<event_id>` 命名空间去重），讨论会话 `DiscussionOwner` 与 `RouteHash` 纳入 `ChannelID` 与 `Platform` 隔离。
2. **渠道无关移动交互内核（`internal/serve/mobile`）**：
   - 新增 `ChannelAdapter`、`ChannelCapabilities`、四段式语义视图 `CardDoc`、`ActionCodec`（状态操作 ≤ 18 字节短句柄，满足 Telegram 64B / 企微 128B 限制并防篡改）、`CapabilityAdapter`（原地两步确认与会话微向导降级）、`ChannelRouter`（多渠道路由与单渠道故障隔离）和 `InteractionController`。
   - 体验与 UX 升级：任务列表支持「全部 / 待决策 / 运行中 / 已结束」分诊筛选；快速建单采用 3 项首屏 + 高级项按需展开；陈旧卡片触发原地自愈刷新而不阻断用户；阻塞项清零后给出「立即恢复任务」无缝衔接；运行中任务按 20 秒节流刷新脱敏活动脉搏（`ActivityPulse`）。
3. **边缘渠道适配器与演进路线**：
   - 本期优先落地薄飞书适配器 `internal/serve/channel/feishu`（移除旧 `internal/serve/feishu`），全面升级至 Card JSON 2.0（双轴独立状态徽章、等待决策使用紫色、`ACCEPTED_WITH_RISKS` 使用橙色并显式列出忽略项、2 列指标栅格、折叠面板、Diff Stat 摘要），严守 [ADR-004](004-provider-dependencies-and-adapters.md) 边界（零导出第三方 SDK 类型）与 [ADR-007](007-feishu-verification-conclusion-only.md)（验证事件仅展示结论）。
   - Telegram（免公网 Long Polling）、钉钉（官方 `dingtalk-stream-sdk-go` 免公网 Stream）、企业微信（免公网群机器人 Webhook + Mobile Web 决策闭环）纳入 `remote.channels` 配置与内核能力支撑，于后续阶段实现适配器。
4. **移动优先 Web 证据工作台与短效免密跳转**：
   - 按 `docs/brand/BRAND.md` 重构 `internal/serve/web/`（零前端构建链），提供移动端状态分组任务流、4 Tab 任务详情（概览与内联阻塞忽略 / Unified Diff 审阅 / 设计与验证日志证据 / 实时 SSE 流）及上下文感知底部决策栏。
   - 新增 `/api/tasks/{id}/diff`、`/design`、`/test-log` 只读受限证据接口与 `GET /auth/handoff?t=<ticket>`（5 分钟单次消费 HMAC-SHA256 票据，保持 `SameSite=Strict` Cookie 且强制 `Cache-Control: no-store` 与 `Referrer-Policy: no-referrer`）。

## 生效

用户于 2026-12-15 确认该架构与体验方向（优先落地飞书、接受 5 分钟单次 HMAC 跳转票据、企微免公网 IP 优先、钉钉后续采用官方 SDK、移除全部历史兼容代码、并在 Phase 2 同时落地 UI 与 UX 重构）。2026-12-16，[ADR-010](010-pwa-primary-workbench-and-stateless-im-doorbell.md) 在保留本决定的多渠道 `ChannelAdapter` / `CardDoc` 抽象、飞书 Card 2.0 双轴品牌语义与 HMAC 免密跳转基础上，将需求/设计工作台升级为独立移动端 PWA 主阵地，并将 IM 侧简化为运行期静默的无状态门铃（移除 `ActionCodec` 与 `CapabilityAdapter` 微向导）。
