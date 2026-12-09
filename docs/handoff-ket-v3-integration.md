# Handoff: Fuga 配合 KET v3 与日常体验精简改造指南

**目标仓库**：`/Users/gz/workspace/fuga`

**背景**：`fuga` 核心引擎与状态机设计已非常克制，无需大改；本次改造聚焦打通与 `ket` v3 的上下文闭环，并补齐本地 CLI 最高频的 2 个体验缺口。

## 架构红线提醒（严格遵守 `AGENTS.md`）

- 核心包（`internal/{config,state,gitops,provider,validator,prompt,engine,report}`）与 `internal/serve` 严守 Go 1.22+ 标准库零第三方依赖。
- 保持单向依赖：`cmd/fuga` → `{internal/serve, internal/engine}`，`internal/engine` 严禁读取 `os.Stdin` 或调用 `os.Exit`。
- 状态持久化必须走 `state.SaveAtomic` + `state.AppendEvent`；不破坏现有 `task.lock`、进程组安全守卫与异构准入逻辑。

## 1. 改造项清单（按优先级排序）

### 改动 1（P0）：打通 `pre_context` 钩子的全阶段透传与持久化

**现状问题**：
- `internal/engine/workflow.go` 中，`pre_context` 仅在 `revRound == 0` 运行一次；启用 `--design` 时只在 `runDesignStage` 注入 `DesignInput.ExternalContext`，进入 `runDevOrFixStage` 后因 `!st.EnableDesignStage` 为假导致 Dev 阶段拿不到外部上下文。
- `DesignReviewInput`（`internal/prompt/prompt.go`）与 `FixInput` 没有外部上下文字段，导致设计盲审和代码 Fix 轮次看不到 `ket` 规则。
- `state.EvidenceState` 只保存 `PreReviewHooks`，未保存 `PreContextHooks`，`delivery.md` 缺少前置上下文钩子的审计记录。

**具体修改**：
1. **`internal/state/state.go`**：
   - 在 `EvidenceState` 中新增 `PreContextHooks []HookEvidence` 与 `PreContextRenderedPath string`（将渲染后的上下文文本落盘至 `v<N>/hooks/pre_context/rendered.txt`，避免 `state.json` 膨胀）。
   - 在 `InvalidateFromStage` 中，当从 `StageDesign`（启用设计时）或 `StageDev`（未启用设计时）重跑且输入变更时，清理 `PreContextHooks` 与 `PreContextRenderedPath`。
2. **`internal/engine/hooks.go`**：
   - `runStageHooks` 在 `hookPreContext` 分支将 `out.Results` 写入 `st.Evidence.PreContextHooks`，将 `out.RenderedPrompt` 原子写入 `v<N>/hooks/pre_context/rendered.txt` 并记录相对路径到 `st.Evidence.PreContextRenderedPath`。
   - 提供辅助方法 `loadPreContextPrompt(taskDir string, st state.TaskState) string`，供下游阶段复用，避免重复执行 `pre_context` 命令。
3. **`internal/prompt/prompt.go`**：
   - 为 `DesignReviewInput` 增加 `ExternalContext string` 字段，在 `RenderDesignReview` 中以只读区块 `### 外部只读上下文（引擎采集，仅供参考与核实）` 注入。
   - 为 `FixInput` 增加 `ExternalContext string` 字段，在 `RenderFix` 中注入，确保定向修复仍能看到项目红线。
4. **`internal/engine/workflow.go`**：
   - 在 `runDesignReviewStage`、`runDevOrFixStage`（含 `revRound == 0` 和 `revRound > 0`）中，若存在已落盘的 `PreContextRenderedPath`，统一读取并传入对应 `RenderDesignReview` / `RenderDev` / `RenderFix` 的 `ExternalContext`。
   - `runDevOrFixStage` 仅在 `!st.EnableDesignStage && revRound == 0 && st.Evidence.PreContextRenderedPath == ""` 时执行 `pre_context` 钩子。
5. **`internal/report/report.go`**：
   - 更新 `writeExternalChecks`，同时渲染 `st.Evidence.PreContextHooks` 与当前 checkpoint 匹配的 `st.Evidence.PreReviewHooks`（清晰标注阶段 `pre_context` / `pre_code_review`）。

### 改动 2（P0）：`fuga init` 支持文件化输入与任务级自定义环境变量

**现状问题**：
- 复杂任务必须手拼超长命令行参数或 `init` 后手工编辑 `task.md` / `decision.md`。
- `.fuga.json` 里的 `pre_context` 钩子无法获知本次任务关注的目标文件或自定义上下文参数（例如 `FUGA_TARGET_FILES`）。

**具体修改**：
1. **`cmd/fuga/main.go`**：
   - 为 `fuga init` 增加 3 个可选参数：
     - `--goal-file <path>`：从文件读取 Goal 正文（与 `--goal` 互斥，二选一必填）。
     - `--decision-file <path>`：在初始化任务目录时复制为 `<task-dir>/decision.md` 并同步计算初始 `Hashes.DecisionMD`。
     - `--env KEY=VAL`（可重复）：记录任务级只读环境变量（仅允许合法标识符 `^[A-Z][A-Z0-9_]{0,63}$`，**严禁**覆盖 `PATH`、`HOME`、`FUGA_SERVE_*`、`FUGA_FEISHU_*` 或引擎内置 `FUGA_TASK_ID`/`FUGA_STAGE`/`FUGA_BASE_SHA`/`FUGA_CHECKPOINT_SHA`/`FUGA_REPO_DIR`）。
2. **`internal/state/state.go` & `internal/engine/engine.go`**：
   - `InitRequest` 增加 `DecisionContent string` 和 `HookEnv map[string]string`。
   - `TaskState` 增加 `HookEnv map[string]string`（持久化于 `state.json`，确保 `fuga resume` 和 `fuga serve` 恢复时保持一致）。
   - `Init()` 中若提供了 `DecisionContent`，写入 `decision.md` 并初始化 `st.Hashes.DecisionMD`。
3. **`internal/engine/hooks.go`**：
   - `runReadOnlyHooks` 组装子进程 `env` 时，将 `st.HookEnv`（按 key 排序）注入到钩子环境中，再追加引擎内置 `FUGA_*` 变量（内置变量优先级最高，不可被覆盖）。

### 改动 3（P1）：补齐本地 CLI 任务运维子命令 `list` 与 `prune`

**现状问题**：
- `fuga serve` Web 控制台和飞书都有 `list`，但本地 CLI 没有；无硬链接隔离副本长期积累占用大量磁盘，缺少清理命令。

**具体修改**：
1. **`cmd/fuga/main.go`**：
   - 新增 `fuga list [--status <RUNNING|WAITING_USER|COMPLETED|FAILED>]`：复用 `internal/serve` 或抽到 `internal/state` 的任务目录扫描逻辑，按 `updated_at` 倒序输出 `task_id`、`task_status`、`quality_status`、`current_stage`、`updated_at`、`orig_repo`。
   - 新增 `fuga prune [--older-than 14d] [--status COMPLETED,FAILED] [--dry-run]`：
     - 默认仅清理终态（`COMPLETED` / `FAILED`）且超过指定时间的任务目录；**严禁删除** `RUNNING`、持有活跃 `task.lock` 或 `process_state != IDLE` 的任务。
     - 支持 `--dry-run` 预览将释放的目录与字节数。

### 改动 4（P1）：项目自身接入 `ket` v3 的 `.fuga.json` 模板与文档更新

1. 在 `fuga` 根目录新增 `.fuga.json`（使用 `ket` v3 契约）：
   ```json
   {
     "default_test_cmd": "go test -race -v ./...",
     "hooks": {
       "pre_context": [
         {
           "name": "ket-context",
           "cmd": "ket context --files \"${FUGA_TARGET_FILES:-**}\" --max-bytes 16384",
           "on_error": "warn"
         }
       ],
       "pre_code_review": [
         {
           "name": "ket-diff-context",
           "cmd": "ket context --base \"$FUGA_BASE_SHA\" --head \"$FUGA_CHECKPOINT_SHA\" --max-bytes 16384",
           "on_error": "warn"
         },
         {
           "name": "ket-check",
           "cmd": "ket check --base \"$FUGA_BASE_SHA\" --head \"$FUGA_CHECKPOINT_SHA\"",
           "on_error": "warn"
         }
       ]
     }
   }
   ```
2. 同步更新 `docs/USER_GUIDE.md`（补充 `--goal-file`、`--decision-file`、`--env`、`fuga list`、`fuga prune` 与 `ket` v3 联动示例）。

## 2. 验收标准与验证命令

### 必须覆盖的测试
- `internal/engine/hooks_test.go`：
  - `pre_context` 落盘 `rendered.txt` 并透传至 `DesignReview`、`Dev`、`Fix`（`--design` 开启与关闭两种路径均验证）。
  - `HookEnv` 注入钩子生效，且尝试覆盖受保护环境变量（`PATH`、`FUGA_BASE_SHA`、`FUGA_FEISHU_*`）在 `Init` 时被拒绝（退出码 `2`）。
- `internal/engine/engine_test.go`：`--goal-file` 与 `--decision-file` 初始化正确计算 `Hashes.DecisionMD`，`fuga run` 首次运行不会误触发 `CodeResumeRequired`。
- `internal/report/report_test.go`：`delivery.md` 的 `External checks` 同时包含 `pre_context` 与 `pre_code_review` 钩子记录。
- `cmd/fuga/main_test.go`：`fuga list` 输出格式与 `fuga prune --dry-run` / 跳过活跃任务及持锁任务的保护逻辑。

### 验收命令
```sh
go vet ./...
go test -race ./...
go build -o ./bin/fuga ./cmd/fuga
./bin/fuga --help
```


## 3. 联调记录

- 2026-12-09 使用已安装的 KET v3（CLI `0.3.0`），通过 Fuga CLI 在提交了 v3 知识文档的隔离测试仓库运行 Bug 和功能两条流程。功能流程覆盖设计后暂停与恢复，两条流程均完成一次定向修复。
- 开发与评审由本地测试替身执行。真实 `ket context` 和 `ket check` 均退出 `0`，上下文进入对应提示，交付报告记录当前 checkpoint 的检查结果，补丁重建通过。
- Fuga 自身知识迁移后，在包含迁移文件的临时 Git 提交中核对全局规则和工作流、状态恢复、远程控制、后端准入、报告校验、工作区完整性等路径路由。以该提交作为 Fuga 的 `--base` 完成自举验证，三条真实 KET 钩子均退出 `0`，补丁重建通过。
