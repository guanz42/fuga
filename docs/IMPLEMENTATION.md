# 实施文档 v1.1｜Fuga（赋格）Go 代码骨架与开发任务拆解

**对应基线**：`PRD v1.3｜个人多 Agent 研发协作工具（最终实施版）.md` · `技术方案 v1.1｜Fuga（赋格）多 Agent 研发协作 CLI（Go 栈）.md`  
**目标环境**：macOS · Go 1.22+（标准库为主、单二进制零运行时依赖）· Git 2.50+ · `codex-cli 0.171.0` · `claude 2.1.332`  
**开发周期**：5–8 人日（M1 → M2 → M3，共 12 个原子开发任务）

## 1. 仓库初始化与工程骨架

### 1.1 目标仓库目录树
```text
fuga/
  go.mod                          # module github.com/<you>/fuga, go 1.22（零第三方依赖起步）
  README.md                       # 编译安装与快速上手
  .gitignore
  cmd/
    fuga/
      main.go                     # 薄 CLI 入口：flag 子命令路由、调用 internal/engine、退出码映射
  internal/
    config/
      config.go                   # ~/.fuga/config.json < .fuga.json 配置合并与 runs_root 校验
      config_test.go
    state/
      state.go                    # TaskState struct、原子写、events.jsonl、安全恢复与质量状态纯函数
      state_test.go
    gitops/
      gitops.go                   # 独立克隆、checkpoint commit、前后篡改检测、Tree SHA 补丁验证
      gitops_test.go
    provider/
      provider.go                 # Provider 接口、Setpgid 进程组管理、Codex/Claude 适配、异构核对
      provider_test.go
    validator/
      validator.go                # findings.json / design-review.json 校验、目标版本与源码行号检查
      validator_test.go
    prompt/
      prompt.go                   # 5 个阶段 Prompt 模板渲染
    engine/
      engine.go                   # 核心编排引擎（无 stdin 依赖，未来供 CLI / Web / IM Bot 共用）
      engine_test.go              # 基于 FakeProvider 的端到端测试（覆盖全部 15 条 AC）
    report/
      report.go                   # delivery.md 生成与终端 status 输出
```

### 1.2 本地构建与安装
```bash
go mod init github.com/<you>/fuga
go test ./...
go build -o ~/.local/bin/fuga ./cmd/fuga
```

### 1.3 全局编码铁律
1. **标准库优先**：首版不引入第三方 CLI/ORM/YAML 框架，保证零依赖、秒级编译。
2. **原子落盘**：写 `state.json` 必须先写 `state.json.tmp` → `f.Sync()` → `f.Close()` → `os.Rename`，防止中途崩溃损坏状态。
3. **路径红线**：`runs_root` 默认 `~/.fuga/runs`；初始化时用 `filepath.EvalSymlinks` 强制校验绝不位于 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库目录内部。
4. **核心引擎无终端耦合**：`internal/engine` 严禁读取 `os.Stdin` 或直接 `os.Exit`；所有进度事件同步写入 `events.jsonl`，为后续 `fuga serve`（手机 Web）或 IM Bot 遥控留好干净接口。
5. **统一 CLI 退出码**：`0` = 正常完成或质量通过；`1` = 质量未通过、阻塞暂停（`WAITING_USER`）或校验失败；`2` = 参数错误、配置缺失或安全拦截（进程未退、模型非异构、越级 `resume`）。

## 2. 配置文件与 `task.md` 模板

### 2.1 `~/.fuga/config.json`（项目根目录 `.fuga.json` 可按字段覆盖）
```json
{
  "runs_root": "~/.fuga/runs",
  "max_revisions": 2,
  "stage_timeout_sec": 600,
  "ignore_build_globs": [
    "*.pyc",
    "__pycache__/*",
    ".pytest_cache/*",
    "node_modules/*",
    "dist/*",
    "build/*"
  ],
  "default_test_cmd": "",
  "dev_provider": {
    "cli": "codex",
    "model": "",
    "sandbox": "workspace-write"
  },
  "review_provider": {
    "cli": "claude",
    "model": "",
    "disallowed_tools": "Edit,Write,Bash"
  }
}
```

### 2.2 `task.md` 初始生成模板（`fuga init` 自动写入）
```markdown
# Task: {{task_id}}

## Goal
{{goal}}

## Non-Goals
- （选填：明确不做事项）

## Acceptance Criteria
- [ ] （必填：具体可验证的验收条件）

## Verification Command
```bash
{{test_cmd}}
```
```

## 3. 各包核心接口契约

依赖方向严格单向：`cmd/fuga → internal/engine → {config, state, gitops, provider, validator, prompt, report}`。

### `internal/config`
- `Load(origRepo string) (Config, error)`：合并默认配置、`~/.fuga/config.json` 与 `<origRepo>/.fuga.json`，并校验 `RunsRoot` 不在 `/tmp`、`$TMPDIR` 或 `origRepo` 内。

### `internal/state`
- `Load(taskDir string) (TaskState, error)` / `SaveAtomic(taskDir string, st TaskState) error`
- `AppendEvent(taskDir string, ev Event) error`（追加单行 JSON 到 `events.jsonl`）
- `SHA256File(path string) (string, error)` / `ExtractTestCmd(taskMDPath string) (string, error)`
- `ComputeEarliestRequiredStage(st TaskState, cur Hashes, repoDirty bool) string`
- `ComputeQualityStatus(testsRan, testsPassed, patchVerified bool, openBlocking, ignoredBlocking int) string`

### `internal/gitops`
- `CloneIsolatedRepo(origRepo, baseSHA, targetRepo string) error`（`--no-hardlinks` + `checkout` + `remote remove origin` + 校验 `Nlink == 1` 与 `remote -v` 为空）
- `CreateCheckpointCommit(repo string, version int) (sha, treeSHA string, err error)`
- `CheckWorkspaceConsistency(repo, expectedSHA string, ignoreGlobs []string) (clean bool, diffText string, err error)`
- `RestoreCheckpointClean(repo, checkpointSHA string) error`
- `ExportAndVerifyPatch(repo, baseSHA, checkpointSHA, taskDir string) (verified bool, patchPath, detail string, err error)`（`git diff --binary` + `verify-tmp/` 检出基线 + `git apply --index` + `git write-tree == checkpoint_tree`）

### `internal/provider`
```go
type Provider interface {
    Name() string
    Run(ctx context.Context, req RunRequest) (RunResult, error)
}
```
- `CodexAdapter`（`-s workspace-write` / `-s read-only` + `-o <outFile>` + stdin 传 Prompt + 解析 `model:` 与 `tokens used`）
- `ClaudeReadOnlyAdapter`（`-p` + `--disallowedTools "Edit,Write,Bash"` + `--output-format json` + 解析末行 JSON envelope）
- `IsProcessGroupAlive(pgid int) bool` / `TerminateProcessGroup(pgid int, grace time.Duration) error`
- `AssertHeterogeneous(devModel, reviewModel string) error`

### `internal/validator`
- `ValidateReviewReport(reportPath, expectedTargetRef, mode, repoRoot string) (ReviewReport, []string, error)`：校验顶层 `checkpoint_sha`（`mode="code"`）或 `design_hash`（`mode="design"`）、必填字段、严重度与状态枚举、`REJECTED`/`IGNORED` 必填 `reason`，以及代码评审下的文件存在性与行号范围。

### `internal/engine`
- `New(cfg config.Config, devProv, revProv provider.Provider) *Engine`
- `Init(req InitRequest) (TaskState, error)`
- `Run(ctx context.Context, taskID string) (TaskState, error)`
- `Resume(ctx context.Context, taskID, fromStage string) (TaskState, error)`
- `Ignore(taskID, findingID, reason string) (TaskState, error)`
- `Status(taskID string) (TaskState, error)`
- `Export(taskID string, force bool) (ExportResult, error)`

## 4. 分里程碑原子任务拆解（12 个任务，5–8 人日）

### M1：骨架、隔离与补丁重建（2–2.5 人日）

| 任务 | 涉及文件 | 核心实现内容 | 对应 AC | 自测命令 |
| :--- | :--- | :--- | :--- | :--- |
| **T1.1 模块与配置初始化** | `go.mod`, `cmd/fuga/main.go`, `internal/config/*` | 初始化 Go module、`fuga --help`、配置合并加载、`runs_root` 禁止 `/tmp` 或原仓内校验 | AC-01 | `go test ./internal/config` |
| **T1.2 状态机与事件流** | `internal/state/*` | 原子写 `state.json`、`events.jsonl` 追加、`ComputeEarliestRequiredStage`（多变更取最早）、`ComputeQualityStatus` | AC-10, AC-12 | `go test ./internal/state` |
| **T1.3 隔离克隆与快照** | `internal/gitops/*` | `CloneIsolatedRepo`（`--no-hardlinks` + `Nlink==1` + 去 remote）、`CreateCheckpointCommit`、`CheckWorkspaceConsistency`、`RestoreCheckpointClean` | AC-01, AC-05, AC-11, AC-14 | `go test ./internal/gitops` |
| **T1.4 完整补丁与 Tree SHA 校验** | `internal/gitops/*` | `ExportAndVerifyPatch`，单测覆盖新增、删除、二进制、`chmod +x` 权限变更及遗漏文件拦截 | AC-13 | `go test -v ./internal/gitops` |

### M2：双后端适配与双评审闭环（2–3 人日）

| 任务 | 涉及文件 | 核心实现内容 | 对应 AC | 自测命令 |
| :--- | :--- | :--- | :--- | :--- |
| **T2.1 评审报告校验器** | `internal/validator/*` | 移植 G0 校验逻辑，补全 `checkpoint_sha`/`design_hash` 一致性、`location` 行号越界与 `reason` 必填校验 | AC-06, AC-07 | `go test ./internal/validator` |
| **T2.2 Provider 与进程组控制** | `internal/provider/*` | 实现 `CodexAdapter`、`ClaudeReadOnlyAdapter`、`Setpgid: true` + `syscall.Kill(-pgid, ...)` 超时/中断清理、异构核对 | AC-02, AC-09, AC-15 | `go test ./internal/provider` |
| **T2.3 固定 Prompt 模板** | `internal/prompt/*` | 实现 `design`、`design-review`、`dev`、`code-review`、`fix` 5 个渲染函数，保证评审输入独立性 | AC-04 | `go test ./internal/prompt` |
| **T2.4 顺序编排双闭环** | `internal/engine/engine.go` | 实现 `Init` 与 `Run`：Bug 与启用设计闭环的功能模板；设计/代码各 `< 2` 轮修订；双向防篡改；工程验证前后一致性；写 `events.jsonl` | AC-03, AC-05, AC-08, AC-11 | `go test ./internal/engine` |
| **T2.5 进程检查与安全恢复** | `internal/engine/engine.go` | 实现 `Resume`：`active_pgid` 存活拦截、多变更最早阶段校验、拒绝越级 `--from`、人工改代码后自动打新 checkpoint 再进 `review` | AC-09, AC-10 | `go test ./internal/engine` |

### M3：人工处置、交付报告与全量 AC 回归（1–2.5 人日）

| 任务 | 涉及文件 | 核心实现内容 | 对应 AC | 自测命令 |
| :--- | :--- | :--- | :--- | :--- |
| **T3.1 忽略项与交付导出** | `internal/engine`, `internal/report`, `cmd/fuga` | 实现 `fuga ignore`、`fuga status`、`fuga export [--force]` 与 `delivery.md` 渲染（保留原始失败、忽略原因与 `null/unknown` 用量） | AC-12, AC-15 | `go test ./...` |
| **T3.2 全量 15 条 AC 自动化回归** | `internal/engine/engine_test.go` | 注入 `FakeProvider` 在 2 秒内零费用回归 AC-01～AC-15 全部场景 | AC-01～AC-15 | `go test -race ./...` |
| **T3.3 本机真实双 CLI 烟雾测试** | 编译后二进制运行 | `go build` 后用真实 `codex` + `claude` 在临时仓跑通 1 个 Bug + 1 个启用设计评审的功能任务，验证 `candidate.patch` 可干净 `git apply` | 全链路烟雾 | `fuga init ... && fuga run ... && fuga status ...` |

## 5. `FakeProvider` 零费用测试策略（2 秒跑通 15 条 AC）

通过给 `engine.New` 注入实现了 `provider.Provider` 接口的 `FakeProvider`，覆盖 6 个确定性场景：
1. **正常闭环**：Dev 改代码 → Reviewer 报 1 条 `HIGH` → 第 1 轮修复 → Reviewer 报 0 阻塞 → 测试通过 → `quality_status == "PASSED"` 且补丁 Tree SHA 一致。
2. **有界停止**：Reviewer 连续 3 次报 `HIGH`，断言第 2 轮修订复审后立刻暂停为 `WAITING_USER`，`code_revision_count == 2`，绝不跑第 3 轮。
3. **双向防篡改**：Fake 代码 Reviewer 写 `repo/` 文件、Fake 设计 Reviewer 改 `design.md`，断言两轮评审均判失效且自动还原干净版本。
4. **测试副作用检测**：测试命令执行期间修改源码但返回退出码 0，断言验证前后一致性检查捕获异常并判本轮验证失效。
5. **多变更安全恢复**：暂停后同时改 `decision.md` 与源码并执行 `fuga resume --from test`，断言退出码 `2` 被拒绝，提示最早阶段为 `design`（启用设计）或 `dev`（未启用设计）。
6. **状态诚实性**：`fuga ignore F-001 --reason "..."` 后，测试通过时 `quality_status == "ACCEPTED_WITH_RISKS"`；测试失败时 `fuga export --force`，`task_status == "COMPLETED"` 且 `quality_status == "FAILED"`。
