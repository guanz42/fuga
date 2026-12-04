# AGENTS.md — Fuga 开发约束

在 `fuga` 仓库中参与开发或评审的 Coding Agent 必须遵守以下铁律，所有功能与验收以 `docs/PRD.md`、`docs/TECH_DESIGN.md`、`docs/IMPLEMENTATION.md` 为唯一准绳。

## 1. 架构红线
- **零第三方依赖起步**：优先使用 Go 1.22+ 标准库，不引入重型 CLI/ORM/工作流框架。
- **单向依赖**：`cmd/fuga` → `internal/engine` → `{config, state, gitops, provider, validator, prompt, report}`，禁止循环依赖。
- **核心引擎无终端耦合**：`internal/engine` 严禁读取 `os.Stdin` 或调用 `os.Exit`；所有状态变更同步追加至 `events.jsonl`。
- **不做范围外特性**：不引入数据库、常驻守护进程、桌面 GUI、自研沙箱或通用动态 DAG。

## 2. 安全与正确性底线
- **禁止 `/tmp` 存任务目录**：`runs_root` 默认 `~/.fuga/runs`，初始化时强制拒绝位于 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库内部的目录（防止 Codex `workspace-write` 跨任务越权）。
- **独立副本规范**：必须 `git clone --local --no-hardlinks` + `git remote remove origin`，校验对象硬链接数为 `1`。
- **原子落盘**：`state.json` 必须走 `.tmp` → `Sync` → `os.Rename`。
- **进程组清理与启动窗口保护**：所有外部 CLI 调用前先持久化 `process_state=LAUNCHING`，启动必须 `SysProcAttr{Setpgid: true}`，登记 `active_pid`/`active_pgid` 失败立即清理进程组；超时或中断使用 `syscall.Kill(-pgid, SIGTERM/SIGKILL)` 清理整棵进程树；`resume` 前必须确认 `process_state` 非未知且 `active_pgid` 整组已退出（含父进程已退但组内子进程存活）。
- **严格修订上限**：设计与代码自动修订均判断 `revision_count < max_revisions`（默认 `< 2`），满 2 轮仍有阻塞项立即暂停为 `WAITING_USER`，绝不执行第 3 轮。
- **安全恢复不越过未完成阶段**：`task.md` 的目标/验收正文哈希（`task_spec_hash`）与验证命令哈希（`test_cmd_hash`）分开计算；`resume` 起点取“首个尚未完成的必要阶段”与“输入变化使之失效的最早阶段”两者中的较早者。
- **双向防篡改与前后一致性**：设计评审前后校验 `design.md` 哈希；代码评审与工程验证前后均校验正式候选工作区一致性，`ignore_build_globs` 仅豁免未跟踪构建产物（`??`），已跟踪文件或索引变化始终判失效。
- **补丁完整重建**：在独立 `verify-tmp/` 检出干净基线执行 `git apply --index candidate.patch`，比对 `git write-tree` 与 `checkpoint_tree` 完全一致才算通过。
- **状态与证据诚实**：`task_status` 与 `quality_status`（`PENDING / PASSED / ACCEPTED_WITH_RISKS / FAILED`）严格分离；`PASSED` 要求当前快照的必要评审、非零真实用例验证与补丁重建证据齐全；未知用量/费用记 `null`/`unknown`，绝不填 `0`。

## 3. 提交前必跑
```bash
go test -race ./...
go vet ./...
```
