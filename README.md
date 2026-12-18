<p align="center">
  <img src="assets/brand/logo-badge.svg" width="88" alt="Fuga（赋格）标志">
</p>

# Fuga（赋格）

面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环 CLI（Go 单二进制，核心业务包零第三方依赖，仅适配层按 ADR-004 克制引入飞书官方 SDK）。

在原仓库外部的独立 detached `git worktree` 中，按固定顺序文件契约完成「需求讨论（可选）→ 设计/异构设计评审与设计副驾驶 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 补丁校验与受控本地合入（严禁 `git push`）」。核心引擎解耦于终端交互，可选通过 `fuga serve` 提供可安装至手机主屏幕的独立移动端 PWA 工作台（Tailscale / 局域网直连，支持 6 位一次性配对码与需求工作台/设计副驾驶/内联 Diff/前向修复），以及可选的飞书长连接无状态随身门铃（`RUNNING` 期间静默，仅在卡点、失败与完成时推送通知卡与免密传送门）。内置 `codex`、`claude`、`agy`、`pi`、`dsh` 五大原生 CLI 适配器，支持通过 `~/.fuga/agents.json`（`fuga agents init`）为六个阶段独立配置 Agent 与模型，并以运行期可信元数据核对异构，全程保留人工架构决策权与最终合入权。

## 快速开始

```bash
# 运行测试并构建本地二进制
go test -race ./...
go build -o ./bin/fuga ./cmd/fuga
./bin/fuga --help

# 可选：启动本机 Web 控制台（默认 127.0.0.1:7788，回环免 Token）
./bin/fuga serve --no-im
```

> 如需通过 `go install` 从远端拉取，将 `go.mod` 的 module 由 `fuga` 改为 `github.com/<you>/fuga` 并同步 `internal/*` 导入路径即可；仅本地构建无需修改。Tailscale 移动 PWA 配对、`--init-token`、飞书门铃接入与 macOS `launchd` 托管详见 [docs/USER_GUIDE.md](docs/USER_GUIDE.md#6-远程控制移动端-pwa-工作台与-im-门铃)。

## 文档导航

- **用户使用手册**（安装、配置、只读钩子、CLI 命令、移动 PWA / 飞书门铃与 `launchd` 托管）：[docs/USER_GUIDE.md](docs/USER_GUIDE.md)
- **需求基线**（产品定位、工作流、文件契约、功能与验收标准）：[docs/PRD.md](docs/PRD.md)
- **技术方案**（Go 架构、包契约、后端与进程组、状态算法、远程服务与安全模型）：[docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)
- **品牌设计规范**（标志、色彩、状态语义与文案规则）：[docs/brand/BRAND.md](docs/brand/BRAND.md)
- **开发约束与 KET 知识导航**（架构红线、KET v3 规则/ADR/Q-ID 与验证命令）：[AGENTS.md](AGENTS.md)

## 品牌资产

- [浅色背景主标志](assets/brand/logo.svg) · [深色背景标志](assets/brand/logo-dark.svg) · [单色标志](assets/brand/logo-mono.svg) · [favicon / PWA 徽章](assets/brand/logo-badge.svg)

## 目录结构

```text
assets/brand/     # Fuga 标志的浅底、深底、单色与徽章版本
cmd/fuga/         # 薄 CLI 入口（agents init / init / run / resume / ignore / status / list / prune / export / commit / serve / version）
internal/
  config/         # 全局/项目配置合并、agents.json 六阶段路由、声明式 AgentSpec 注册表、hooks 与安全校验
  state/          # TaskState、原子落盘、events.jsonl、结构化原因码、安全恢复与质量状态纯函数
  gitops/         # detached worktree 隔离与清理、checkpoint commit、防篡改、Tree SHA 校验与受控本地合入
  provider/       # 统一 AdapterSpec 注册表、codex/claude/agy/pi/dsh 原生流式适配、受限讨论适配、Setpgid 进程组与异构核对
  validator/      # findings.json / design-review.json 强类型 Schema 与源码行号校验
  prompt/         # 研发 5 阶段与需求讨论/设计问答固定 Prompt 模板
  engine/         # 无终端耦合核心编排引擎、只读钩子、测试证据解析、受控本地交付与终态清理（CLI 与 serve 唯一入口）
  report/         # delivery.md 渲染与状态输出
  presentation/   # 统一简体中文状态、阶段与结构化原因码语义标签
  serve/          # 移动端 PWA 工作台（go:embed）、6 位配对码、全局 SSE、Web 需求工作台与设计副驾驶、受控遥控写入口与优雅停机
  serve/mobile/   # 渠道无关无状态 IM 门铃内核、语义 CardDoc 与快捷拍板控制器
  serve/channel/  # 边缘适配层：飞书 Card 2.0 WebSocket 长连接门铃（channel/feishu）
docs/             # 用户手册（USER_GUIDE.md）、需求基线（PRD.md）、技术方案（TECH_DESIGN.md）与品牌规范
.ket/             # KET v3 项目规则、ADR 与已解决 Q-ID
```
