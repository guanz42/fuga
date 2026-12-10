<p align="center">
  <img src="assets/brand/logo-badge.svg" width="88" alt="Fuga（赋格）标志">
</p>

# Fuga（赋格）

面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环 CLI（Go 单二进制，核心包零第三方依赖）。

在原仓库外部的独立隔离副本中，按固定顺序文件契约完成「设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 完整补丁交付」；核心引擎解耦于终端交互，可选通过 `fuga serve` 提供本机/局域网 Web 控制台与飞书长连接双向通知及受控遥控（`resume` / `ignore` / `export` 与状态感知交互卡片按钮）。首版默认接入 Codex（开发/设计）与 Claude Code（只读评审），以运行期实际底层模型核对异构，全程保留人工架构决策权与最终合入权。

## 快速开始

```bash
# 运行测试并构建本地二进制
go test -race ./...
go build -o ./bin/fuga ./cmd/fuga
./bin/fuga --help

# 可选：启动本机 Web 控制台（默认 127.0.0.1:7788，回环免 Token）
./bin/fuga serve --no-feishu
```

> 如需通过 `go install` 从远端拉取，将 `go.mod` 的 module 由 `fuga` 改为 `github.com/<you>/fuga` 并同步 `internal/*` 导入路径即可；仅本地构建无需修改。远程监听鉴权、飞书接入与 macOS `launchd` 托管详见 [docs/USER_GUIDE.md](docs/USER_GUIDE.md#6-远程控制web-控制台与飞书-bot)。

## 文档导航

- **用户使用手册**（安装、配置、只读钩子、CLI 命令、Web/飞书远程控制与 `launchd` 托管）：[docs/USER_GUIDE.md](docs/USER_GUIDE.md)
- **需求基线**（产品定位、工作流、文件契约、功能与验收标准）：[docs/PRD.md](docs/PRD.md)
- **技术方案**（Go 架构、包契约、后端与进程组、状态算法、远程服务与安全模型）：[docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)
- **品牌设计规范**（标志、色彩、状态语义与文案规则）：[docs/brand/BRAND.md](docs/brand/BRAND.md)
- **开发约束与 KET 知识导航**（架构红线、KET v3 规则/ADR/Q-ID 与验证命令）：[AGENTS.md](AGENTS.md)

## 品牌资产

- [浅色背景主标志](assets/brand/logo.svg) · [深色背景标志](assets/brand/logo-dark.svg) · [单色标志](assets/brand/logo-mono.svg) · [favicon / PWA 徽章](assets/brand/logo-badge.svg)

## 目录结构

```text
assets/brand/     # Fuga 标志的浅底、深底、单色与徽章版本
cmd/fuga/         # 薄 CLI 入口（init / run / resume / ignore / status / list / prune / export / serve / version）
internal/
  config/         # 配置合并、hooks 校验、runs_root 安全检查与全局远程配置隔离
  state/          # TaskState、原子落盘、events.jsonl、安全恢复与质量状态纯函数
  gitops/         # detached worktree 隔离与清理、checkpoint commit、防篡改、Tree SHA 补丁验证
  provider/       # Codex / Claude CLI 适配、Setpgid 进程组控制、异构模型核对
  validator/      # findings.json / design-review.json 强类型与源码行号校验
  prompt/         # 5 个阶段固定 Prompt 模板
  engine/         # 无终端耦合核心编排引擎、只读钩子与任务清理（CLI 与 serve 唯一入口）
  report/         # delivery.md 渲染与状态输出
  serve/          # Web 控制台、SSE 时间线、逻辑游标轮询、受控遥控写入口与优雅停机
  serve/feishu/   # 飞书自建应用 WebSocket 长连接、交互卡片按钮与白名单 Fail-Closed 指令解析
docs/             # 用户手册（USER_GUIDE.md）、需求基线（PRD.md）、技术方案（TECH_DESIGN.md）与品牌规范（brand/BRAND.md）
.ket/             # KET v3 项目规则、ADR 与已解决 Q-ID
```
