---
status: active
paths:
  - "**"
tags:
  - architecture
summary: Fuga 的依赖、隔离、恢复与交付边界
---

# Fuga 全局约束

- **依赖方向**：`cmd/fuga` 调用 `internal/serve` 和 `internal/engine`，`internal/serve` 调用 `internal/engine`，核心与通用移动层不反向依赖 `internal/serve/channel/*`。按 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md) 不限制仅用纯 Go 标准库，但禁止随意 import 第三方库；仅按需克制引入权威、轻量的第三方依赖并封装在包内，严禁向任意 `internal/*` 导出公开接口泄漏第三方类型。引擎与服务层均不读 `os.Stdin` 或调用 `os.Exit`。
- **任务隔离**：`runs_root` 位于原仓库及系统临时目录之外。使用 `git worktree add --detach` 隔离任务工作区（[ADR-005](../decisions/005-worktree-workspace-isolation.md)），子进程通过 `GIT_CONFIG_*` 环境变量禁止 `git push`，清理时同步注销 worktree。Fuga 的产物留在任务目录。
- **状态与恢复**：原子替换 `state.json` 并追加 `events.jsonl`。写操作持有任务锁。子进程独立分组，启动前登记 `LAUNCHING`，恢复前确认整组已退出。恢复取未完成与输入失效的最早阶段，修订受次数和预算约束。
- **快照与交付**：评审和验证前后核对当前快照。构建忽略规则仅豁免符合条件的未跟踪产物。补丁在独立目录重建，并核对 `git write-tree == checkpoint_tree`。分别记录任务状态和质量状态，未知用量及费用记为 `null` 或 `unknown`。
- **测试克制**：只测安全边界、状态契约与关键不变量，不测长句文案或镜像映射表。同类逻辑只在所属最底层单点覆全，上层仅做接线与协议冒烟断言。优先并入已有表驱动测试并复用夹具，主动合并或删除冗余旧测试；纯逻辑保持毫秒级，编排测试避免无必要嵌套运行真实 `go test ./...`，禁止用紧绷 `sleep` 赌调度超时。

来源见 [AGENTS.md](../../AGENTS.md)、[PRD](../../docs/PRD.md) 和[技术设计](../../docs/TECH_DESIGN.md)。
