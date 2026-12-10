---
status: active
paths:
  - "**"
tags:
  - architecture
summary: Fuga 的依赖、隔离、恢复与交付边界
---

# Fuga 全局约束

- **依赖方向**：`cmd/fuga` 调用 `internal/serve` 和 `internal/engine`，`internal/serve` 调用 `internal/engine`。第三方依赖按 [ADR-004](../decisions/004-provider-dependencies-and-adapters.md) 克制按需引入并隔离在适配层内，不向 `engine`/`state`/`validator` 公开接口泄漏。引擎与服务层均不读 `os.Stdin` 或调用 `os.Exit`。
- **任务隔离**：`runs_root` 位于原仓库及系统临时目录之外。使用 `git clone --local --no-hardlinks`，移除 `origin`，确认对象硬链接数为 `1`。Fuga 的产物留在任务目录。
- **状态与恢复**：原子替换 `state.json` 并追加 `events.jsonl`。写操作持有任务锁。子进程独立分组，启动前登记 `LAUNCHING`，恢复前确认整组已退出。恢复取未完成与输入失效的最早阶段，修订受次数和预算约束。
- **快照与交付**：评审和验证前后核对当前快照。构建忽略规则仅豁免符合条件的未跟踪产物。补丁在独立目录重建，并核对 `git write-tree == checkpoint_tree`。分别记录任务状态和质量状态，未知用量及费用记为 `null` 或 `unknown`。

来源见 [AGENTS.md](../../AGENTS.md)、[PRD](../../docs/PRD.md) 和[技术设计](../../docs/TECH_DESIGN.md)。
