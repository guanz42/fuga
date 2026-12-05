# 技术方案 v0.1｜Fuga（赋格）多 Agent 研发协作 CLI（Go 栈）

**项目名称**：Fuga（赋格）｜**代码仓库**：`fuga`（备选 `fuga-dev`）｜**CLI 命令**：`fuga`  
**对应需求基线**：[PRD.md](PRD.md)（v0.1）
**运行环境**：macOS · Git 2.50+ · Go 1.22+。CLI 后端准入门槛为最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`，源自 G0 实测）；当前实测与最近一次全链路烟雾环境为 `codex-cli 0.174.0` · `claude 2.1.336`，实测版本号由 `Probe` 原样冻结到 `state.json`（见 [Q-004](../.ket/questions/Q-004.md)）。  
**规划建设周期**：5–8 人日（首版交付单二进制 CLI，零数据库、零常驻服务、零通用编排引擎，核心引擎天然预留未来手机远程控制扩展位）

## 1. 技术选型与演进架构

| 维度 | 选型 | 理由 |
| :--- | :--- | :--- |
| **语言与运行时** | **Go 1.22+（标准库为主，单二进制零运行时依赖）** | 编译出单个 `fuga` 二进制直接放入 `PATH`，彻底消除 Python/Node 运行时漂移；强类型 `struct` 管好 `state.json`/`findings.json`；后续加 `fuga serve`（手机 Web/PWA）或 IM Bot 遥控时后台常驻仅占 15–30MB 内存。 |
| **状态与事件流** | **本地文件（Markdown + JSON + `events.jsonl`）** | 单任务目录 `~/.fuga/runs/<task-id>/`，原子写入（写 `.tmp` → `Sync` → `os.Rename`）；追加式 `events.jsonl` 让今日 CLI 打印与未来手机端 SSE/Bot 推送共用同一数据源。 |
| **引擎与交互解耦** | **`internal/engine` 纯 Go 控制接口** | 所有操作（`Init/Run/Resume/Ignore/Status/Export`）收发 struct，**绝不在核心层读终端 `stdin`**；今日 `cmd/fuga` 调它，未来远程 Web/IM Bot 直接复用同一套方法，核心代码零重写。 |
| **工作区隔离** | **`git clone --local --no-hardlinks` + 移除 remote + 后端原生沙箱** | 严格存放在 `~/.fuga/runs/`（**严禁 `/tmp` 或 `$TMPDIR`**），避免 Codex `workspace-write` 放行 `/tmp` 导致的跨任务污染。 |
| **进程组控制** | **`exec.Command` + `SysProcAttr{Setpgid: true}`** | `state.json` 记录 `active_pgid`，超时或中断通过 `syscall.Kill(-pgid, SIGTERM/SIGKILL)` 清理并复核该进程组，退出状态未知时阻断恢复。 |
| **产物传递** | **Codex `-o <file>` / Claude `--output-format json`** | G0 实测本机 Codex 会向 stdout 输出本机 hooks 日志，因此**严禁直接从 Codex stdout 解析 JSON**。 |

## 2. 系统架构与代码目录

```text
fuga/
  go.mod
  cmd/
    fuga/
      main.go                 # 薄 CLI 层：子命令解析、参数校验、调用 internal/engine、退出码映射
  internal/
    config/
      config.go               # 配置加载（~/.fuga/config.json < .fuga.json）、runs_root 路径安全校验
    state/
      state.go                # 强类型 TaskState、原子落盘、events.jsonl 追加、安全恢复与质量状态纯函数
    gitops/
      gitops.go               # 独立克隆(--no-hardlinks)、checkpoint commit、篡改检测、Tree SHA 补丁重建
    provider/
      provider.go             # Provider 接口、进程组超时/中断管理、CodexAdapter、ClaudeAdapter、异构核对
    validator/
      validator.go            # findings.json / design-review.json 强类型校验、目标版本与文件行号核对
    prompt/
      prompt.go               # 5 个阶段固定 Prompt 模板渲染（design/design-review/dev/code-review/fix）
    engine/
      engine.go               # 无 UI 依赖的核心编排引擎：顺序模板、双评审 <2 轮闭环、多变更安全恢复
    report/
      report.go               # delivery.md 渲染与终端状态摘要输出
```

> **未来远程控制演进（不在首版范围内）**：后续只需新增 `internal/remote/`（如 `fuga serve` HTTP/SSE + `go:embed` 移动端网页，或 Telegram/飞书 Bot 适配器），直接调用 `internal/engine` 并订阅 `events.jsonl` 即可实现手机远程发任务、收阻塞通知、写 `decision.md` 与点击继续。

## 3. 后端 CLI 接入契约（基于 G0 实测）

### 3.1 角色与实测安全命令映射

| 角色 | 默认后端 | 实际执行命令 | 产物与用量提取 |
| :--- | :--- | :--- | :--- |
| **Developer / Designer (Agent A)** | `codex` | `codex exec -s workspace-write [-m <model>] -o <out_file> -`（Prompt 走 stdin，`Dir=repo/`） | 读 `<out_file>`；从 stdout/stderr 正则提取 `model:` 与 `tokens used` |
| **Code / Design Reviewer (Agent B)** | `claude`（默认）或 `codex`（备选） | **Claude**：`claude -p <prompt> --disallowedTools "Edit,Write,Bash" --output-format json [--model <model>]`<br>**Codex**：`codex exec -s read-only [-m <model>] -o <out_file> -` | **Claude**：解析末行 JSON envelope 提取 `result`、`total_cost_usd`、`usage`、`session_id`；<br>**Codex**：从 `<out_file>` 提取 JSON 块 |

**角色准入与模型身份（AC-02）。** 引擎只依赖角色能力和标准化结果。按已验证的 CLI 版本与有效权限配置选择适配器。开发需要限定目录写入；评审需要独立新会话和只读访问。适配器负责命令、权限映射、产物提取和模型身份归一化。新后端通过编译期注册，沿用相同的状态机。归档中 Claude Code 路由到 DeepSeek 是执行后端与实际模型不同的一个实例。

1. 在第一次业务调用前分别执行一次只读探测，默认模型配置允许为空。探测采用与正式调用一致的后端、模型选择及路由配置。版本准入采用最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`）+ 必需权限参数组合 + 可信元数据实测可解析校验（不锁死 patch 版本，实测版本号冻结到 `state.json`）；权限配置与已验证组合不符或元数据无法解析即阻断。
2. 每个适配器须标明经该 CLI 版本样本核验的身份来源，例如后端产生的运行头或按模型列出的结构化用量元数据。记录后端、版本、请求模型、归一化实际模型和来源。忽略提示正文、模型自述和 hooks 的同名字段。别名只按已验证的映射归一；无法排除同一模型或出现多个不可唯一归属的模型即视为未知。
3. 双方身份明确且不同后冻结到任务。每次调用复核实际身份与冻结值；未知、相同、漂移或缺少可信元数据则保留原始日志、暂停当前阶段，相关产物不入账为有效证据。若可写调用已改动副本，隔离该次改动并恢复阶段前候选，再允许重试。后续恢复须满足原身份约束；改变模型组合须新建任务。评审 Prompt 向 Reviewer 明确注入冻结后的归一化 `ActualModel`，评审报告中的 `reviewer_model` 字段必须与该值精确一致。

### 3.2 进程组生命周期与安全停止（AC-09）

对同一任务串行提交状态变更；并发互斥与子进程组守卫分为两层职责：

- **本地独占写锁（CLI 并发互斥）**：在任务目录下使用常驻锁文件 `<task-dir>/task.lock`，通过标准库 `syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)` 非阻塞加锁。`run`、`resume`、`ignore`、`export` 均须获取该独占写锁；`status` 只读经原子替换的 `state.json`，不加锁。退出时仅解锁并关闭 fd，**永不 `unlink` `task.lock`**，避免 inode 分裂。获锁后截断写入轻量 JSON 诊断信息（`pid`、`command`、`started_at`、`boot_id`），仅用于锁冲突提示，不作为锁有效性判定依据。由于进程退出、`SIGKILL` 或系统重启时内核会自动释放 `flock`，且 Go 打开文件默认带 `O_CLOEXEC`、子进程不会继承锁 fd，因此不存在手工陈旧锁清理与 PID 复用误判；若主进程在子进程存活时崩溃，后续 `resume` 获锁后立即进入下方第 4 条 `state.json` 进程组核验并被拦截。遇 `EWOULDBLOCK`/`EAGAIN` 或其他 `flock` 系统错误时遵循 Fail-Closed：**严禁修改 `state.json` 或 `events.jsonl`**，向 stderr 打印持锁信息（不可读时降级提示）或错误原因，并返回退出码 `2`。

所有外部命令使用独立进程组。启动协议如下。

1. 在启动前原子记录尝试 ID、当前系统启动标识及 `LAUNCHING`。属于 Agent 的调用同时预占预算。预登记失败时停止，尚无新进程。
2. 用 `Setpgid: true` 启动；`Start` 明确失败可写回 `IDLE`。启动成功即原子登记 PID/PGID 为 `RUNNING`。登记失败时，持有进程句柄的引擎立即终止新组、回收子进程并复核退出。如无法持久化结果，保留原预登记，恢复时按未知处理。
3. 正常退出、超时、中断和登记失败共用退出核验。使用文件承接子进程输出，避免组内后代持有输出管道使主进程的 Wait 一直等待。终止时向组发 TERM，宽限期后仍存活则发 KILL，再次限时检查；对直接子进程执行 Wait。探测结果区分存活、已退出、未知。仅 `ESRCH` 表示所查组不存在，权限错误等归入未知。只有确认整个组退出才清空登记，清理失败写入 `UNKNOWN` 并暂停。
4. 恢复时先核验旧组，存活或无法确认时拒绝。主进程在身份登记前崩溃，可能只有尝试 ID 并无 PGID，此时禁止凭空 PGID 放行。已确认系统重新启动可证明旧组已退；记录解除依据再继续。对历史记录中缺失启动标识的未知状态，保留任务与日志供人工核实，不能仅靠重试或编辑计数解除。恢复逻辑不向身份未经确认的历史 PGID 发终止信号。

## 4. 工作区隔离、快照与完整补丁验证（`internal/gitops`）

### 4.1 独立副本初始化（AC-01 / AC-14）
```bash
git clone --local --no-hardlinks "<orig_repo>" "~/.fuga/runs/<task-id>/repo"
git -C "<repo>" checkout "<base_sha>"
git -C "<repo>" remote remove origin
```
初始化后通过 Go `os.Stat` + `syscall.Stat_t.Nlink` 遍历 `.git/objects` 中的普通文件，确认所有对象文件硬链接数为 `1`，并校验 `git remote -v` 输出为空。

### 4.2 本地 Checkpoint Commit 与 Tree SHA 补丁校验（R-01 / AC-13）
1. 每次 Dev / Fix 完成后在隔离副本中 `git add -A`，有变更则 `git commit -m "fuga-checkpoint: v<N>"`，记录 `checkpoint_sha = git rev-parse HEAD` 与 `checkpoint_tree = git rev-parse HEAD^{tree}`。
2. 导出 `git diff --binary <base_sha>..<checkpoint_sha>` 至 `candidate.patch`。
3. 在 `<task_dir>/verify-tmp/` 克隆并检出干净 `<base_sha>` → `git apply --index candidate.patch` → 比较 `git write-tree` 与 `checkpoint_tree`；仅两者完全一致才通过，随后删除 `verify-tmp/`。

### 4.3 双向防篡改、验证前后一致性与写入边界（R-02 / AC-05 / AC-11）
- **设计评审防篡改**：评审前备份 `design.md` 并计算 SHA-256，评审后哈希变化则判本轮设计评审失效并自动还原备份。
- **代码评审 & 工程验证前后一致性（白名单仅限未跟踪产物）**：执行前后分别检查 `HEAD == checkpoint_sha` 与 `git status --porcelain --untracked-files=all`：
  - **已跟踪文件与 Git 索引零豁免**：任何非 `??` 状态行（修改、删除、重命名、暂存区变化，即便路径命中 `dist/*` / `build/*` 等 `ignore_build_globs`）均直接判为正式候选被篡改，保存 `v<N>/tamper.diff` 并使本轮失效；
  - **未跟踪文件按白名单过滤**：仅对 `??` 开头的未跟踪路径应用 `ignore_build_globs`（如构建缓存、`__pycache__/*`），未命中白名单的新增未跟踪文件同样判为失效。
  - 处置策略：Reviewer 篡改时自动 `git reset --hard <checkpoint_sha> && git clean -fd` 还原并判本轮失效；工程验证篡改时保留差异并暂停为 `WAITING_USER` 提示排查。
- **工程验证命令写入边界说明**：首版不为项目 Build/Test/Lint 脚本自研容器沙箱，验证命令以当前用户权限在 `cmd.Dir = repo`（`~/.fuga/runs/<task-id>/repo`）下执行；原仓零修改承诺在工程验证阶段以用户信任候选实际执行的验证脚本（含本轮改动）遵守写入边界为前提。

## 5. 状态数据模型、事件流与核心算法（`internal/state`）

### 5.1 `state.json` 与 `events.jsonl`（恢复权威源约定）
`state.json` 关键字段与 PRD v0.1 完全一致，包含 `task_status`（`RUNNING/WAITING_USER/COMPLETED/FAILED`）、`quality_status`（`PENDING/PASSED/ACCEPTED_WITH_RISKS/FAILED`）、`process_state`（`IDLE/LAUNCHING/RUNNING/UNKNOWN`）、`active_pid/active_pgid`、`active_design_path`（启用设计阶段时的当前生效 `v<N>/design.md` 单一路径）、`ignored_findings`、`candidate_available`、`design_revision_count`、`code_revision_count`、`hashes`（含 `task_spec`、`test_cmd`、`test_rule`、`decision_md`、`design_md`）、`agent_calls_used`、`max_agent_calls`、`completed_stages`、`evidence`（当前快照的评审/验证/补丁绑定记录）、`models` 与 `stage_history`。

**状态与事件流崩溃恢复口径**：`state.json`（经 `.tmp` → `Sync` → `os.Rename` 原子替换）是恢复与状态判定的**唯一权威源**；`events.jsonl` 为追加式通知/审计流。每次跃迁分配单调递增的 transition_seq，状态和事件使用同一序号。在处理下一次跃迁之前先补齐上次缺失事件；重复恢复按序号去重。每次状态跃迁先原子提交 `state.json`，再追加 `events.jsonl`；若在两者之间崩溃，下次 `resume` 严格以 `state.json` 为准，并追加一条 `state_reconciled` 事件补齐轨迹。

每次阶段开始、完成、暂停或出错，向 `events.jsonl` 追加一行标准事件（为未来手机远程 SSE / IM Bot 推送铺路）：
```json
{"ts":"2026-12-03T21:50:12+08:00","task_id":"T-01","transition_seq":7,"version":1,"stage":"review","event":"stage_blocked","summary":"发现 2 条 HIGH 问题，已达修订上限等待人工确认","quality_status":"PENDING"}
```

### 5.2 修订上限和任务预算（AC-08）

`max_revisions` 默认 2，只接受 0、1、2。设计与代码各自计数。任务初始化冻结正整数 `max_agent_calls`（默认 16）。完整设计与代码流程各最多 3 次产出和 3 次评审，加两个首次模型探测共 14 次，默认另留 2 次尝试余量。每次模型探测、生成、评审及重试均占一次；本地 Git 和验证命令不占模型额度。

只有有效评审仍有 OPEN 的 HIGH/CRITICAL 才启动自动修订。需要新的 Agent 调用时，先检查 `agent_calls_used < max_agent_calls`；开始新修订还须检查对应 `revision_count < max_revisions`。在同一次启动预登记中持久增加调用计数，并给新修订分配轮次。同一未完成修订的重试沿用该轮次，但重新占用调用额度。已预占的额度在启动失败或中断后保留。额度不足置 WAITING_USER，展示剩余额度与原因；人工处置、查看和导出仍可用。全部恢复入口沿用原额度。

### 5.3 多变更安全恢复纯函数（AC-09 / AC-10）
`task.md` 拆分为两个独立哈希：`TaskSpec`（剔除 `## Verification Command` 区块后的目标/不做事项/验收清单 SHA-256）与 `TestCmd`（提取出的验证命令 SHA-256）。恢复起点始终取**首个尚未完成的必要阶段**与**输入变化使之失效的最早阶段**两者中的较早者：

```go
var StageOrder = []string{"design", "design-review", "dev", "review", "test"}

func FirstUnfinishedStage(st TaskState) string {
    required := []string{"dev", "review", "test"}
    if st.EnableDesignStage {
        required = []string{"design", "design-review", "dev", "review", "test"}
    }
    for _, s := range required {
        if !st.IsStageValidlyCompleted(s) {
            return s
        }
    }
    return "" // 所有必要阶段均已完成
}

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

返回空起点时，只补做当前候选尚未完成的补丁重建与导出；已有完整交付则直接返回。重新执行任一阶段前先使依赖它的后续证据失效。仅验证命令或测试证据规则改变时从 test 重跑。阶段中的定向修订和复审保留当前轮次及未完成尝试。

### 5.4 质量状态判定纯函数与测试证据确认（R-06 / AC-11 / AC-12）
质量状态必须基于绑定当前快照的结构化证据判定，避免“缺少评审或复用旧快照”被误判为零发现通过：

```go
type QualityEvidence struct {
    DesignRequired         bool // 是否启用设计闭环
    DesignReviewValid      bool // 存在绑定当前 design_hash 的有效 design-review.json 且无未解决阻塞项
    CodeReviewValid        bool // 存在绑定当前 checkpoint_sha 的有效 findings.json
    OpenBlocking           int  // 当前快照未解决的 CRITICAL/HIGH 数
    IgnoredBlocking        int  // 当前快照用户明确 IGNORED 的 CRITICAL/HIGH 数
    TestsRan               bool // 当前 checkpoint_sha 已执行工程验证
    TestsPassed            bool // 退出码 == 0 且验证前后工作区一致性通过
    TestsExecutedConfirmed bool // 已确认实际执行用例数 > 0（非 0 tests matched）
    PatchAttempted         bool // 当前候选已有一次完成的重建结果
    PatchVerified          bool // 独立验证区 Tree SHA 与当前 checkpoint_tree 一致
}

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

工程验证结果绑定 checkpoint、验证命令和证据规则哈希。只解析本次运行的测试输出。内置解析器累计已实际执行且成功的测试，例如 `go test -json` / `go test -v` 中具名用例的通过记录，或 pytest、Jest、Vitest 的非零通过数；对于普通 `go test ./...`（无 `-v`/`-json`），排除 `[no test files]`、`[no tests to run]` 与 `testing: warning: no tests to run` 后出现至少一个通过包行时记 `ExecutedConfirmed=true`、`ExecutedCount=null`（如需严格拦截包内全 `t.Skip`，建议使用 `-v`/`-json` 或 `test_evidence_regex`）。单个包零用例不否定其他包的有效用例。全部跳过（在可识别格式下）、零用例、无法识别输出或命令退出非零均判失败；自定义命令可用 `test_evidence_regex` 匹配项目输出的正向执行证据。原始日志和采用的规则随尝试归档。

### 5.5 Finding 处置（AC-07 / AC-12）

每次评审归档独立报告，以任务内唯一的 `attempt_id` 标识。同轮重试另存 `v<N>/attempts/<attempt_id>/`；状态指向有效报告的实际路径。引擎把人工决定追加到状态中，键为（评审阶段、design_hash 或 checkpoint_sha、attempt_id、Finding ID）。status 输出当前有效报告引用。省略 --report 时，只有该 ID 在此任务的报告历史中唯一且属于当前有效报告才可处置；历史同号时提示选择 status 列出的当前报告。显式指定的报告须仍有效，引用过期、歧义或目标不一致均拒绝。重复相同决定幂等。新报告的同号项初始为 OPEN；独立复审或验证证据才能确认 FIXED。有效设计和代码报告的忽略项均计入最终质量判定。

## 6. CLI 命令面设计

| 命令 | 用途 |
| :--- | :--- |
| `fuga init <repo> --base <sha> --template <bug\|feature> [--design] [--pause-after-design] --goal "..."` | 在 `~/.fuga/runs/<task-id>/` 初始化独立副本、`task.md`、`state.json`、`events.jsonl`（启用设计时 0 阻塞默认自动进入 `dev`，传 `--pause-after-design` 则暂停等待人工确认） |
| `fuga run <task-id>` | 按模板顺序运行全部阶段，直至 `COMPLETED` 或 `WAITING_USER` |
| `fuga resume <task-id> [--from <stage>]` | 确认原进程组退出 → 多变更哈希校验最早阶段 → 继续运行 |
| `fuga ignore <task-id> <F-ID> [--report <attempt-id>] --reason "..."` | 将指定阻塞 Finding 标为 `IGNORED` 并记录原因（不篡改原始证据） |
| `fuga status <task-id>` | 打印 `task_status`、`quality_status`、修订轮次、最新 Finding 与耗时/费用 |
| `fuga export <task-id> [--force]` | 刷新 `delivery.md` 与经过 Tree SHA 校验的 `candidate.patch`（`--force` 可导出失败候选，保留现有 `task_status`、`quality_status=FAILED` 与原始失败证据，退出码为 `1`） |

## 7. 实施拆解（5–8 人日）

| 里程碑 | 预计人日 | 交付内容 | 对应验收 |
| :--- | :--- | :--- | :--- |
| **M1：骨架、隔离与补丁校验** | 2–2.5 | `go.mod`、`cmd/fuga`、`config`、`state`、`gitops`（`--no-hardlinks`、local checkpoint、Tree SHA 补丁重建、前后篡改检测） | AC-01、AC-13、AC-14 |
| **M2：双后端与双评审闭环** | 2–3 | `provider`（`Setpgid` + Codex `-o`/Claude JSON）、`validator`、`prompt`、`engine`（设计/代码双评审 `<2` 轮 + 多变更安全恢复 + `events.jsonl`） | AC-02～AC-11 |
| **M3：报告导出与全量 AC 回归** | 1–2.5 | `ignore`/`export`/`report`、分层覆盖 15 条 AC（编排、Git、进程组、真实双 CLI） | AC-12、AC-15 |
