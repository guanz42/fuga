# AGENTS.md — Fuga 开发约束

在 `fuga` 仓库参与开发或评审时，功能与验收以 `docs/PRD.md`、`docs/TECH_DESIGN.md`、`docs/IMPLEMENTATION.md`（v0.1 基线）、`docs/PRD_v0.2.md`、`docs/TECH_DESIGN_v0.2.md`（v0.2 远程形态）及 `.ket/` 权威规则为准。

## 1. KET 工作流入口

本仓库使用 KET v2（`schema_version: 2`）管理能力规则、待决问题（`Q-ID`）、ADR 与迭代上下文（配置见 `.ket/ket.json`，导航见 `.ket/README.md`；Codex 入口为 `.agents/skills/ket/SKILL.md`）。

- **按场景加载 Skill**：评审读 `.agents/skills/ket/references/review.md`；研发与缺口跟踪读 `.agents/skills/ket/references/development.md`；知识回写与收尾读 `.agents/skills/ket/references/knowledge.md`。
- **迭代命名**：新建迭代统一使用 `NNN-<主题>`（`001–999`，如 `002-t2-2-provider`），通过 `ket task init <NNN-slug>` 创建并用 `ket context --task <NNN-slug> --format markdown` 加载上下文。
- **来源纪律**：仅以 `recorded`（`written`/`oral_recorded`）规则和已采纳 ADR 为权威依据；AI 新提出的缺口必须标为 `ai_draft`，不得伪造正式产品答复。

## 2. 架构与安全红线

- **依赖克制（ADR-002）**：核心包（`internal/{config,state,gitops,provider,validator,prompt,engine,report}`）严守 Go 1.22+ 标准库零第三方依赖；边缘适配层（如 `internal/serve` 飞书长连接）在标准库缺失时可克制引入官方/成熟依赖；仍严禁引入数据库、常驻守护进程、桌面 GUI、自研沙箱或通用动态 DAG。
- **单向依赖与无终端耦合**：`cmd/fuga` → `{internal/serve, internal/engine}`，`internal/serve` → `internal/engine` → `{config, state, gitops, provider, validator, prompt, report}`；`internal/engine` 严禁反向依赖 `internal/serve`，二者均严禁读取 `os.Stdin` 或调用 `os.Exit`。
- **隔离与路径底线**：`runs_root` 默认 `~/.fuga/runs`，强制拒绝 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库内部；隔离副本须 `git clone --local --no-hardlinks`、移除 `origin` 并校验对象硬链接数为 `1`。
- **状态、锁与进程组**：`state.json` 走 `.tmp → Sync → os.Rename` 原子落盘并同步追加 `events.jsonl`；写入命令持有 `<task-dir>/task.lock` 非阻塞 `flock`；子进程必须 `Setpgid: true` 并在启动前登记 `LAUNCHING`，恢复前确认整组已退出。
- **闭环与证据诚实**：设计/代码修订均受 `revision_count < max_revisions`（默认 `< 2`）与调用预算约束；`resume` 取未完成与输入失效的最早阶段；评审与验证前后核对一致性（`ignore_build_globs` 仅豁免 `??` 未跟踪产物）；补丁须在独立 `verify-tmp/` 验证 `git write-tree == checkpoint_tree`；`task_status` 与 `quality_status` 严格分离，未知用量/费用记 `null`/`unknown`。

## 3. 验证命令

- 改动 Go 代码时运行 `go vet ./...` 与 `go test -race ./...`；改动 `.ket/` 时运行 `ket validate`。
