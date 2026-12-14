# 技术方案｜Fuga（赋格）多 Agent 研发协作与远程控制架构

**对应需求基线**：[PRD.md](PRD.md)（v0.3）｜**用户手册**：[USER_GUIDE.md](USER_GUIDE.md)
**运行环境**：macOS · Git 2.50+ · Go 1.22+。CLI 后端准入门槛为最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`），实测版本号由 `Probe` 原样冻结到 `state.json`（见 [Q-004](../.ket/questions/Q-004.md)）。
**关联决策**：[ADR-002](../.ket/decisions/002-edge-dependencies.md) · [ADR-003](../.ket/decisions/003-ket-v3-migration.md) · [Q-001](../.ket/questions/Q-001.md)–[Q-009](../.ket/questions/Q-009.md)

---

## 1. 技术选型与依赖边界

| 维度 | 选型 | 理由与红线 |
| :--- | :--- | :--- |
| **语言与依赖（ADR-002）** | **Go 1.22+ 单二进制** | 核心 8 包（`config/state/gitops/provider/validator/prompt/engine/report`）与 `internal/serve` 严守 Go 标准库零第三方依赖；仅边缘适配层 `internal/serve/feishu` 克制引入官方飞书 SDK（`github.com/larksuite/oapi-sdk-go/v3@v3.14.0`），由 `internal/serve/boundary_test.go` 自动化守卫。 |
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
- **全局环境变量覆盖与可信仓库白名单**：`FUGA_SERVE_TOKEN`、`FUGA_FEISHU_APP_ID`、`FUGA_FEISHU_APP_SECRET`、`FUGA_FEISHU_NOTIFY_CHAT_ID` 仅全局生效；`remote.allowed_repos` 将合法短别名（`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`，大小写不敏感去重）映射为本机已存在目录（支持 `~/` 展开），空即 Fail-Closed 拒绝一切远程建单，且严禁在项目级 `.fuga.json` 中声明（Q-008）。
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
| `fuga serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--no-feishu]` | 启动按需前台 Web 控制台与飞书长连接服务 |

**统一退出码**：`0` = 正常完成或质量通过；`1` = 质量未通过、阻塞暂停（`WAITING_USER`）或校验失败；`2` = 参数/配置错误、非回环缺 Token、锁冲突或安全拦截（进程未退、模型非异构、越级 `resume`）。

---

## 7. 远程控制架构：`fuga serve`（`internal/serve`）

### 7.1 监听门禁、游标存储与任务枚举
- **监听与 Token 门禁**：仅 `127.0.0.1`、`::1`、`localhost` 视为本机回环。非回环监听不提供明文 `--token` 参数，强制按 `FUGA_SERVE_TOKEN` > `--token-file`（默认 `~/.fuga/serve.token`，强制非符号链接、`mode == 0600`、Trim 后 ≥ 16 字节）读取；缺失或不安全时退出码 `2` 拒绝启动。浏览器访问非回环控制台自动跳转 `/login`，以 Token 换取 `HttpOnly; SameSite=Strict` 会话 Cookie。
- **游标与去重状态（`~/.fuga/serve-state.json`，`0600` 原子写）**：维护 `TaskCursors[task_id]`（`last_transition_seq` / `last_task_status` / `last_quality_status`）与 `ProcessedEvents[event_id]`（定期裁剪 >7 天记录），二者共用同一互斥锁与单点原子写入器。首次扫描为历史任务播种基线避免历史事件洪泛；运行期新任务从 `seq=0` 正常投递；停机 `ctx` 取消中断批次时不提前推进游标。
- **任务枚举容错**：`ListTasks` 跳过非目录、软链接与非法名称（`safeTaskIDRe`）；校验 `st.TaskID == dirName`；单个任务损坏返回 `Corrupt: true` 占位项而不阻断列表。

### 7.2 HTTP API 契约

| Method & Path | 认证/安全要求 | 说明 |
| :--- | :--- | :--- |
| `GET /login` / `POST /login` / `POST /logout` | 非回环会话登录 | Token 换取 `HttpOnly; SameSite=Strict` Cookie 会话（常量时间比对） |
| `GET /` / `GET /tasks/{id}` | 非回环需认证 | SSR HTML 任务列表页与详情页（含 SSE 实时时间线与受控操作表单） |
| `GET /api/tasks` / `GET /api/tasks/{id}` | 非回环需认证 | JSON 列表与详情（原样 `state`、`active_reviews`、`delivery_markdown`、`active_job`） |
| `POST /api/tasks` | 非回环需认证 + 本机写 CSRF | `{repo_alias, base_ref?, template?, enable_design?, pause_after_design?, goal, test_cmd?, hook_env?}` → 仅接受 `remote.allowed_repos` 已注册别名，同步 `engine.Init` 并异步启动 `engine.Run`（`150ms` 预检），返回 `202 Accepted` |
| `GET /api/tasks/{id}/events` | 非回环需认证 | `?after_seq=<N>` 返回 JSON 数组；`Accept: text/event-stream` 返回 SSE 流（支持 `Last-Event-ID`，30s `: ping` 心跳） |
| `POST /api/tasks/{id}/ignore` | 非回环需认证 + 本机写 CSRF | `{finding_id, reason, report?}` → 同步调用 `engine.Ignore` |
| `POST /api/tasks/{id}/export` | 非回环需认证 + 本机写 CSRF | `{force?}` → 同步调用 `engine.Export` |
| `POST /api/tasks/{id}/resume` | 非回环需认证 + 本机写 CSRF | `{from?, rebind_models?}` → 前置锁/守卫预检 → 异步派发 `engine.Resume`，返回 `202 Accepted` |
| `POST /api/tasks/{id}/cancel` | 非回环需认证 + 本机写 CSRF | 中止当前 `serve` 进程托管运行中的任务并安全停止子进程组，返回 `202 Accepted` |
| `POST /api/tasks/{id}/commit` | 非回环需认证 + 本机写 CSRF | `{message?, branch?, new_branch?}` → 同步调用 `engine.CommitLocal` 在原仓本地合并提交或创建本地分支（不 push） |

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

## 8. 飞书自建应用长连接与交互卡片遥控（`internal/serve/feishu`）

### 8.1 出站通知触发规则与交互卡片按钮矩阵
- **通知分层（方案 A，ADR-006）**：
  - **主进度卡原地刷新**：`models_admitted`、`models_rebound`、`resume_started`、`stage_started`、`stage_completed`、`stage_needs_fix`、`finding_ignored` 通过飞书 `Im.Message.Patch` 原地刷新该任务主进度卡（`ServeState.TaskProgressCards`），展示任务标题、开发/评审 Agent 与模型绑定、适用阶段的进度与耗时、修订/调用预算、质量与工程验证结论，以及截断后的 `Summary`；托管 `RUNNING` 态提供带二次确认的「中止任务」按钮。
  - **告警/终态发新卡强提醒**：全部阻塞、失败、等待设计确认、取消与完成事件（含 `probe_failed`、`stage_failed`、`validation_failed`、`hook_blocked`、`verification_tamper`、`workspace_dirty`、`model_identity_violation`、`checkpoint_failed`、`rebind_rejected`、`task_waiting`、`task_cancelled`、`task_completed`等）新发独立告警卡并同步刷新主卡；抑制 `task_initialized`，同批次折叠紧邻终态/确认前的冗余 `stage_completed`。
  - **提交回执**。飞书执行本地提交前登记进行中的操作。Watcher 遇到 `local_committed` 或 `branch_committed` 时暂缓该任务从该事件起的游标推进，最多一分钟。同步返回成功结果卡或异步更新原卡、文本兜底成功后，用任务号、接收目标、事件序号、完整提交 SHA 生成回执键，复用 `ProcessedEvents` 持久化。命中回执只省略该交付的新卡，仍刷新主卡。缺少回执、持久化失败、进程中断或其他会话交付时照常提醒。
  - **会话路由**：飞书建单自动登记来源会话（`ServeState.TaskNotifyChats`）。直接建单的任务通知优先回推发起会话，其次使用全局 `notify_chat_id`。经需求讨论建立的任务只向经复核的原会话投递。
- **工程验证结论**：`status` 从同一份 `TaskDetail` 读取质量和验证结论。验证证据必须与当前检查点、验证命令哈希及证据规则哈希匹配。验证进程正在启动或运行时显示进行中。当前验证取消记录与状态序号匹配时显示已取消。验证前工作区不一致由事件诊断说明，只有状态快照的 `status` 在无验证证据时显示「暂无当前验证结论」。
  - Watcher 优先采用事件明确记录的验证结果，再读取任务 ID 和非零 `transition_seq` 均匹配的状态。历史事件仅凭自身事实显示结论。无原因码的旧 `test/stage_completed`，以及事件本身为 `delivery/task_completed`、任务已完成且质量通过或接受风险的记录，可显示验证通过。无法判定时显示「暂无该事件的验证结论」。
  - 主进度卡与告警共用诊断。验证事件的未知原因码按事件类型回退到固定文案，且遵循 [ADR-007](../.ket/decisions/007-feishu-verification-conclusion-only.md)（[Q-010](../.ket/questions/Q-010.md)）仅展示固定中文诊断，不读取或追加原始 `Summary`；非验证事件继续按 ADR-006 截断后另行显示 `Summary`。
  - 完成卡和强制导出卡在操作按钮前显示质量与验证结论。控制台链接不可用时提示在任务所在主机查阅证据。导出或本地提交回刷采用操作返回的状态计算验证结论。
- **按钮渲染矩阵（Card JSON 1.0 `action` 组件）**：

| 任务状态条件 | 渲染按钮 | 样式与二次确认 |
| :--- | :--- | :--- |
| `TaskStatus == RUNNING && CanCancel` | **中止任务（Cancel）** | `danger`，附飞书原生 `confirm` 二次确认弹窗 |
| `TaskStatus ∈ {WAITING_USER, FAILED}` 且无阻塞 | **恢复任务（Resume）** | `primary`，无弹窗 |
| `CandidateAvailable && TaskStatus == COMPLETED && QualityStatus ∈ {PASSED, ACCEPTED_WITH_RISKS}` | **本地合并提交** + **新建本地分支** + **导出补丁** | 本地合并提交（`primary`）与新建本地分支（`default`）均附原生 `confirm` 弹窗（仅本地提交，严禁 `git push`）；已提交后自动隐藏提交按钮 |
| `CandidateAvailable && (TaskStatus != COMPLETED \|\| QualityStatus ∈ {FAILED, PENDING})` | 「更多操作」→ **强制导出（--force）** | `danger`，附飞书原生 `confirm` 二次确认弹窗 |

- 所有按钮与表单提交按钮 `value` 使用扁平字符串 KV：
  - 任务按钮：`{"fuga_action":"resume|export","task_id":"...","transition_seq":"<N>","force":"true|false"}`；
  - 新建任务表单卡片（`BuildCreateTaskCard`，`fuga_create_form`）：包含 `repo_alias`（单仓自动预选）、`mode`（`feature` / `feature_design` / `bug`）、`goal`、`target_files` 与提交按钮（`{"fuga_action":"create_task"}`）；
  - 阻塞卡片内嵌忽略表单（`fuga_ignore_form`）：当 `actionNote == ""`、`len(Blocking) > 0` 且 `TaskStatus != "RUNNING"` 时，空闲任务优先渲染 `form`，隐藏主恢复与交付按钮，含 `finding_target`（值 `attempt_id|finding_id`，单条阻塞自动预选）、`reason` 与提交按钮（`{"fuga_action":"ignore","task_id":"...","transition_seq":"<N>"}`）。

### 8.2 卡片回调与菜单事件安全链
同一条 WebSocket 长连接（`oapi-sdk-go/v3@v3.14.0`，`ws.Client.Start(ctx)` 原生响应取消）在 `BuildEventDispatcher` 中注册 `OnP2CardActionTrigger`（提取 `Action.Value` 与 `Action.FormValue`）及 `OnCustomizedEvent("application.bot.menu_v6", ...)`。飞书通道启用时默认注册 `OnP2MessageReceiveV1`，只处理授权用户的单聊讨论输入。配置 `remote.feishu.discussion.enabled: false` 可取消该订阅处理。讨论的 Agent 和模型由全局 `remote.feishu.discussion.provider` 选择。菜单处理器只解码分发、鉴权与去重所需字段，以兼容平台事件样例中的字符串 `timestamp`。该版本的 `OnP2BotMenuV6` 将此字段解码为整数。 [Lark 菜单事件样例](https://open.larksuite.com/document/uAjLw4CM/ukTMukTMukTM/bot-v3/bot-customized-menu)

1. **卡片回调的安全守卫顺序**：
   - `HasProcessedEvent(event_id)` 幂等防重放预检；
   - `allowed_open_ids` 白名单校验（**空即 Fail-Closed 全拒绝**，含只读任务详情）；
   - 可选 `allowed_chat_ids` 会话校验（未授权点击仅返错误 `Toast`、**不改原卡片、不泄密**，并在本地 `slog` 打印 `open_id`/`chat_id` 便于首次配置白名单）；
   - （`resume`/`export`/`ignore` 卡片回调）比对 `state.json` 的 `TransitionSeq`：若 `current.TransitionSeq != cardSeq`，**不执行写操作**，返回过期 `Toast` 并同步回刷原卡片移除按钮与表单；
   - （`create_task`/`ignore` 表单回调）必填项校验前置在 `ClaimEvent` 之前，缺失仅返警告 `Toast`、不消费 `event_id` 也不替换卡片，允许用户补填后原地重试；
   - `ClaimEvent(event_id)` 原子落盘 `~/.fuga/serve-state.json` 后再执行业务动作。
2. **任务列表和任务卡片**：任务列表卡片按更新时间分页，显示任务标题、状态、阶段及质量结论。`task_list` 翻页，`task_open` 读取最新任务并原地替换卡片，显示进程状态、工程验证结论及待处置阻塞项。通知与任务详情通过 `appendTaskActions` 共用状态判断。阻塞时显示忽略原因表单，完成后突出交付。若有高级操作，`task_more` 重新读取状态，在原卡展开恢复阶段、重绑模型、自定义提交或强制导出。
   - `design_chat_start` 绑定原单聊、卡片消息、任务号、状态序号、设计版本及内容哈希。与需求讨论互斥，按同一持有人快照去重并保存。以“问：”开头或以问号结尾的消息进入独立问答历史。“意见：”优先指定为意见。问答使用受限讨论适配器、独立调用计数及相同进程登记和恢复逻辑，输入仅含经哈希校验的设计稿前 24000 字、本次问答和意见。输出只允许 reply，不可写入决策。逐条追加或撤回会作废旧核对令牌。发“核对意见”会发送核对卡，回执成功后仅最新卡可提交。`design_chat_review` 返回完整原文与一次性令牌。仅 `design_chat_submit` 经原生确认、校验并消费当前令牌后，才能持任务锁复核待确认状态和设计、决策文件哈希，追加 `decision.md` 并自动恢复。恢复失败时提示从列表恢复。切换讨论、退出、重启或闲置 30 分钟时清空未提交草稿。
   - 设计确认卡概要与设计稿预览共用 `active_design_path`。预览在后台分页发送，正文总计最多 24,000 字符，每段最多 2,800 字符。超限提示查阅控制台或本地产物，分页卡片发送失败时降级为文本。
   - 旧 Diff、验证日志和交付报告预览按钮通过鉴权后仅返回停用 Toast。详细证据仍可在 Web 控制台及本机查阅，Web 任务详情继续返回 `delivery_markdown`。
3. **卡片回调 3 秒超时兜底与原地刷新（`CardActionHandler`）**：
   - `create_task`：在受管异步 goroutine 中调用 `CreateAndStart`，复用 `1500ms` 同步窗口 + `PatchCard` / `SendText` 降级回刷模式；快速完成同步替换为结果卡片（移除表单），超时未完先替换为初始化中状态卡片防连点，完成后异步调用 `Im.Message.Patch` 回刷结果卡片（Patch 失败则降级补发文本消息）；同步窗口内失败仅返错误 `Toast` 保留表单内容便于修正；
   - `ignore`：同步调用 `Ignore` 后重读任务详情原地刷新原卡片——仍有阻塞项时更新为最新 `transition_seq` 与剩余下拉项，全部清空时自动去掉忽略表单并保留最新 `transition_seq` 的一键 `Resume` 按钮；
   - `resume`：同步完成 `StartResumeWithOptions` 前置校验，返回 `Toast` 并回刷原卡片（移除按钮、附加结果 note）；
   - `export`：在受管异步 goroutine（随 `SIGTERM` 优雅等待）中执行，回调主路径等待 `1500ms` 同步窗口（互斥锁协调切换防止边界竞态）：窗口内完成则直接返回终态 `Toast` + 更新卡片；超时未完先返回「已受理导出」`Toast` 与进行中卡片，后台完成后异步调用 `Im.Message.Patch` 回刷原卡片（Patch 失败则降级补发文本结果消息）。
4. **菜单推送（`application.bot.menu_v6`）**：精确匹配事件键 `new`、`list`、`repos` 或 `help`，校验非空 `header.event_id` 和 `event.operator.operator_id.open_id`，并检查 `allowed_open_ids`。`new` 还要求有可选仓库。事件缺少 `chat_id`，所以 `allowed_chat_ids` 非空时 Fail-Closed 拒绝并记录启动诊断。
   - 由 `ActionService.Jobs()` 受理后台任务，事件回调随即结束，由 SDK 应答。停机时若任务未受理，记录事件 ID 并结束。后台任务调用 `Watcher.ClaimEvent` 原子落盘，去重或落盘失败时结束处理。
   - 认领成功后，`new` 在讨论开启时发送讨论入口，关闭时复用 `BuildCreateTaskCard` 发送交互表单，表单提交走独立鉴权的 `create_task` 回调。`list` 返回可选任务的列表卡片。`repos` 与 `help` 返回文本结果。响应通过现有 REST 客户端按点击者 `open_id` 发送，随服务停机取消。出站失败记录事件 ID 和可用的飞书错误码，保留认领记录。

### 8.3 需求讨论与建单恢复

需求讨论是任务的首个用户可见阶段 `discussion`。开启时由讨论 ID 派生稳定的 `disc-<id>`，确认后沿用该 ID 预留执行任务。讨论和引擎执行各自持久化。入站校验应用、租户、用户、单聊会话及白名单。无活动讨论且只有一个授权仓库时，第一条普通单聊需求与开会话、认领消息同次落盘。已知操作短语、斜杠命令或仓库不唯一时只限频发送入口，正文不落盘。旧引用不创建讨论。入口卡绑定发送回执的会话和消息 ID，草稿操作还核对版本。快捷建单表单只消费一次，补充、切换和重启使旧卡失效，引用回复只接受最新讨论消息。纯文本回执与操作卡 ID 分开保存，引用文本不能授权卡片操作。

按所有者保存到 `~/.fuga/discussions/<owner_hash>/state.json`。目录权限为 `0700`，文件权限为 `0600`。事件去重、活动草稿、版本和待发标记在同一个快照原子写入。重启后旧卡失效，需要确认的活动卡片重新投递，已送达的普通追问不重复发送。暂存稿通过入口恢复。普通草稿按保留期限清理，未决建单和进程待核对记录保留。

飞书、Web 和默认 CLI 列表按相同任务 ID 合并讨论与执行记录。交接中已有执行快照时优先展示执行进度，交接不明时保留待核对提示。讨论阶段按处理进度映射到 `RUNNING` 或 `WAITING_USER`，质量为 `PENDING`。讨论调用与研发调用各自计量。确认后从 `discussion_source` 显示首阶段确认版本，不将讨论加入引擎的 `StageOrder`、恢复选项、事件游标或 `prune`。

讨论记录在原单聊通过 `discussion_inspect` 查看。按输入序号保存已采纳的分析摘要，旧会话只显示现存输入和最近一次分析。翻页不改活动会话、确认版本或保留期。恢复操作校验查看消息 ID 与版本，重新绑定操作卡。Web 与 CLI 在讨论期间只展示状态和计数等元数据，不提供讨论正文或研发写操作。

入口回调原地显示聊天提示。设置、固定基线、重试和确认启动将原消息 ID 记入待投递记录，旧版本立即失效，后台完成后优先 PATCH，失败才补发并绑定新消息 ID。放弃草稿只在按钮上保留一次原生确认。后台先解析基线，再处理待分析输入，最后只投递当前版本的结果。日常追问使用飞书原生文本，带下一步提示。“查看草稿”只请求操作卡，不进入模型上下文。“按建议整理”“完成这个任务”等表达会在分析输入中标记 `draft_requested`，建议作为待核对的方案写入草稿。若模型仍有问题，显示手动编辑和处理待决项的入口。未回答的问题和阻塞项均阻止启动。失败重试取决于分析结果与预算，独立于资料覆盖提示。

分析只从固定提交读取白名单内的普通文本，每轮最多 64 KiB，跳过链接、二进制、敏感文件和未生效的 KET 规则。引用须能定位到实际提供的文件和行号。受限适配器使用私有目录和最小环境，关闭宿主工具和 MCP。探测、分析和重试占用独立讨论额度。变更 Agent、模型或推理档位时重新验证身份，沿用原草稿调用计数。迟到结果不得覆盖新输入。

确认事务要求目标、范围、可验证的验收条件与有效执行设置齐备，且已处理补充和待决问题。事务核对 `READY`、卡片版本和摘要后，冻结需求来源、执行设置和唯一任务号。服务在调用引擎前复核授权、仓库、配置和基线。基线前移后，用户可固定原提交或更新基线再确认新版。建单保留目标、范围、约束、非目标及验收条件，并使用已确认的验证命令。

| 交接记录 | 恢复行为 |
| --- | --- |
| `RESERVED`，任务路径不存在 | 复核授权与冻结配置后沿用预留任务号。先持久化原会话路由，再记录 `INIT_INTENT` 并初始化 |
| 已有任务路径或已记录 `INIT_INTENT` | 只核对已有任务的来源、正文、基线、执行设置及进程状态。匹配时补记关联，从任务详情查看或恢复 |
| 初始化意图已落盘但任务缺失，或证据不匹配、路由冲突、权限撤销 | 标记 `UNCERTAIN` 并保留现场，等待本机核对 |
| `INITIALIZED` | 重启仅恢复建单回执或提供任务入口，后续沿用正式任务的恢复流程 |

首次启动作业之前持久化任务关联。讨论回执和正式任务进度分别投递。讨论建单的进度通知校验原会话指纹和当前白名单，路由缺失、冲突或撤权时停止投递。

---

## 9. 安全模型与威胁缓解清单

| 威胁 | 防护措施 |
| :--- | :--- |
| 隔离工作区越权污染原仓、`/tmp` 或误推远端 | `ValidateRunsRoot` 拒绝 `/tmp`、`/private/tmp`、`$TMPDIR`、原仓内部；`git worktree add --detach` 隔离工作区与分支；`RunProcessGroup` 注入 `GIT_CONFIG_*` 阻断任意 `git push`；`RemoveWorktree` 同步清理 worktree 注册记录。 |
| 浏览器跨站伪造（本机免 Token 写接口） | 写接口同时校验：① 回环 `Host`（防 DNS Rebinding）；② `Sec-Fetch-Site` 与 `Origin` 同源；③ `HttpOnly; SameSite=Strict` + 表单/头 CSRF token。 |
| 非回环未鉴权或 Token 经命令行泄露 | 禁止明文 `--token` 参数；非回环强制 `FUGA_SERVE_TOKEN` 或 `0600` 非 symlink `--token-file`（≥ 16 字节），常量时间比对，缺失即退出码 `2`。 |
| 恶意仓库 `.fuga.json` 劫持飞书配置 | 大小写不敏感拦截项目级 `.fuga.json` 中的 `remote` 键并解码入无 `Remote` 字段视图，发现即报错。 |
| 飞书未授权操作、旧卡误触或重放 | `allowed_open_ids` Fail-Closed + 可选 `allowed_chat_ids` + `event_id` 原子持久化去重 + 卡片 `(task_id, transition_seq)` 校验与回刷去按钮。 |
| 路径遍历 / 软链接逃逸 | `safeTaskIDRe` 校验 `task_id`、`ValidateRunsRoot` 校验根目录、枚举与读取均拒绝符号链接。 |
