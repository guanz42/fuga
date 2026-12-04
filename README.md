# Fuga（赋格）

面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环 CLI（Go 单二进制，零运行时依赖）。

通过固定顺序文件契约，在独立隔离副本中按需完成“设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 完整补丁交付”，核心引擎解耦于终端交互，预留未来手机远程控制（`fuga serve` / IM Bot）扩展位。

首版按角色接入 Codex 和 Claude Code。其他 Coding Agent 可通过适配器接入，按实际能力承担开发或只读评审。异构核对采用当次调用的模型身份。

## 文档索引

- 需求基线（已冻结，12 FR / 15 AC）：[docs/PRD.md](docs/PRD.md)
- 技术方案（Go 单二进制架构）：[docs/TECH_DESIGN.md](docs/TECH_DESIGN.md)
- 实施指南（M1–M3 共 12 个开发任务）：[docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md)
- 验证方案与底线参考（SA-01～07）：[docs/MVP0_PLAN.md](docs/MVP0_PLAN.md)
- G0 实测环境与边界归档：[docs/G0_PREFLIGHT_RECORD.md](docs/G0_PREFLIGHT_RECORD.md)
- 盲审 Prompt 基线模板：[docs/prompts/code-review.md](docs/prompts/code-review.md)
- Agent 协作开发约束：[AGENTS.md](AGENTS.md)

## 本地构建与测试

```bash
go test -race ./...
go build -o ./bin/fuga ./cmd/fuga
./bin/fuga --help
```

## 目录结构

```text
cmd/fuga/         # 薄 CLI 入口（init / run / resume / ignore / status / export）
internal/
  config/         # 配置加载与 runs_root 安全校验
  state/          # TaskState、原子落盘、events.jsonl、安全恢复与质量状态纯函数
  gitops/         # 无硬链接隔离克隆、checkpoint commit、防篡改、Tree SHA 补丁验证
  provider/       # Codex / Claude CLI 适配、Setpgid 进程组控制、异构模型核对
  validator/      # findings.json / design-review.json 强类型与源码行号校验
  prompt/         # 5 个阶段固定 Prompt 模板
  engine/         # 无终端耦合核心编排引擎（供 CLI 与未来远程控制共用）
  report/         # delivery.md 渲染与状态输出
docs/             # 冻结的需求、技术方案、实施文档、G0 归档与 Prompt 模板
scripts/g0/       # G0 阶段沉淀的前测、单样本只读盲审与 JSON 校验参考脚本
```
