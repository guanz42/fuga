# 技术方案｜Fuga（赋格）多 Agent 研发协作与远程控制架构

**对应需求基线**：[PRD.md](PRD.md)（v0.3）｜**用户手册**：[USER_GUIDE.md](USER_GUIDE.md)
**运行环境**：macOS · Git 2.50+ · Go 1.22+。CLI 后端准入门槛为最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`），实测版本号由 `Probe` 原样冻结到 `state.json`（见 [Q-004](../.ket/questions/Q-004.md)）。
**关联决策**：[ADR-002](../.ket/decisions/002-edge-dependencies.md) · [ADR-003](../.ket/decisions/003-ket-v3-migration.md) · [Q-001](../.ket/questions/Q-001.md)–[Q-009](../.ket/questions/Q-009.md)

---

## 1. 技术选型与依赖边界

| 维度 | 选型 | 理由与红线 |
| :--- | :--- | :--- |
| **语言与依赖（ADR-004）** | **Go 1.22+ 单二进制** | 不强制“仅限纯 Go 标准库”，但禁止随意引入第三方依赖；仅在确有必要时克制引入权威、轻量的 Go 库并封装在包内部或边缘适配层（如 `internal/serve/channel/feishu` 的 `github.com/larksuite/oapi-sdk-go/v3@v3.14.0`），严禁向任意 `internal/*` 导出接口泄漏第三方类型，由 `internal/serve/boundary_test.go` 自动化守卫。 |
| **状态与事件流** | **本地文件（JSON + Markdown + `events.jsonl`）** | 单任务目录 `~/.fuga/runs/<task-id>/`，`state.json` 走 `.tmp → Sync → Close → os.Rename` 原子落盘；`events.jsonl` 追加单调 `transition_seq` 事件供 CLI、Web SSE 与飞书通知共享。 |
| **引擎与交互解耦** | **`internal/engine` 纯 Go 控制接口** | 单向依赖：`cmd/fuga` → `{internal/serve, internal/engine}`，`internal/serve` → `internal/engine` → `{config, state, gitops, provider, validator, prompt, report}`。`internal/engine` 严禁反向依赖 `internal/serve`，二者均严禁读 `os.Stdin` 或调 `os.Exit`。 |
| **工作区隔离** | **`git worktree add --detach` + 子进程 `GIT_CONFIG` 禁 `push` + 后端原生沙箱（ADR-005）** | 严格存放在 `~/.fuga/runs/`，强制拒绝 `/tmp`、`/private/tmp`、`$TMPDIR` 与原仓库内部（实测 Codex `workspace-write` 默认放行 `/tmp` 和 `$TMPDIR`）；共享原仓对象库秒级建单，清理时同步注销 worktree。 |
| **进程组控制** | **`exec.Command` + `SysProcAttr{Setpgid: true}`** | 启动前先登记 `LAUNCHING`、`attempt_id` 与系统 `boot_id`；超时/中断通过 `syscall.Kill(-pgid, SIGTERM/SIGKILL)` 清理并仅认 `ESRCH` 确认整组退出。 |
| **产物传递** | **Codex `-o <file>` / Claude `--output-format json`** | 实测本机 Codex 会向 stdout 混入 hooks 日志（`SessionStart`/`UserPromptSubmit`/`Stop`），因此**严禁直接从 Codex stdout 解析 JSON**。 |
| **Web 前端** | **`net/http` + `html/template` + `go:embed` + 原生 JS** | 零 Node 构建链，支持 SSR 控制台、`EventSource` SSE 时间线与受控操作表单。 |

---

## 2. 系统目录、配置契约与包接口

### 2.1 代码目录结构

```text
cmd/fuga/
  main.go                # 薄 CLI 入口：子命令路由（init/run/resume/ignore/status/export/version）与退出码映射
  tasks.go               # 本地任务运维子命令：fuga list / fuga prune
  serve.go               # fuga serve 入口：监听/Token 门禁、signal 优雅停机、飞书长连接与卡片回调接线
internal/
  config/                # ~/.fuga/config.json < .fuga.json 配置合并、hooks 校验、runs_root 校验、全局远程配置隔离
  state/                 # TaskState、原子写、events.jsonl、ReadEventsSince、安全恢复与质量状态纯函数
  gitops/                # detached worktree 隔离与清理、checkpoint commit、前后篡改检测、Tree SHA 补丁重建
  provider/              # Provider 接口、Setpgid 进程组管理、Codex/Claude 适配、异构模型身份核对
  validator/             # findings.json / design-review.json 强类型校验、目标绑定与源码行号检查
  prompt/                # 5 个阶段固定 Prompt 模板渲染（design/design-review/dev/code-review/fix）
  engine/                # 无终端耦合核心编排引擎、只读命令钩子（hooks.go）与终态清理（prune.go）
  report/                # delivery.md 渲染、活跃报告读取与终端状态摘要
  serve/                 # 本地/LAN Web 控制台、Auth/CSRF、SSE、逻辑游标、Watcher、异步 resume/export 调度
  serve/web/             # go:embed 静态模板与前端脚本（index/detail/login/layout/console.js）
  serve/feishu/          # 边缘适配层：飞书 WebSocket 长连接、交互卡片按钮与 card.action.trigger 回调、机器人菜单事件
```

### 2.2 配置文件与 `task.md` 契约

阶段路由从全局 `~/.fuga/agents.json` 加载，允许通过 `FUGA_AGENTS_FILE` 指定绝对路径。详见[阶段配置](USER_GUIDE.md#独立配置各阶段的-agent-和模型)。`discussion` 与 `design-qa` 各走受限分析适配器。引擎为 `design`、`design-review`、`dev`、`review` 分别创建符合角色权限的适配器。设计和代码各自执行作者与评审异构检查，整组通过后一次性冻结绑定。同角色且探测参数相同的阶段共用探测。旧状态未记录设计绑定时，回退到原开发和评审绑定。阶段设置参与执行配置摘要，讨论模型变化由会话独立探测。

全局配置 `~/.fuga/config.json`（项目级 `<origRepo>/.fuga.json` 仅可按字段覆盖非远程配置，**严禁包含 `remote` 字段**，且需做大小写不敏感顶层键拦截以防 `encoding/json` 大小写折叠绕过）：

```json
{
  "runs_root": "~/.fuga/runs",
  "max_revisions": 2,
  "max_agent_calls": 16,
  "max_task_tokens": 0,
  "max_task_cost_usd": 0,
  "stage_timeout_sec": 600,
  "stage_timeouts": {},
  "stage_efforts": {},
  "ignore_build_globs": [
    "*.pyc",
    "__pycache__/*",
    ".pytest_cache/*",
    "node_modules/*",
    "dist/*",
    "build/*"
  ],
  "default_test_cmd": "",
  "test_evidence_regex": "",
  "dev_provider": {
    "cli": "codex",
    "model": "",
    "sandbox": "workspace-write",
    "max_budget_usd": 0,
    "effort": ""
  },
  "review_provider": {
    "cli": "claude",
    "model": "",
    "disallowed_tools": "Edit,Write,Bash",
    "max_budget_usd": 0,
    "effort": ""
  },
  "hooks": {
    "pre_context": [],
    "pre_code_review": []
  },
  "remote": {
    "listen_addr": "127.0.0.1:7788",
    "poll_interval_ms": 1000,
    "allowed_repos": {},
    "feishu": {
      "enabled": false,
      "discussion": {
        "enabled": true,
        "provider": {"cli": "codex", "model": "gpt-6.3-astra", "effort": "high"}
      },
      "app_id": "",
      "app_secret": "",
      "notify_chat_id": "",
      "allowed_open_ids": [],
      "allowed_chat_ids": [],
      "console_base_url": ""
    }
  }
}
```

- **Provider 无关预算与分阶段护栏**：`max_task_tokens` 与 `max_task_cost_usd` 为可选任务级总上限（`0` 表示不限）；`stage_timeouts` 按阶段（`design`/`design-review`/`dev`/`review`/`test`）覆盖 `stage_timeout_sec`，`stage_efforts` 按 Agent 阶段（`design`/`design-review`/`dev`/`review`）覆盖 `dev_provider.effort` / `review_provider.effort`（`low`/`medium`/`high`），项目级与全局 map 按键合并。`provider.RunRequest.Budget` 以厂商无关方式下发 `MaxBudgetUSD` 与 `Effort`，各适配器按 `RoleCapabilities`（`SupportsMaxBudgetUSD`、`SupportsEffort`）映射原生参数，未支持的字段由引擎层预算/超时守卫兜底。
- **全局环境变量覆盖与可信仓库白名单**：`FUGA_SERVE_TOKEN` 及 `remote.channels[]` 中的 `"env:VAR_NAME"` 密钥引用仅全局生效；`remote.allowed_repos` 将合法短别名（`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`，大小写不敏感去重）映射为本机已存在目录（支持 `~/` 展开），空即 Fail-Closed 拒绝一切远程建单，且严禁在项目级 `.fuga.json` 中声明（Q-008）。
- **只读命令钩子（`hooks`）与 `HookEnv`**：每项含 `name`/`cmd`/`timeout_sec`（默认 30s，范围 1–120s）/`max_output_bytes`（默认 16 KiB，范围 256–65536B）/`on_error`（`warn`/`fail`），项目级列表整体覆盖全局同名列表。`pre_context` 在首个入口阶段执行一次并落盘至 `v<N>/hooks/pre_context/rendered.txt`，供 `design`/`design-review`/`dev`/`fix` 复用（入口阶段因输入变更失效时清空重采）；`pre_code_review` 每次新代码评审前执行并绑定 `checkpoint_sha`。`fuga init --env KEY=VAL` 持久化于 `state.json`（仅允许 `^[A-Z][A-Z0-9_]{0,63}$` 且禁止覆盖 `PATH`、`HOME`、`FUGA_SERVE_*`、`FUGA_FEISHU_*` 及引擎内置 `FUGA_*` 变量）。钩子执行前后核对工作区一致性，发现修改则丢弃输出并按原工作区是否干净决定还原或暂停。
- **`task.md` 初始模板**（`fuga init` 生成，其中 `## Verification Command` 独立参与 `test_cmd_hash`，其余正文参与 `task_spec_hash`）：

````markdown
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
````

### 2.3 核心包关键接口

- **`internal/config`**：`Load(origRepo string) (Config, error)`、`ValidateRunsRoot(runsRoot, origRepo string) (string, error)`。
- **`internal/state`**：`Load` / `SaveAtomic` / `AppendEvent` / `ReadEventsSince` / `ReconcileEvents` / `HashTaskSpec` / `ExtractTestCmd` / `FirstUnfinishedStage` / `ComputeEarliestRequiredStage` / `ComputeQualityStatus`。
- **`internal/gitops`**：`CreateWorktree` / `RemoveWorktree` / `CreateCheckpointCommit` / `CheckWorkspaceConsistency` / `RestoreCheckpointClean` / `ExportAndVerifyPatch`。
- **`internal/provider`**：`Provider`（`Name` / `Capabilities` / `Probe` / `Run`）、`RunProcessGroup` / `ProbeProcessGroup` / `TerminateProcessGroup` / `AssertHeterogeneous`。
- **`internal/validator`**：`ValidateReviewReport(reportPath, expectedTargetRef, mode, repoRoot string) (ReviewReport, []string, error)`。
- **`internal/engine`**：`New` / `Init` / `Run` / `Resume` / `Ignore` / `Status` / `Export` / `PruneTask`。

---

## 3. 后端 CLI 接入契约与进程组生命周期（`internal/provider`）

### 3.1 角色、实测安全命令映射与模型身份准入（AC-02）

| 后端 | 角色支持 | 实际执行命令 | 产物、流式与可信身份提取 |
| :--- | :--- | :--- | :--- |
| `codex`（默认 Dev） | Dev / Review | `codex exec -s <workspace-write\|read-only> --ephemeral [-m <model>] [-c model_reasoning_effort="<effort>"] -o <out_file> -`（Prompt 走 stdin，`Dir=repo/`） | 读 `<out_file>`；`stderr` 增量尾随流式进度；身份取 `codex_header`、`tokens used` |
| `claude`（默认 Review） | 仅 Review | `claude -p --no-session-persistence --disallowedTools "Edit,Write,Bash" --output-format stream-json --verbose [--model <model>] [--max-budget-usd <usd>] [--effort <effort>]`（Prompt 走 stdin） | 实时流式落盘 `stream.jsonl`；末条 `result` 信封提取 `result`、`total_cost_usd`、`usage`、`session_id` 与唯一 `modelUsage`（`claude_json_modelUsage`） |
| `agy` | Dev / Review | `agy --mode <accept-edits\|auto\|plan> [--sandbox] --output-format stream-json --log-file <attempt>/agy-cli.log [--model <model>] [--effort <effort>] -p=<prompt>` | 实时流式落盘 `stream.jsonl`；`result` 提取 `response` / `usage.total_tokens`；身份取 `agy-cli.log`（`agy_cli_log`） |
| `pi` | Dev / Review | `pi -p --mode json --no-session [--provider <p>] [--model <m>] [--tools read,grep,find,ls] [--exclude-tools bash,powershell,edit,write] [--thinking <effort>]`（Prompt 走 stdin） | 实时流式落盘 `stream.jsonl`；`turn_end` 汇总 `totalTokens`（仅 `totalFromProvider=true` 计费用）；身份取唯一 `model`（`pi_json_stream`） |
| `dsh`（DeepSeek Harness） | Dev / Review | `dsh --profile headless [--patch <attempt>/dsh-model.patch.yml] --json --permission-mode <workspace-write\|read-only> --approval-policy never -`（Prompt 走 stdin，`Dir=repo/`） | 实时流式落盘 `stream.jsonl`；`step_end` 汇总 `totalTokens`、`final` 提取正文；身份取 `$DSH_HOME/storages/session_projcache/sessions/<id>.json`（`dsh_session_projcache`） |

**实测锁定的 CLI 工程铁律**：
1. 严禁把任务目录放在 `/tmp` 或 `$TMPDIR`（Codex `workspace-write` 实测沙箱放行 `[workdir, /tmp, $TMPDIR]`，仅对外部真实目录硬拦截）。
2. 严禁从 Codex stdout 直接解析 JSON（本机 hooks 日志会混入 stdout，必须经 `-o <file>` 落盘读取）。
3. 若未来切换 Claude Code 担任可写 Dev，须先在临时仓单独补测目录写入拦截边界。

**模型身份预检与复核协议**：
1. 首次业务调用前分别只读 `Probe` 开发与评审后端（允许默认模型留空）。版本准入采用最低兼容基线（`codex >= 0.171.0`、`claude >= 2.1.332`、`agy >= 1.5.0`、`pi >= 1.0.0`、`dsh >= 0.2.2`）+ 必需权限参数组合 + 可信元数据实测可解析校验（不锁死 patch 版本，实测版本号冻结到 `state.json`）。项目级 `.fuga.json` 严禁配置 `dev_provider.command` / `review_provider.command`（仅全局 `~/.fuga/config.json` 允许覆盖可执行路径，见 ADR-004）。
2. 每个适配器须标明经样本核验的可信身份来源（运行头或按模型列出的结构化用量元数据），忽略提示正文、模型自述和 hooks 同名字段；别名仅按已验证映射归一；无法排除同一模型或出现多个不可唯一归属模型即视为 `unknown`。
3. 双方身份明确且不同后冻结到任务。每次调用复核实际身份与冻结值；未知、相同、漂移或缺少可信元数据则保留原始日志、暂停当前阶段，相关产物不入账为有效证据（可写调用已改动副本时隔离并恢复阶段前候选）。改变模型组合须新建任务。评审 Prompt 明确注入冻结后的归一化 `ActualModel`，评审报告中 `reviewer_model` 须与其精确一致。

### 3.2 进程组生命周期与独占锁（AC-09 / Q-001）

对同一任务的并发互斥与子进程组守卫分为两层：

- **本地独占写锁（`<task-dir>/task.lock`）**：使用标准库 `syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)` 非阻塞加锁。`run`、`resume`、`ignore`、`export` 均须持有独占锁；`status` 只读原子替换后的 `state.json`，不加锁。退出时仅解锁关闭 fd，**任务存在期间保留 `task.lock`**，避免 inode 分裂。获锁后截断写入轻量诊断 JSON（`pid`、`command`、`started_at`、`boot_id`），仅用于冲突诊断，不作为锁有效性依据。遇 `EWOULDBLOCK`/`EAGAIN` 或系统错误时 Fail-Closed：**严禁修改 `state.json` 或 `events.jsonl`**，返回退出码 `2`（HTTP 映射 `409`）。
- **任务清理（`prune`）**：获取同一独占锁后重读状态，仅删除超过保留期且进程状态为 `IDLE` 的终态任务。持锁整体移出目录后再删除。
- **独立进程组启动与退出协议**：
  1. 启动前原子记录 `attempt_id`、当前系统 `boot_id`（macOS `kern.bootsessionuuid`）及 `process_state=LAUNCHING`，Agent 调用同步预占预算；预登记失败即停止。
  2. 以 `Setpgid: true` 启动；`Start` 明确失败可写回 `IDLE`；启动成功立即原子登记 PID/PGID 为 `RUNNING`。登记失败时立即终止新进程组、回收子进程并复核退出；结果无法持久化则保留预登记供恢复按未知处理。
  3. 输出重定向至文件而非内存管道（防止后代进程持有管道导致 `Wait` 阻塞）。终止时向 `-pgid` 发 `SIGTERM`，宽限期后仍存活发 `SIGKILL`，再限时核验并 `Wait` 直接子进程。探测仅认 `ESRCH` 为已退出，其余错误归 `UNKNOWN`；仅确认整组退出后清空登记，清理失败置 `UNKNOWN` 并暂停。
  4. 恢复前核验旧组：存活、无 PGID 的 `LAUNCHING` 或 `UNKNOWN` 均拒绝恢复；仅已确认系统重启（`boot_id` 变化）可证明旧组已退并记录解除依据；历史缺失 `boot_id` 的未知状态不可自动解除，恢复逻辑严禁向身份未确认的历史 PGID 发终止信号。

---

## 4. 工作区隔离、快照与完整补丁验证（`internal/gitops`）

### 4.1 隔离 Worktree 初始化与清理（AC-01 / AC-14 / ADR-005）
```bash
git -C "<orig_repo>" worktree add --detach "~/.fuga/runs/<task-id>/repo" "<base_sha>"
```
初始化后校验 `HEAD == <base_sha>` 且 `--git-dir != --git-common-dir`（确认已挂载为独立 linked worktree），原仓库工作区、索引、当前分支与未跟踪文件全程零修改。

- **防误推**：`provider.RunProcessGroup` 通过 `WithGitPushDisabledEnv` 为全部 Agent、只读钩子与工程验证子进程统一注入 `GIT_CONFIG_COUNT`/`KEY`/`VALUE`（设置 `push.gpgSign=fuga-push-disabled`），使任意 `git push`（不限 remote 名称、已有 `pushurl`、SSH 别名或本地路径）在配置解析阶段即失败，同时不影响 `status`/`diff`/`commit`/`fetch`。
- **同步清理**：`RemoveWorktree(origRepo, targetRepo)` 优先执行 `git -C <orig_repo> worktree remove --force <targetRepo>`，在原仓缺失或遇历史独立克隆任务时回退为 `os.RemoveAll` + 尽力 `git worktree prune`；`Engine.Init` 失败回滚、`VerifyPatch` 退出清理与 `Engine.PruneTask` 均调用该函数。

### 4.2 本地 Checkpoint Commit 与 Tree SHA 补丁校验（AC-13）
1. 每次 Dev / Fix 完成后在隔离副本中 `git add -A`，有变更则 `git commit -m "fuga-checkpoint: v<N>"`，记录 `checkpoint_sha = git rev-parse HEAD` 与 `checkpoint_tree = git rev-parse HEAD^{tree}`。
2. 导出 `git diff --binary <base_sha>..<checkpoint_sha>` 至 `candidate.patch`。
3. 在 `<task_dir>/verify-tmp/` 检出干净 `<base_sha>` → `git apply --index candidate.patch` → 比较 `git write-tree` 与 `checkpoint_tree`；仅完全一致才通过，随后删除 `verify-tmp/`。

### 4.3 双向防篡改与验证前后一致性（AC-05 / AC-11）
- **设计评审防篡改**：评审前备份 `design.md` 并计算 SHA-256，评审后哈希变化则判本轮失效并自动还原备份。
- **代码评审 & 工程验证前后一致性**：执行前后核对 `HEAD == checkpoint_sha` 与 `git status --porcelain --untracked-files=all`：
  - **已跟踪文件与 Git 索引零豁免**：任何非 `??` 状态行（修改、删除、重命名、暂存区变化，即便命中 `ignore_build_globs`）均判正式候选被篡改，保存 `v<N>/tamper.diff` 并使本轮失效；
  - **未跟踪文件按白名单过滤**：仅对 `??` 路径应用 `ignore_build_globs`，未命中白名单的新增未跟踪文件同样判失效；
  - 处置策略：Reviewer 篡改时自动 `git reset --hard <checkpoint_sha> && git clean -fd` 还原并判失效；工程验证篡改时保留差异并暂停为 `WAITING_USER`。

---

## 5. 状态数据模型、事件流与核心算法（`internal/state`）

### 5.1 `state.json`、`events.jsonl` 与增量游标
- `state.json`（`.tmp → Sync → Close → Rename` 原子写）是恢复与状态判定的**唯一权威源**，包含 `task_status`、`quality_status`、`process_state`、`active_pid/active_pgid`、`active_design_path`、`ignored_findings`、`candidate_available`、`design_revision_count`、`code_revision_count`、`hashes`（`task_spec`/`test_cmd`/`test_rule`/`decision_md`/`design_md`）、`agent_calls_used`/`max_agent_calls`、`completed_stages`、`evidence`、`models`、`stage_history` 与单调递增的 `transition_seq`。
- `events.jsonl` 每次跃迁在 `state.json` 提交后追加一条记录（必填 `task_status` 与同序号 `transition_seq`）；若提交与追加之间崩溃，下次恢复严格以 `state.json` 为准并按序号幂等补写 `state_reconciled` 事件。
- `ReadEventsSince(taskDir, afterSeq)` 按 `TransitionSeq > afterSeq` 增量读取，静默跳过并发写入未换行的半行尾记录，并对 `ReconcileEvents` 原子重写后的文件天然按序号去重保序。

```json
{"ts":"2026-12-06T21:50:12+08:00","task_id":"task-abc123","transition_seq":7,"version":1,"stage":"review","event":"stage_blocked","summary":"发现 2 条 HIGH 问题，已达修订上限等待人工确认","task_status":"WAITING_USER","quality_status":"PENDING"}
```

### 5.2 修订上限、收敛复审与多维预算（AC-08）
- `max_revisions` 默认 `2`，仅接受 `0`、`1`、`2`，设计与代码各自计数。
- `max_agent_calls` 默认 `16`（正整数，任务初始化冻结），覆盖模型探测、设计/开发/评审及失败重试；本地 Git 与工程验证命令不占预算。
- 每次 Agent 调用在启动预登记中持久占用 1 次额度，同一未完成修订的重试沿用修订轮次但重新消耗调用额度；已占额度在失败或中断后不回退；额度不足置 `WAITING_USER`，全部恢复入口沿用原计数。
- **任务级 Token / 费用上限与单次护栏**：若配置 `max_task_tokens > 0` 或 `max_task_cost_usd > 0`，引擎在启动预登记与进入修订前汇总 `stage_history` 中已知（非 `null`）用量，达到上限立即记录 `budget_exhausted` 并置 `WAITING_USER`（不消耗新调用额度）；未知用量仍按 `null` 诚实保留，不参与猜测。各阶段执行使用 `stage_timeouts`（缺省回退 `stage_timeout_sec`），并向 Provider 透传 `AttemptBudget{MaxBudgetUSD, Effort}`。
- **收敛型复审与非阻塞建议保留**：进入新一轮修订清空当前活跃 `evidence` 后，复审阶段从 `stage_history` 定位最近一轮 `NEEDS_FIX` 报告，向独立评审器注入上一轮未闭环阻塞项详情 JSON（不传递作者对话历史与自评），并要求优先核验旧阻塞项是否闭环、将非致命细节归入 `MEDIUM`/`LOW`；设计评审 Prompt 明确按设计粒度界定严重度。上一轮 `OPEN MEDIUM` 作为非阻塞参考透传至设计修订及初次 `dev` 阶段，不阻塞流转。

### 5.3 多变更安全恢复纯函数（AC-09 / AC-10）
`task.md` 拆分计算 `TaskSpec`（剔除 `## Verification Command` 区块）与 `TestCmd`；恢复起点始终取 `min(FirstUnfinishedStage, earliest_invalidated_stage)`：

```go
var StageOrder = []string{"design", "design-review", "dev", "review", "test"}

func ComputeEarliestRequiredStage(st TaskState, cur Hashes, repoDirty bool) string {
    earliest := FirstUnfinishedStage(st)
    pickEarlier := func(stage string) {
        if earliest == "" || stageIndex(stage) < stageIndex(earliest) {
            earliest = stage
        }
    }
    if cur.TaskSpec != st.Hashes.TaskSpec || cur.DecisionMD != st.Hashes.DecisionMD {
        if st.EnableDesignStage {
            pickEarlier("design")
        } else {
            pickEarlier("dev")
        }
    }
    if st.EnableDesignStage && cur.DesignMD != st.Hashes.DesignMD {
        pickEarlier("design-review")
    }
    if repoDirty {
        pickEarlier("review")
    }
    if cur.TestCmd != st.Hashes.TestCmd || cur.TestRule != st.Hashes.TestRule {
        pickEarlier("test")
    }
    return earliest
}
```
返回空起点时，仅补做当前候选尚未完成的补丁重建与导出；重新执行任一阶段前先使依赖它的后续证据失效。

### 5.4 质量状态判定纯函数与测试证据确认（AC-11 / AC-12）

```go
func ComputeQualityStatus(ev QualityEvidence) string {
    if (ev.PatchAttempted && !ev.PatchVerified) || (ev.TestsRan && (!ev.TestsPassed || !ev.TestsExecutedConfirmed)) {
        return "FAILED"
    }
    if !ev.PatchAttempted || !ev.TestsRan || !ev.CodeReviewValid || (ev.DesignRequired && !ev.DesignReviewValid) {
        return "PENDING"
    }
    if ev.OpenBlocking > 0 {
        return "FAILED"
    }
    if ev.IgnoredBlocking > 0 {
        return "ACCEPTED_WITH_RISKS"
    }
    return "PASSED"
}
```

工程验证绑定 `checkpoint_sha`、`test_cmd_hash` 与 `test_rule`：内置解析器支持 `go test`（含 `-json`/`-v` 与标准包行，排除 `[no test files]`/`[no tests to run]`/`testing: warning: no tests to run`）、`pytest`、`jest`、`vitest`；自定义命令可通过 `test_evidence_regex` 提供正向证据。全跳过、零用例、无法识别或非零退出码均判 `FAILED`。

### 5.5 Finding 处置（AC-07 / AC-12 / Q-005）
每次评审归档独立报告并分配唯一 `attempt_id`（同轮重试存 `v<N>/attempts/<attempt_id>/`）。人工处置键为 `(stage, target_ref, attempt_id, finding_id)`，不篡改原始报告；省略 `--report` 时仅当该 Finding ID 在任务历史中唯一且属于当前有效报告才允许处置，历史同号则拒绝并提示候选 `attempt_id`。新报告同号项初始为 `OPEN`；`FIXED` 须由独立复审或验证确认；`export --force` 在质量未通过时仍生成经 Tree SHA 校验的补丁，但严格保留原 `task_status`、`quality_status=FAILED` 与原始失败证据（CLI 退出码 `1`）。

---

## 6. CLI 命令面与退出码约定

| 命令 | 用途 |
| :--- | :--- |
| `fuga init <repo> --base <sha> --template <bug\|feature> [--title "..."] [--design] [--pause-after-design] [--test-cmd <cmd>] [--accept <text> ...] [--non-goal <text> ...] [--goal "..." \| --goal-file <path>] [--decision-file <path>] [--env K=V ...]` | 初始化独立副本、`task.md`、`state.json`、`events.jsonl`（支持可选 `--title`，留空取目标首行；启用设计时 0 阻塞默认自动进入 `dev`，传 `--pause-after-design` 则暂停等待确认） |
| `fuga run <task-id>` | 按模板顺序运行全部阶段，直至 `COMPLETED` 或 `WAITING_USER` |
| `fuga resume <task-id> [--from <stage>]` | 核验进程组退出 → 多变更哈希校验最早阶段 → 继续运行 |
| `fuga ignore <task-id> <F-ID> [--report <attempt-id>] --reason "..."` | 将指定阻塞 Finding 标为 `IGNORED` 并记录原因 |
| `fuga status <task-id>` | 无锁只读打印 `task_status`、`quality_status`、修订轮次、当前有效报告引用与用量 |
| `fuga list [--runs-root <path>] [--status <status>]` | 只读枚举任务目录中的合法任务与状态摘要 |
| `fuga prune [--runs-root <path>] [--older-than 14d] [--status COMPLETED,FAILED] [--dry-run]` | 清理超过保留期且进程为 `IDLE` 的终态任务 |
| `fuga export <task-id> [--force]` | 刷新 `delivery.md` 与经过 Tree SHA 校验的 `candidate.patch` |
| `fuga commit <task-id> [--message "..."] [--branch <name> \| --new-branch]` | 将通过质量门禁与 Tree SHA 校验的补丁在原仓本地合并提交至当前分支，或零工作区触碰创建独立本地分支（严禁 `git push`） |
| `fuga serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--init-token] [--no-im] [--channel <id>]` | 启动按需前台移动端 PWA 工作台与可选无状态 IM 门铃服务 |

**统一退出码**：`0` = 正常完成或质量通过；`1` = 质量未通过、阻塞暂停（`WAITING_USER`）或校验失败；`2` = 参数/配置错误、非回环缺 Token、锁冲突或安全拦截（进程未退、模型非异构、越级 `resume`）。

---

## 7. 远程控制架构：`fuga serve`（`internal/serve`）

### 7.1 监听门禁、6 位配对码与游标存储
- **监听与 Token 门禁**：仅 `127.0.0.1`、`::1`、`localhost` 视为本机回环。非回环监听不提供明文 `--token` 参数，强制按 `FUGA_SERVE_TOKEN` > `--token-file`（默认 `~/.fuga/serve.token`，强制非符号链接、`mode == 0600`、Trim 后 ≥ 16 字节）读取；默认缺失或不安全时退出码 `2` 拒绝启动（支持显式 `--init-token` 首次自动创建 `0600` 令牌文件）。非回环浏览器访问自动跳转 `/login`，支持完整服务令牌或 `PairingManager` 签发的 **6 位一次性数字配对码**（5 分钟有效、连续 5 次输错立即销毁），校验通过后签发 30 天 `HttpOnly; SameSite=Strict` 会话 Cookie。仅 `/static/app.css`、`/static/icon.svg`、`/manifest.webmanifest` 允许未登录 `GET` 访问。
- **游标与去重状态（`~/.fuga/serve-state.json`，`0600` 原子写）**：维护 `TaskCursors[task_id]`、`TaskRoutes[task_id]` 与 `<channel_id>:<event_id>` 命名空间的 `ProcessedEvents`（定期裁剪 >7 天记录），共用同一互斥锁与单点原子写入器。首次扫描为历史任务播种基线；运行期新任务从 `seq=0` 正常投递；停机 `ctx` 取消中断批次时不提前推进游标。
- **任务枚举容错**：`ListTasks` 跳过非目录、软链接与非法名称（`safeTaskIDRe`）；校验 `st.TaskID == dirName`；单个任务损坏返回 `Corrupt: true` 占位项而不阻断列表。

### 7.2 HTTP API 契约

| Method & Path | 认证/安全要求 | 说明 |
| :--- | :--- | :--- |
| `GET /manifest.webmanifest` / `/static/icon.svg` / `/static/app.css` | 公开静态 | PWA 清单、矢量图标与样式表 |
| `GET /login` / `POST /login` / `POST /logout` | 非回环会话登录 | 服务令牌或 6 位配对码换取 30 天 `HttpOnly; SameSite=Strict` Cookie 会话 |
| `GET /auth/handoff?t=<ticket>` | 单次 HMAC 票据 | 校验并单次消费 5 分钟有效票据（支持任务详情与根路径 `/`），`no-store` + `no-referrer` |
| `POST /api/auth/pair-pin` | 非回环需认证 + CSRF | 签发新的 6 位一次性配对码供手机 PWA 安装登录 |
| `GET /` / `GET /new` / `GET /tasks/{id}` | 非回环需认证 | SSR HTML 收件箱、双模式需求工作台与任务指挥室 |
| `GET /api/bootstrap` | 非回环需认证 | 返回授权仓库列表（含当前分支与自动探测的 `default_test_cmd`）及讨论开关 |
| `GET /api/events/stream` | 非回环需认证 | 全局 SSE 多路复用流（`task_event` / `task_pulse` / `studio_updated` / `copilot_updated`） |
| `GET /api/discussions` / `POST /api/discussions` | 非回环需认证 + CSRF | 列出或创建需求讨论草稿（`initial_text` 或 `message`），自动预填默认测试命令 |
| `GET/PATCH/DELETE /api/discussions/{id}` | 非回环需认证 + CSRF | 读取、手动微调规格/设置或丢弃草稿 |
| `POST /api/discussions/{id}/messages` | 非回环需认证 + CSRF | 追加对话或 `draft_requested: true` 触发按推荐生成草稿 |
| `POST /api/discussions/{id}/confirm` | 非回环需认证 + CSRF | 核对最新摘要后沿 `RESERVED → INIT_INTENT → INITIALIZED` 移交为 `disc-<id>` 任务 |
| `GET /api/tasks` / `GET /api/tasks/{id}` | 非回环需认证 | JSON 列表与详情（含 `stage_timeline`、`activity_pulse`、`diff_stat`、`delivery_readiness`、`guidance_markdown`） |
| `GET /api/tasks/{id}/{diff,design,test-log}` | 非回环需认证 | 只读受限证据接口（`diff` 含双栏行号 `hunks`） |
| `GET/POST/PUT /api/tasks/{id}/design-copilot` | 非回环需认证 + CSRF | 持久化设计副驾驶问答（提取 `suggested_note`）与修改清单维护 |
| `POST /api/tasks/{id}/design-copilot/submit` | 非回环需认证 + CSRF | 将待改清单写入 `decision.md` 并触发重新设计 |
| `POST /api/tasks/{id}/steer` | 非回环需认证 + CSRF | `{guidance, include_test_failure?, grant_revision?}` → 原子写入 `guidance.md`（保留已确认设计稿）并从 `dev` 恢复 |
| `POST /api/tasks` | 非回环需认证 + 本机写 CSRF | 仅接受 `remote.allowed_repos` 已注册别名，同步 `engine.Init` 并异步启动 `engine.Run`（`202 Accepted`） |
| `GET /api/tasks/{id}/events` | 非回环需认证 | `?after_seq=<N>` 返回 JSON 数组；`Accept: text/event-stream` 返回单任务 SSE 流 |
| `POST /api/tasks/{id}/{ignore,export,resume,cancel,commit}` | 非回环需认证 + 本机写 CSRF | 复用 `internal/engine` 受控写操作（`commit` 仅写本地，严禁 `git push`） |

### 7.3 按 `orig_repo` 动态构造 Engine、异步执行与优雅停机
- 长生命周期的 `fuga serve` 不持有静态 `Provider` 单例：写操作（含 `CreateAndStart` 与 `StartResume`）按仓库路径加载 `<origRepo>/.fuga.json`（强制锁定 `RunsRoot`、禁止项目覆盖 `remote`）构造专属 `Engine`；`CreateAndStart` 仅接受 `remote.allowed_repos` 已注册别名，自动生成 `<alias>-YYYYMMDD-HHMMSS`（同秒碰撞追 `-01`/`-02`）任务 ID，同步执行 `engine.Init` 后立即将 `engine.Run` 纳入 `JobManager` 异步执行。
- **`JobManager`**：同任务并发 `resume` 返回 `409`；触发 `Run` / `Resume` 后等待短暂预检窗口（`150ms`），即时锁冲突/守卫/参数错误同步返回精确状态码，通过前置守卫即返回 `202 Accepted`；同时通过 `Go` / WaitGroup 跟踪后台异步导出与慢建单回调任务。
- **优雅停机（`SIGINT`/`SIGTERM`）**：先 `httpServer.Shutdown` 并关闭飞书长连接，再取消所有活跃 `run`/`resume` 并等待子进程组完成 `TerminateProcessGroup` 落盘及在途异步回调任务完成后退出。

### 7.4 `EngineError.Code` → HTTP 状态码映射

| `engine.EngineError.Code` / 场景 | HTTP 状态码 |
| :--- | :--- |
| `CodeTaskLocked` / 同任务活跃 `resume` | `409 Conflict` |
| `CodeProcessGuard` / `CodeResumeRequired` / `CodeInvalidResumeFrom` | `409 Conflict` |
| `CodeRoleNotAdmitted` / `CodeModelNotDistinct` / `CodeModelUnknown` / `CodeModelDrifted` | `409 Conflict` |
| `CodeBudgetExhausted` / `CodeRevisionExhausted` / `CodeStageBlocked` / `CodeTestsFailed` / `CodePatchVerifyFailed` | `422 Unprocessable Entity` |
| `CodeInvalidInput` / `CodeUnsafeConfig` | `400 Bad Request` |
| 任务目录不存在 / 认证失败 / CSRF 或 Host 校验失败 | `404` / `401` / `403` |

---

## 8. 无状态 IM 门铃与 Web 需求工作台（ADR-010）

### 8.1 渠道抽象与静默门铃通知（`internal/serve/mobile` + `internal/serve/channel/feishu`）
- **运行期零打扰**：任务处于 `RUNNING` 自动推进期间（`stage_started`、`stage_completed`、`stage_needs_fix` 及 `ActivityPulse`），IM 保持完全静默；实时进展统一通过 `Watcher` 广播至 PWA 工作台的全局 `/api/events/stream`。
- **卡点与终态强提醒**：仅在 `WAITING_USER`、`FAILED`、`COMPLETED` 及 `local_committed`/`branch_committed` 节点由 `ChannelRouter.DispatchAlert` 推送一屏式通知卡（飞书渲染 Card JSON 2.0，双轴独立状态徽章，`WAITING_USER` 纯决策为紫色，`ACCEPTED_WITH_RISKS` 为橙色）。工程验证事件严守 [ADR-007](../.ket/decisions/007-feishu-verification-conclusion-only.md) 仅展示固定中文结论，绝不拼接原始 `Summary`。
- **入站极简与零输入快捷拍板**：
  - 授权用户在飞书单聊发任意文本或点击菜单，统一返回附带 5 分钟单次 HMAC 免密直达链接的「工作台传送门卡」（`BuildPortalCardDoc`）。
  - 卡片回调仅支持 `approve_design`、`commit_merge`、`cancel`、`refresh` 四个零输入操作，并绑定 `(task_id, transition_seq)`；旧卡点击拒绝写操作并原地自愈刷新；不支持原生弹窗的渠道自动降级为原地两步确认卡。
  - 安全链依次执行：`HasProcessedEvent(<channel_id>:<event_id>)` → `allowlist.users`（空即 Fail-Closed）→ 可选 `allowlist.chats` → `transition_seq` 校验 → `ClaimEvent` 原子落盘 → 业务执行。

### 8.2 Web 原生需求工作台与设计副驾驶（`internal/serve/studio.go`）
- **单所有者原子持久化**：`DiscussionService` 在 `~/.fuga/discussions/studio.json`（`0700` 目录 + `0600` 文件 + `TaskLock`）中统一持久化需求草稿（`StudioDraft`）与设计副驾驶会话（`DesignCopilotSession`），独立计量讨论调用额度并记录 `Attempt/Boot/PGID` 以支持崩溃恢复。
- **需求讨论与建单交接**：创建草稿即预探测仓库默认验证命令（`gitops.DetectDefaultTestCmd`），确认最新版本摘要后沿 `RESERVED → INIT_INTENT → INITIALIZED` 原子移交研发引擎并沿用稳定任务号 `disc-<id>`。
- **设计副驾驶**：问答基于当前活跃 `design.md` 哈希绑定，结构化提取 `suggested_note` 供用户暂存至待改清单，仅明确调用 `/design-copilot/submit` 后才追加 `decision.md` 并触发重新设计。

---

## 9. 安全模型与威胁缓解清单

| 威胁 | 防护措施 |
| :--- | :--- |
| 隔离工作区越权污染原仓、`/tmp` 或误推远端 | `ValidateRunsRoot` 拒绝 `/tmp`、`/private/tmp`、`$TMPDIR`、原仓内部；`git worktree add --detach` 隔离工作区与分支；`RunProcessGroup` 注入 `GIT_CONFIG_*` 阻断任意 `git push`；`RemoveWorktree` 同步清理 worktree 注册记录。 |
| 浏览器跨站伪造（本机免 Token 写接口） | 写接口同时校验：① 回环 `Host`（防 DNS Rebinding）；② `Sec-Fetch-Site` 与 `Origin` 同源；③ `HttpOnly; SameSite=Strict` + 表单/头 CSRF token。 |
| 非回环未鉴权或 Token 经命令行泄露 | 禁止明文 `--token` 参数；非回环强制 `FUGA_SERVE_TOKEN` 或 `0600` 非 symlink `--token-file`（≥ 16 字节），常量时间比对，缺失默认退出码 `2`（支持显式 `--init-token`）；6 位配对码 5 分钟有效且输错 5 次立即销毁。 |
| 恶意仓库 `.fuga.json` 劫持远程配置 | 大小写不敏感拦截项目级 `.fuga.json` 中的 `remote` 键并解码入无 `Remote` 字段视图，发现即报错。 |
| IM 未授权操作、旧卡误触或重放 | `allowlist.users` Fail-Closed + 可选 `allowlist.chats` + `<channel_id>:<event_id>` 原子持久化去重 + 卡片 `(task_id, transition_seq)` 校验与自愈刷新。 |
| 路径遍历 / 软链接逃逸 | `safeTaskIDRe` 校验 `task_id`、`ValidateRunsRoot` 校验根目录、枚举与读取均拒绝符号链接。 |
