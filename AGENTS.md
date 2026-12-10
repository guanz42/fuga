# AGENTS.md — Fuga 开发约束

在 `fuga` 仓库参与开发或评审时，功能与验收以 `docs/PRD.md`、`docs/TECH_DESIGN.md` 及 `.ket/` 权威规则为准。

## 1. KET 工作流入口与知识导航

本仓库使用 KET v3（CLI `0.3.0`）管理项目规则、ADR 和 Q-ID，知识位于 `.ket/`，Skill 入口见 `.agents/skills/ket/SKILL.md`，项目自身的钩子联动见 [docs/USER_GUIDE.md](docs/USER_GUIDE.md#与-ket-v3-联动)。

- **加载上下文**：按目标文件运行 `ket context --files 'path/a.go,path/b.go'`，按工作区变更运行 `ket context --worktree`，按评审区间运行 `ket context --base BASE --head HEAD`（默认读 `HEAD` 中 `active` 文档，可用 `--rev SHA` 固定快照或 `--include-drafts` 预览草稿）。
- **维护知识**：规则、ADR 和 Q-ID 各用一篇 Markdown（简体中文），路由声明在 YAML frontmatter 的 `paths` 中；用 `ket add rule <slug> --paths '<glob>' --draft`、`ket add adr` 或 `ket add q` 建档，`ket ls` 查看记录。
- **来源与核对纪律**：以固定 Git 提交中经确认的 `active` 规则与 ADR 为权威依据。未确认项保持 `draft`，待确认行为登记为 `open` Q-ID，仅可追溯答复可转为 `resolved`。`verified_at` 记录最近一次与源码核对的提交，用 `ket check --worktree` / `ket check --strict` 校验。
- **规则索引**：[全局约束](.ket/rules/global-conventions.md) · [工作流编排](.ket/rules/workflow-orchestration.md) · [远程控制](.ket/rules/remote-control.md) · [任务状态与恢复](.ket/rules/task-state-recovery.md) · [工作区完整性](.ket/rules/workspace-integrity.md) · [后端准入与调用预算](.ket/rules/provider-governance.md) · [报告校验](.ket/rules/report-validation.md) · [ADR](.ket/decisions/) · [Q-ID](.ket/questions/)

## 2. 架构与安全红线

- **依赖克制（ADR-004）**：按需克制引入权威、轻量的第三方 Go 依赖并严格封装在适配层/子包内（如 `internal/serve/feishu`、`internal/provider`），严禁将第三方类型泄漏至 `internal/engine`/`internal/state`/`internal/validator` 公开接口；仍严禁引入数据库、常驻守护进程、桌面 GUI、自研沙箱、通用动态 DAG 或前端构建链。项目级 `.fuga.json` 严禁声明 `remote` 或 `dev_provider.command` / `review_provider.command`（仅全局 `~/.fuga/config.json` 可配）。
- **单向依赖与无终端耦合**：`cmd/fuga` → `{internal/serve, internal/engine}`，`internal/serve` → `internal/engine` → `{config, state, gitops, provider, validator, prompt, report}`；`internal/engine` 严禁反向依赖 `internal/serve`，二者均严禁读取 `os.Stdin` 或调用 `os.Exit`。
- **隔离与路径底线**：`runs_root` 默认 `~/.fuga/runs`，强制拒绝 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库内部；任务工作区与补丁验证区使用 `git worktree add --detach`（ADR-005），所有子进程注入 `GIT_CONFIG_*` 环境变量禁止 `git push`，`prune` 与失败回滚同步清理 worktree 记录。
- **状态、锁与进程组**：`state.json` 走 `.tmp → Sync → os.Rename` 原子落盘并同步追加 `events.jsonl`；写入命令持有 `<task-dir>/task.lock` 非阻塞 `flock`；子进程必须 `Setpgid: true` 并在启动前登记 `LAUNCHING`，恢复前确认整组已退出。
- **闭环与证据诚实**：设计/代码修订均受 `revision_count < max_revisions`（默认 `< 2`）与调用预算约束；`resume` 取未完成与输入失效的最早阶段；评审与验证前后核对一致性（`ignore_build_globs` 仅豁免 `??` 未跟踪产物）；补丁须在独立 `verify-tmp/` 验证 `git write-tree == checkpoint_tree`；`task_status` 与 `quality_status` 严格分离，未知用量/费用记 `null`/`unknown`。

## 3. 测试纪律与验证命令

- **测试克制**：聚焦契约与安全不变量而非文案细节；同类逻辑在最底层单点覆全、上层只做接线冒烟；优先并入已有表驱动测试并复用夹具，主动清理冗余测试；纯逻辑毫秒级，编排测试避免无必要嵌套跑真实 `go test ./...`，禁用紧绷 `sleep` 赌调度超时。
- **验证命令**：改动 Go 代码时运行 `go vet ./...` 与 `go test -race ./...`；改动 `.ket/` 时运行 `ket check --worktree`。
