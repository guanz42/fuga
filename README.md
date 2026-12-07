<p align="center">
  <img src="assets/brand/logo-badge.svg" width="88" alt="Fuga（赋格）标志">
</p>

# Fuga（赋格）

面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环 CLI（Go 单二进制，零运行时依赖）。

通过固定顺序文件契约，在独立隔离副本中按需完成“设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 完整补丁交付”，核心引擎解耦于终端交互。v0.2/v0.3 在保持 v0.1 CLI 与核心铁律不变的前提下交付 `fuga serve` 远程形态：本机/局域网 Web 控制台、飞书自建应用 WebSocket 长连接双向通知与受控遥控（文本指令支持 `resume` / `ignore` / `export`，飞书交互卡片内置状态感知的一键 `Resume` / `Export` 按钮）。

v0.1 首版按角色接入 Codex 和 Claude Code；其他 Coding Agent 可通过适配器接入，按实际能力承担开发或只读评审。异构核对采用当次调用的模型身份，远程遥控层不绕过核心状态机、修订上限、调用预算与异构准入。

## 文档索引

- **用户使用手册（安装、配置、CLI、Web 控制台与飞书接入）**：[docs/USER_GUIDE.md](docs/USER_GUIDE.md)
- 需求基线（核心闭环 + 远程控制台 + 飞书交互卡片按钮）：[docs/PRD.md](docs/PRD.md)
- 技术方案（Go 架构、配置与包契约、远程控制与飞书长连接）：[docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)
- macOS `launchd` 前台托管示例：[docs/LAUNCHD_EXAMPLE.md](docs/LAUNCHD_EXAMPLE.md)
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

## fuga serve（v0.2 / v0.3 远程形态）

`fuga serve` 启动一个**按需前台进程**（非内置常驻守护进程），提供**本机/局域网 Web 控制台**（任务列表/详情、`events.jsonl` SSE 时间线、评审 findings、验证与交付证据）与**飞书 Bot 双向通知/遥控**。远程写操作仅限 `resume` / `ignore` / `export`，全部复用 `internal/engine` 对应方法及 `task.lock` / `process_state` 守卫，不绕过状态机、修订上限、调用预算与异构准入；v0.3 起飞书出站通知卡片按任务状态内嵌 `Resume` / `Export`（未通过或未完成态为带飞书原生二次确认弹窗的 `强制导出 (--force)`，需填原因的 `ignore` 沿用文本指令或 Web 控制台），绑定 `(task_id, transition_seq)` 防旧卡误触并通过同一条 WebSocket 长连接回传 Toast 与原卡片状态回刷；进程退出时先停止接收请求，再取消并等待活跃 `resume` 子进程组与在途异步导出确认退出。

```bash
# 本机控制台：默认监听 127.0.0.1:7788，回环免 Token
fuga serve

# 指定监听 / runs_root；非回环监听须提供 0600 Token 文件或 FUGA_SERVE_TOKEN
fuga serve --listen 127.0.0.1:7788 --runs-root ~/.fuga/runs --token-file ~/.fuga/serve.token

# 关闭飞书出站通知与长连接，仅保留本机 Web 控制台
fuga serve --no-feishu
```

> 飞书凭据（AppID / AppSecret / 通知群 / 白名单）仅从全局 `~/.fuga/config.json` 或 `FUGA_FEISHU_*` 环境变量注入，项目级 `.fuga.json` 严禁覆盖远程配置；非回环监听缺失或不安全 Token 时以退出码 `2` 拒绝启动，手机/浏览器访问非回环控制台会自动跳转 `/login` 通过 Token 换取 `HttpOnly; SameSite=Strict` 会话 Cookie。首次配白名单时，飞书未命中白名单的消息或卡片点击会在 `fuga serve` 本地终端打印 `open_id` 与 `chat_id` 便于填入配置；启用 v0.3 卡片按钮交互须在飞书开放平台「事件与回调 → 回调配置」启用长连接回调并订阅 `card.action.trigger` 后发布应用版本。详见 [docs/PRD.md](docs/PRD.md) 与 [docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)，macOS 常驻托管见 [docs/LAUNCHD_EXAMPLE.md](docs/LAUNCHD_EXAMPLE.md)。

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
  serve/          # v0.2/v0.3 远程形态：Web 控制台、SSE 时间线、逻辑游标轮询、受控遥控写入口、异步导出跟踪与优雅停机
  serve/feishu/   # 飞书自建应用 WebSocket 长连接、交互卡片按钮与 card.action.trigger 回调、白名单 Fail-Closed 指令解析
docs/             # 用户使用手册（USER_GUIDE.md）、需求基线（PRD.md）、技术方案（TECH_DESIGN.md）与 launchd 托管示例
docs/brand/       # 品牌内核、标志规范、色彩与内容表达规则
```
