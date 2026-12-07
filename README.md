<p align="center">
  <img src="assets/brand/logo-badge.svg" width="88" alt="Fuga（赋格）标志">
</p>

# Fuga（赋格）

面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环 CLI（Go 单二进制，零运行时依赖）。

通过固定顺序文件契约，在独立隔离副本中按需完成“设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 完整补丁交付”，核心引擎解耦于终端交互。v0.2 在保持 v0.1 CLI 与核心铁律不变的前提下交付 `fuga serve` 远程形态：本机 Web 控制台 + 飞书 Bot 双向通知与受控遥控写操作（仅限 `resume` / `ignore` / `export`）。

v0.1 首版按角色接入 Codex 和 Claude Code；其他 Coding Agent 可通过适配器接入，按实际能力承担开发或只读评审。异构核对采用当次调用的模型身份，远程遥控层不绕过核心状态机、修订上限、调用预算与异构准入。

## 文档索引

- v0.1 需求基线（已冻结，12 FR / 15 AC）：[docs/PRD.md](docs/PRD.md)
- v0.1 技术方案（Go 单二进制架构）：[docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)
- v0.1 实施指南（M1–M3 共 12 个开发任务）：[docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md)
- v0.2 需求基线（Fuga Remote 远程控制与通知形态）：[docs/PRD_v0.2.md](docs/PRD_v0.2.md)
- v0.2 技术方案（`fuga serve` + 飞书长连接架构）：[docs/TECH_DESIGN_v0.2.md](docs/TECH_DESIGN_v0.2.md)
- v0.3 需求基线（飞书交互卡片按钮遥控）：[docs/PRD_v0.3.md](docs/PRD_v0.3.md)
- v0.3 技术方案（卡片交互回调与 3s 异步兜底）：[docs/TECH_DESIGN_v0.3.md](docs/TECH_DESIGN_v0.3.md)
- v0.2 macOS `launchd` 前台托管示例：[docs/LAUNCHD_EXAMPLE.md](docs/LAUNCHD_EXAMPLE.md)
- 验证方案与底线参考（SA-01～07）：[docs/MVP0_PLAN.md](docs/MVP0_PLAN.md)
- G0 实测环境与边界归档：[docs/G0_PREFLIGHT_RECORD.md](docs/G0_PREFLIGHT_RECORD.md)
- 盲审 Prompt 基线模板：[docs/prompts/code-review.md](docs/prompts/code-review.md)
- 品牌设计规范：[docs/brand/BRAND.md](docs/brand/BRAND.md)
- Agent 协作开发约束：[AGENTS.md](AGENTS.md)
- 研发知识与任务上下文（KET v2）：[.ket/README.md](.ket/README.md)

## 品牌资产

- [浅色背景主标志](assets/brand/logo.svg)
- [深色背景标志](assets/brand/logo-dark.svg)
- [单色标志](assets/brand/logo-mono.svg)
- [favicon / PWA 徽章](assets/brand/logo-badge.svg)

## 本地构建与测试

```bash
go test -race ./...
go build -o ./bin/fuga ./cmd/fuga
./bin/fuga --help
```

> 如需通过 `go install` 从远端拉取，将 `go.mod` 的 module 由 `fuga` 改为 `github.com/<you>/fuga` 并同步 `internal/*` 导入路径即可；仅本地构建无需修改。

## fuga serve（v0.2 远程形态）

`fuga serve` 启动一个**按需前台进程**（非内置常驻守护进程），提供**本机只读 Web 控制台**（任务列表/详情、`events.jsonl` SSE 时间线、评审 findings、验证与交付证据）与**飞书 Bot 双向通知/遥控**。远程写操作仅限 `resume` / `ignore` / `export`，全部复用 `internal/engine` 对应方法及 `task.lock` / `process_state` 守卫，不绕过状态机、修订上限、调用预算与异构准入；进程退出时先停止接收请求，再取消并等待活跃 `resume` 子进程组确认退出。

```bash
# 本机控制台：默认监听 127.0.0.1:7788，回环免 Token
fuga serve

# 指定监听 / runs_root；非回环监听须提供 0600 Token 文件或 FUGA_SERVE_TOKEN
fuga serve --listen 127.0.0.1:7788 --runs-root ~/.fuga/runs --token-file ~/.fuga/serve.token

# 关闭飞书出站通知与长连接，仅保留本机 Web 控制台
fuga serve --no-feishu
```

> 飞书凭据（AppID / AppSecret / 通知群 / 白名单）仅从全局 `~/.fuga/config.json` 或 `FUGA_FEISHU_*` 环境变量注入，项目级 `.fuga.json` 严禁覆盖远程配置；非回环监听缺失或不安全 Token 时以退出码 `2` 拒绝启动，手机/浏览器访问非回环控制台会自动跳转 `/login` 通过 Token 换取 `HttpOnly; SameSite=Strict` 会话 Cookie。首次配白名单时，飞书未命中白名单的消息会在 `fuga serve` 本地终端打印 `open_id` 与 `chat_id` 便于填入配置。详见 [docs/PRD_v0.2.md](docs/PRD_v0.2.md)、[docs/TECH_DESIGN_v0.2.md](docs/TECH_DESIGN_v0.2.md)，macOS 常驻托管见 [docs/LAUNCHD_EXAMPLE.md](docs/LAUNCHD_EXAMPLE.md)。

## 目录结构

```text
assets/brand/     # Fuga 标志的浅底、深底、单色与徽章版本
cmd/fuga/         # 薄 CLI 入口（init / run / resume / ignore / status / export / serve）
internal/
  config/         # 配置加载与 runs_root 安全校验
  state/          # TaskState、原子落盘、events.jsonl、安全恢复与质量状态纯函数
  gitops/         # 无硬链接隔离克隆、checkpoint commit、防篡改、Tree SHA 补丁验证
  provider/       # Codex / Claude CLI 适配、Setpgid 进程组控制、异构模型核对
  validator/      # findings.json / design-review.json 强类型与源码行号校验
  prompt/         # 5 个阶段固定 Prompt 模板
  engine/         # 无终端耦合核心编排引擎（供 CLI 与 fuga serve 共用的唯一状态机入口）
  report/         # delivery.md 渲染与状态输出
  serve/          # v0.2 远程形态：本机 Web 控制台、SSE 时间线、逻辑游标轮询、受控遥控写入口与优雅停机
  serve/feishu/   # 飞书自建应用 WebSocket 长连接、卡片推送与白名单 Fail-Closed 指令解析
docs/             # 冻结的 v0.1 需求/技术/实施文档、v0.2 远程形态 PRD/TECH_DESIGN、G0 归档与 Prompt 模板
docs/brand/       # 品牌内核、标志规范、色彩与内容表达规则
scripts/g0/       # G0 阶段沉淀的前测、单样本只读盲审与 JSON 校验参考脚本
```
