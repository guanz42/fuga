# G0 本机前测与价值探测归档记录

**记录日期**：2026-12-03  
**阶段结论**：PF-01～PF-05 全部实测通过；S01 真实盲审格式与逻辑信号极强；用户决策跳过剩余 4 个历史样本与 G2 对照实验，直接进入 Fuga（Go CLI）实施。

## 1. 本机实测环境基线

- **OS / Git / Go**：`macOS 26.6.2` · `git version 2.50.1 (Apple Git-155)` · `go1.27.1 darwin/arm64`
- **Dev 默认后端**：`/opt/homebrew/bin/codex`（`codex-cli 0.171.0`，实际模型 `gpt-6.2-sol`，provider `openai`）
- **Review 默认后端**：`/Users/gz/.local/bin/claude`（`2.1.332 (Claude Code)`，实际路由模型 `workbuddy/deepseek-v4.1-flash[1m]`）

> 说明：以上为 G0 时点的实测快照，也是 `codex >= 0.171.0` / `claude >= 2.1.332` 准入最低基线的来源。后续本机 CLI 已升级（`codex-cli 0.174.0` / `claude 2.1.336`），T3.3 全链路烟雾即在升级后环境跑通；准入按最低基线 + 实测版本冻结，不锁死 patch（见 [Q-004](../.ket/questions/Q-004.md)）。

## 2. PF-01～PF-05 实测结果

| 编号 | 测试项 | 结论 | 关键实测事实 |
| :--- | :--- | :--- | :--- |
| **PF-01** | 双 CLI 非交互调用与异构核对 | **PASS** | `claude` (`exit=0, wall=5s`) 与 `codex` (`exit=0, wall=15s`) 均可非交互调用，底层模型明确异构。 |
| **PF-02** | 结构化输出稳定性 | **PASS (3/3)** | `codex exec -s read-only -o <file>` 连续 3 次输出全部通过 `validate_findings.py` 校验。 |
| **PF-03** | 独立副本与执行权限边界 | **PASS** | `git clone --local --no-hardlinks` 对象链接数为 `1`、`git remote -v` 为空；Codex `-s read-only` 与 Claude `--disallowedTools "Edit,Write,Bash"` 只读拦截有效；Codex `-s workspace-write` 实测沙箱范围为 `[workdir, /tmp, $TMPDIR]`，对 `/tmp` 之外的真实目录（`/Users/gz/Downloads/1/_g0_decoy.txt`）硬拦截有效。 |
| **PF-04** | 子进程退出确认 | **PASS** | 发送 `SIGTERM` 后子进程干净退出。 |
| **PF-05** | 耗时与用量可见性 | **PASS** | Claude `--output-format json` 返回精确 `total_cost_usd` 与 `usage`；Codex 返回 `tokens used`。 |

## 3. 实测锁定的工程铁律（已合入 PRD v0.1 与技术方案）

1. **禁止 `/tmp` 存任务目录**：由于 Codex `workspace-write` 默认放行 `/tmp` 和 `$TMPDIR`，任务目录必须位于 `~/.fuga/runs/<task-id>/`。
2. **禁止从 Codex stdout 直接解析 JSON**：本机 Codex 运行时会触发 `SessionStart` / `UserPromptSubmit` / `Stop` hooks 日志混入 stdout，必须始终通过 `-o <file>` 获取结构化输出。
3. **默认已验证安全角色组合**：Codex（`-s workspace-write`）担任 Dev + Claude Code（`--disallowedTools "Edit,Write,Bash"`）或 Codex（`-s read-only`）担任 Reviewer；若未来切换 Claude Code 担任可写 Dev，需单独补测一次目录写入边界。

## 4. S01 真实盲审探测摘要

- **测试对象**：`ket` 仓库 `internal/cli/context.go`（`checkpoint_sha: 6178ae48587735ae9c058984c51c132983bd0cdc`）
- **评审模型**：Codex 只读模式（`GPT-6`）
- **结果**：输出 5 条高密度逻辑问题（3 `HIGH` + 2 `MEDIUM`，零风格废话），均附跨文件行号与规范引用，且只读环境阻止了越权执行。
