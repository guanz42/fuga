# M2 详细技术方案设计（T2.2–T2.5）

> **任务迭代**：`002-m2-tech-design`  
> **固定知识与代码基线**：`9404c9421f567e8533121659fc3bfa381fa7d3d1`（已完成 M1 `config`/`state`/`gitops` 与 M2 首项 T2.1 `validator`）  
> **权威依据**：`docs/PRD.md`（v0.1）、`docs/TECH_DESIGN.md`（v0.1）、`docs/IMPLEMENTATION.md`（v0.1）、`docs/G0_PREFLIGHT_RECORD.md`、`AGENTS.md`、`.ket/references/*/rules.md`、[Q-001](../../questions/Q-001.md)

---

## 1. 设计范围、边界与依赖拓扑

### 1.1 本次覆盖范围

M2 共 5 个原子任务，其中 **T2.1（`internal/validator`）** 已在迭代 `001-t2-1-validator`（提交 `9404c94`）完成并关闭。本方案覆盖 M2 剩余 4 个核心任务以及对 M1 基线包的两处最小增量衔接：

| 任务 | 目标包与文件 | 覆盖 AC | 核心交付 |
| :--- | :--- | :--- | :--- |
| **T2.2** | `internal/provider/`（`provider.go`, `process.go`, `codex.go`, `claude.go`, `identity.go`, `*_test.go`） | AC-02, AC-09, AC-15 | `Provider` 接口与编译期注册表、`Setpgid` 进程组生命周期、macOS Boot ID、`CodexAdapter` / `ClaudeReadOnlyAdapter`、可信模型身份解析与异构核对 |
| **T2.3** | `internal/prompt/`（`prompt.go`, `prompt_test.go`） | AC-04 | `design` / `design-review` / `dev` / `code-review` / `fix` 五阶段纯函数模板渲染，保障评审输入独立性与输出契约对齐 `internal/validator` |
| **T2.4** | `internal/engine/`（`engine.go`, `lock.go`, `workflow.go`, `testparse.go`, `errors.go`, `engine_test.go`） | AC-03, AC-05, AC-08, AC-11, Q-001 | `task.lock` 非阻塞 `flock`、原子跃迁与事件流、`Init` / `Run` 双模板与双评审 `<2` 轮有界闭环、双向防篡改、工程验证与非零用例解析、补丁重建衔接 |
| **T2.5** | `internal/engine/`（`resume.go`, `resume_test.go`） | AC-09, AC-10 | `Resume` 进程组退出核验（含重启解除与 `LAUNCHING`/`UNKNOWN` 拦截）、事件对账、多变更最早阶段校验、越级 `--from` 拦截、人工手改代码自动新 checkpoint |
| **基线衔接** | `internal/state/state.go`（最小增量） | AC-03, AC-10, AC-12 | 补齐 `ActiveDesignPath` 字段；修正 `InvalidateFromStage(StageTest)` 保留当前快照有效 `PatchEvidence`（对齐 `task-state-recovery` 规则 `idle-test-cmd`） |

### 1.2 明确不做（Non-Goals）

- **不实现 M3 范围**：`fuga ignore` / `fuga status` / `fuga export` 业务方法、`internal/report`（`delivery.md` 渲染）、`cmd/fuga/main.go` 完整 CLI 子命令接线归属 T3.1（本方案仅定义 `Engine` 错误分类与退出码映射契约以保证 M3 无缝衔接）。
- **零第三方依赖**：全部采用 Go 1.22+ 标准库（`os/exec`、`syscall`、`encoding/json`、`regexp` 等）。
- **引擎无终端耦合**：`internal/engine`、`internal/provider`、`internal/prompt` 严禁读取 `os.Stdin` 或调用 `os.Exit`。

### 1.3 单向包依赖约束

```mermaid
flowchart LR
    CMD["cmd/fuga (M3 接线)"] --> ENG["internal/engine (T2.4/T2.5)"]
    ENG --> CFG["internal/config (M1)"]
    ENG --> ST["internal/state (M1 + 最小衔接)"]
    ENG --> GIT["internal/gitops (M1)"]
    ENG --> PRV["internal/provider (T2.2)"]
    ENG --> VAL["internal/validator (T2.1)"]
    ENG --> PRM["internal/prompt (T2.3)"]
    PRV --> CFG
```

- `internal/provider` 仅可依赖标准库与 `internal/config`（读取 `ProviderConfig`），**不依赖** `state`/`gitops`/`engine`。
- `internal/prompt` 仅依赖标准库，纯数据渲染，**不读取磁盘、不依赖任何其他内部包**。
- 所有持久化、锁、预算扣减、身份冻结、防篡改还原与状态跃迁统一收口在 `internal/engine`。

---

## 2. T2.2：`internal/provider` 详细设计

### 2.1 接口与数据结构契约

```go
package provider

type Role string

const (
    RoleDev    Role = "dev"
    RoleReview Role = "review"
)

// RoleCapabilities 声明适配器经实测验证的角色准入能力。
type RoleCapabilities struct {
    CanWriteWorkspace bool
    CanReadOnlyReview bool
}

// ModelIdentity 表示经可信运行元数据确认的模型身份（严禁取自正文自述或 hooks）。
type ModelIdentity struct {
    CLI            string // 如 "codex" / "claude"
    Version        string // CLI 实测版本，如 "codex-cli 0.174.0" / "2.1.336 (Claude Code)"
    RequestedModel string // 配置传入的 --model / -m（可为空）
    RawModel       string // 元数据原始模型名，如 "workbuddy/deepseek-v4.1-flash[1m]"
    ActualModel    string // 归一化模型标识（无法唯一确认时为空字符串）
    MetadataSource string // 可信来源标识，如 "codex_header" / "claude_json_modelUsage"
}

// Usage 保留精确可空语义：nil 表示未知，序列化为 JSON null，绝不填 0。
type Usage struct {
    TokensUsed *int64
    CostUSD    *float64
}

type ProbeRequest struct {
    WorkDir        string // 只读探测执行目录（隔离 repo 目录）
    AttemptDir     string // 原始日志落盘目录
    AttemptID      string
    RequestedModel string
    OnStart        func(pid, pgid int) error
}

type RunRequest struct {
    Role           Role
    WorkDir        string // 隔离 repo 目录
    AttemptDir     string // 本次尝试归档目录（v<N>/attempts/<attempt_id>/）
    OutputPath     string // 期望产物落盘路径（如 handoff.md / findings.json / design.md）
    AttemptID      string
    Prompt         string
    RequestedModel string
    OnStart        func(pid, pgid int) error
}

type RunResult struct {
    Identity   ModelIdentity
    SessionID  string
    OutputText string // 提取后的核心产物正文
    OutputPath string
    RawLogPath string // stdout/stderr 原始归档路径
    Usage      Usage
    ExitCode   int
    DurationMS int64
}

type Provider interface {
    Name() string
    Capabilities() RoleCapabilities
    Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error)
    Run(ctx context.Context, req RunRequest) (RunResult, error)
}
```

### 2.2 编译期注册表与角色准入

```go
type Factory func(role Role, cfg config.ProviderConfig) (Provider, error)

func Register(name string, f Factory)
func NewFromConfig(role Role, cfg config.ProviderConfig) (Provider, error)
```

默认在 `init()` 注册 `"codex"` 与 `"claude"`。`NewFromConfig` 强制校验：
1. `cfg.CLI` 已注册，否则返回未注册后端错误（引擎映射退出码 `2`）。
2. 构造后校验角色能力：
   - `role == RoleDev && !p.Capabilities().CanWriteWorkspace` → 立即拒绝（AC-02：只读后端分配可写角色在启动前拒绝）。
   - `role == RoleReview && !p.Capabilities().CanReadOnlyReview` → 立即拒绝。
3. 校验各适配器的权限参数组合是否符合 G0 已验证边界：
   - **`CodexAdapter`**：
     - `Capabilities()`：`{CanWriteWorkspace: true, CanReadOnlyReview: true}`。
     - `RoleDev`：允许 `cfg.Sandbox == ""`（默认 `"workspace-write"`）或 `"workspace-write"`；若配置 `"danger-full-access"`、`"read-only"` 或其他值，直接拒绝准入。
     - `RoleReview`：强制执行 `-s read-only`；若 `cfg.Sandbox != ""` 且 `!= "read-only"`，直接拒绝准入。
   - **`ClaudeReadOnlyAdapter`**：
     - `Capabilities()`：`{CanWriteWorkspace: false, CanReadOnlyReview: true}`（若分配给 `RoleDev`，启动前即拒绝）。
     - `RoleReview`：解析 `cfg.DisallowedTools`（空则默认 `"Edit,Write,Bash"`），按逗号/空白切分集合，必须**同时包含** `Edit`、`Write`、`Bash`（大小写精确匹配）；缺少任一项即阻断。

### 2.3 双后端命令映射与可信元数据解析

| 维度 | `CodexAdapter` | `ClaudeReadOnlyAdapter` |
| :--- | :--- | :--- |
| **版本探测** | `codex --version`（短超时独立进程组） | `claude --version`（短超时独立进程组） |
| **Dev 执行命令** | `codex exec -s workspace-write --ephemeral [-m <model>] -o <outFile> -`（Prompt 经 stdin 文件传入，`Dir = req.WorkDir`） | **禁止**（`CanWriteWorkspace == false`） |
| **Review / Probe 命令** | `codex exec -s read-only --ephemeral [-m <model>] -o <outFile> -` | `claude -p --no-session-persistence --disallowedTools "<tools>" --output-format json [--model <model>]`（Prompt 经 stdin 文件传入，避免大 diff 触碰 macOS `ARG_MAX`） |
| **产物读取** | 仅读取 `-o <outFile>`；**严禁从 stdout 解析业务 JSON**（G0 实测本机 Codex 会混入 hooks 日志） | 反向扫描 stdout 末行起最后一个合法 JSON envelope（`type == "result"`），提取 `result` 字段 |
| **可信模型身份来源** | `MetadataSource = "codex_header"`：仅解析原始输出中紧接 `OpenAI Codex v...` 之后的**第一个** `--------` … `--------` 运行头区块中的 `model:` 行（及同区块 `provider:`、`session id:`）。严格忽略运行头外的正文、Prompt 与 hooks 输出。 | `MetadataSource = "claude_json_modelUsage"`：仅解析 JSON envelope 的 `modelUsage` 对象（`map[string]any`）的 key 集合。若恰好归属 1 个唯一归一化模型，采纳之；若缺失、空对象、或出现 `> 1` 个不可唯一归属的不同模型，一律判定 `ActualModel = ""`（`unknown`）。 |
| **用量提取** | 从原始输出末尾匹配 `(?m)^tokens used\s*\n\s*([0-9,]+)\s*$` 解析为 `*int64`；`CostUSD = nil`（未知） | 从 envelope 提取 `total_cost_usd`（JSON number → `*float64`，缺省或 null → `nil`）；从 `usage` 累加 `input_tokens + output_tokens + cache_creation_input_tokens + cache_read_input_tokens`（仅存在对应字段时设 `*int64`，否则 `nil`） |
| **只读探测 Prompt** | 极简固定指令（如 `"Reply with OK only. Do not modify any files or run commands."`），**不要求模型自报模型名**，身份只看运行元数据 | 同左（`--output-format json` 返回 `modelUsage`） |

> **CLI 版本准入说明（已确认，见 [Q-004](../../questions/Q-004.md)）**：本机实测版本已从 G0 时的 `codex-cli 0.171.0` / `claude 2.1.332` 演进到 `codex-cli 0.174.0` / `claude 2.1.336`。本方案采取“最低兼容版本基线（`codex >= 0.171.0`、`claude >= 2.1.332`）+ 必需权限参数组合 + 可信元数据字段存在性”准入，不锁死 patch 版本；每次探测均将实测版本字符串原样冻结到 `state.json`。

### 2.4 模型身份归一化与异构断言

```go
var (
    ErrUnknownModelIdentity = errors.New("unknown model identity")
    ErrSameModelIdentity    = errors.New("dev and review resolved to the same model identity")
    ErrModelIdentityDrifted = errors.New("runtime model identity drifted from frozen binding")
)

func NormalizeModelID(raw string) string
func AssertHeterogeneous(devModel, reviewModel string) error
```

归一化保守规则（防止同底层模型借不同路由前缀或上下文后缀绕过异构检查，同时避免激进启发式误合并不同模型）：
1. `strings.TrimSpace` + `strings.ToLower`；空串直接返回 `""`。
2. 若尾部存在方括号上下文窗口后缀（正则 `\[[0-9]+[kmg]\]$`，如 `[1m]`、`[200k]`），剥离之。
3. 若包含 `/` 路由命名空间前缀（如 `workbuddy/deepseek-v4.1-flash`、`openai/gpt-6.2-sol`），取最后一个 `/` 之后的模型段。
4. 查询编译期**显式已验证别名表**（默认空表，仅允许登记经文档/实测确认等价的别名）。
5. `AssertHeterogeneous(devModel, reviewModel)`：
   - 任一为空或归一化后为空 → 返回 `ErrUnknownModelIdentity`；
   - `raw` 忽略大小写相等 **或** `NormalizeModelID(devModel) == NormalizeModelID(reviewModel)` → 返回 `ErrSameModelIdentity`。

### 2.5 进程组生命周期与 macOS Boot ID（`process.go`）

严格落地 `docs/TECH_DESIGN.md §3.2` 四步协议：

```go
type GroupState string

const (
    GroupExited  GroupState = "EXITED"
    GroupAlive   GroupState = "ALIVE"
    GroupUnknown GroupState = "UNKNOWN"
)

type ProcessSpec struct {
    Name        string        // 可执行文件或路径
    Args        []string
    Dir         string
    Env         []string      // 为空继承 os.Environ()
    StdinBytes  []byte        // 写入临时/归档文件作为 cmd.Stdin，避免管道阻塞
    StdoutPath  string        // 必填：磁盘文件承接 stdout
    StderrPath  string        // 必填：磁盘文件承接 stderr
    GracePeriod time.Duration // SIGTERM 到 SIGKILL 宽限期，默认 3s
    VerifyWait  time.Duration // SIGKILL 后最长复核时长，默认 2s
}

type ProcessResult struct {
    PID          int
    PGID         int
    ExitCode     int
    DurationMS   int64
    TimedOut     bool
    Canceled     bool
    GroupCleared bool
    FinalState   GroupState
}

func CurrentBootID() (string, error)
func ProbeProcessGroup(pgid int) (GroupState, error)
func TerminateProcessGroup(pgid int, grace, verifyWait time.Duration) (GroupState, error)
func RunProcessGroup(ctx context.Context, spec ProcessSpec, onStart func(pid, pgid int) error) (ProcessResult, error)
```

关键实现纪律：
1. **`CurrentBootID()`**：在 macOS 上调用 `syscall.Sysctl("kern.bootsessionuuid")` 并去除尾部 `\x00` 与空白，返回每次开机唯一且不受时钟校时影响的 UUID；若返回空串则返回错误（Fail-Closed）。
2. **文件承接输出，杜绝管道挂死**：`StdoutPath`、`StderrPath` 必须以普通 `*os.File` 传入 `cmd.Stdout`、`cmd.Stderr`；`StdinBytes` 写入 `<attemptDir>/stdin.txt`（或 `bytes.NewReader` 经文件传入）以避免父进程写管道阻塞。这样即使直接子进程提前退出而孙进程仍持有输出 fd，父进程 `cmd.Wait()` 也能立即返回并进入后续进程组探测与清理。
3. **`Setpgid: true` 与 `onStart` 登记失败回滚**：
   - `cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}`；
   - `cmd.Start()` 失败：未创建有效进程组，返回包装的 `StartError`（引擎据此可安全写回 `ProcessIdle`）；
   - `cmd.Start()` 成功：`pid := cmd.Process.Pid`，`pgid := pid`，**在启动监控 goroutine 之前**立即调用 `onStart(pid, pgid)` 将 `RUNNING` 原子落盘；
   - 若 `onStart` 返回错误：立即向 `-pgid` 执行 `TerminateProcessGroup` 并 `cmd.Wait()` 回收直接子进程，再将清理结果返回引擎（若清理确认 `GroupExited`，引擎尝试写回 `IDLE`，持久化再失败则保留原 `LAUNCHING` 供恢复拦截；若清理失败，引擎置 `UNKNOWN`）。
4. **正常退出、超时、中断共用退出核验**：
   - 监听 `waitCh` 与 `ctx.Done()`：
     - `ctx.Done()` 先触发：调用 `TerminateProcessGroup(pgid, grace, verifyWait)`，随后在有限超时内等待 `waitCh` 回收直接子进程，再次 `ProbeProcessGroup(pgid)`；
     - `waitCh` 先触发（正常或异常退出）：**必须再调用 `ProbeProcessGroup(pgid)`** 检查是否存在“父进程已退但同组孤儿/孙进程仍存活”的情况！若为 `GroupAlive`，立即调用 `TerminateProcessGroup` 清理并复核。
   - **仅当最终 `ProbeProcessGroup(pgid) == GroupExited`** 时 `GroupCleared = true`；若返回 `GroupAlive` 或 `GroupUnknown`，返回未清退错误，引擎写入 `ProcessUnknown` 并暂停 `WAITING_USER`。
5. **`ProbeProcessGroup(pgid)`**：
   - `pgid <= 0` 返回 `GroupUnknown` + error；
   - 执行 `syscall.Kill(-pgid, 0)`：
     - `err == nil` → `GroupAlive, nil`；
     - `errors.Is(err, syscall.ESRCH)` → `GroupExited, nil`；
     - 其他错误（如 `EPERM`）→ `GroupUnknown, err`（严禁把权限错误当已退出）。

---

## 3. T2.3：`internal/prompt` 详细设计

### 3.1 渲染接口契约

5 个纯函数，均做必要参数校验（必填目标/哈希为空即返回 error），全部采用统一动态代码围栏防注入函数 `fenceBlock(lang, content string)`（扫描正文最长连续反引号长度 `k`，外层采用 `max(3, k+1)` 个反引号）：

```go
package prompt

type DesignInput struct {
    TaskID            string
    TaskSpec          string // task.md 排除 Verification Command 后的正文
    DecisionMD        string // 可选：decision.md 内容
    RepoTreeSummary   string // 可选：隔离仓库精简文件结构摘要
    DesignOutputPath  string // 如 "v1/design.md"
    PreviousDesign    string // 仅修订时提供：上一版 design.md
    OpenFindingsJSON  string // 仅修订时提供：上一轮设计评审 OPEN 阻塞项 JSON
    RevisionRound     int    // 0 = 初版，1..2 = 第 N 轮定向修订
}

type DesignReviewInput struct {
    TaskID                string
    TaskSpec              string
    DecisionMD            string
    DesignPath            string // 相对任务目录路径，如 "v1/design.md"
    DesignHash            string // design.md 精确 SHA-256
    DesignContent         string
    ExpectedReviewerModel string // 冻结的 Reviewer 实际模型标识
    PriorOpenFindingIDs   []string // 仅复审时提供：上一轮未闭环 Finding ID 列表（不含 Designer 自评）
}

type DevInput struct {
    TaskID      string
    TaskSpec    string
    DecisionMD  string
    DesignMD    string // 启用设计阶段时必填
    BaseSHA     string
    HandoffPath string // 如 "v1/handoff.md"
}

type CodeReviewInput struct {
    TaskID                string
    TaskSpec              string
    DecisionMD            string
    DesignMD              string // 启用设计阶段时提供
    HandoffMD             string // 明确标注“仅供参考，不作为已验证事实”
    CheckpointSHA         string // 精确 checkpoint SHA
    DiffText              string // git diff --binary base..checkpoint（超大时截断并注明只读查阅 repo/）
    DiffTruncated         bool
    ExpectedReviewerModel string
    PriorOpenFindingIDs   []string // 仅复审时提供：待核查是否已解决的旧 ID
}

type FixInput struct {
    TaskID           string
    TaskSpec         string
    DecisionMD       string
    DesignMD         string
    CheckpointSHA    string
    OpenFindingsJSON string // 仅当前有效报告中 OPEN 的 CRITICAL/HIGH Finding
    HandoffPath      string // 新版本 handoff 路径，如 "v2/handoff.md"
    RevisionRound    int    // 1..2
}

func RenderDesign(in DesignInput) (string, error)
func RenderDesignReview(in DesignReviewInput) (string, error)
func RenderDev(in DevInput) (string, error)
func RenderCodeReview(in CodeReviewInput) (string, error)
func RenderFix(in FixInput) (string, error)
```

### 3.2 评审输入独立性与输出契约约束（AC-04, AC-06, AC-07）

1. **零对话污染**：`DesignReviewInput` 与 `CodeReviewInput` 结构体字段从类型层面上就不接收 Developer/Designer 对话历史或自评结论；`HandoffMD` 章节标题固定写入“仅供参考，不作为已验证事实”。
2. **契约 100% 对齐 `internal/validator`**：
   - `RenderDesignReview`：强制要求输出唯一合法 JSON，顶层包含 `reviewer_model`（填 `ExpectedReviewerModel`）、`design_hash`（填 `DesignHash`，禁止出现 `checkpoint_sha`）、`summary`、`findings[]`；明确指示 `location.file` 必须填 `DesignPath`（不可填源码文件）且至少填 `section`/`paragraph`/`line` 之一。
   - `RenderCodeReview`：以 `docs/prompts/code-review.md` 为蓝本，顶层包含 `reviewer_model`、`checkpoint_sha`（禁止出现 `design_hash`）、`summary`、`findings[]`；`location` 必须填相对仓库根路径与有效正整数行号 `line`。
   - 两个评审 Prompt 均明确说明：无真实缺陷时输出 `"findings": []`，禁止凑数；每条新发现 `status` 必须为 `"OPEN"`，不得自行标记 `"IGNORED"`。
3. **产物最小结构要求（PRD §4.1）**：
   - `RenderDev` / `RenderFix` 要求最终输出（经 `-o` 写入 `handoff.md`）必须包含 5 个固定二级标题：① 实现目标及对应验收项；② 变更文件清单与修改意图；③ 关键实现假设及适用约束；④ 待核查的边界条件；⑤ 已知问题及未解决风险；并声明不得自行将 Finding 标为 `FIXED`。
   - `RenderDesign` 要求输出完整 `design.md`（目标与非目标、架构与数据流、接口与状态变更、边界与失败处理、验收映射），并禁止在设计阶段修改 `repo/` 内业务代码。
4. **大 Diff 保护**：当 `DiffText` 超过安全阈值（如 128 KiB）时，`engine` 在构造 `CodeReviewInput` 时截断附带 diff stat 并置 `DiffTruncated = true`，Prompt 指示 Reviewer 直接在只读工作区 `repo/` 中查阅完整变更文件。

---

## 4. T2.4：`internal/engine` 顺序编排与双评审闭环

### 4.1 引擎结构、依赖注入与退出码错误模型

```go
package engine

type ErrorKind int

const (
    ErrKindInternal        ErrorKind = iota // 未预期内部错误
    ErrKindUsageOrConfig                    // 参数/配置非法 -> 退出码 2
    ErrKindSafetyIntercept                  // 锁冲突/进程未退/模型非异构或漂移/越级 resume -> 退出码 2
    ErrKindBlockedOrFailed                  // 质量未通过/阻塞暂停/校验失败 -> 退出码 1
)

type EngineError struct {
    Kind    ErrorKind
    Code    string // 稳定机器可读码，如 "TASK_LOCKED", "PROCESS_ALIVE", "MODEL_NOT_HETEROGENEOUS", "INVALID_RESUME_FROM"
    Message string
    Cause   error
}

// ExitCode 供 cmd/fuga 统一映射（0 / 1 / 2），安全拦截优先于质量失败。
func ExitCode(st state.TaskState, err error) int
```

`Engine` 结构体支持全确定性依赖注入（不依赖真实时钟、真实 Boot ID、真实 CLI）：

```go
type Options struct {
    Now             func() time.Time
    BootID          func() (string, error)
    ProbeGroup      func(pgid int) (provider.GroupState, error)
    TerminateGroup  func(pgid int, grace, verifyWait time.Duration) (provider.GroupState, error)
    RunTestCommand  func(ctx context.Context, spec provider.ProcessSpec, onStart func(pid, pgid int) error) (provider.ProcessResult, error)
    ProviderFactory func(role provider.Role, cfg config.ProviderConfig) (provider.Provider, error)
}

type Engine struct {
    cfg     config.Config
    devProv provider.Provider
    revProv provider.Provider
    opts    Options
}

func New(cfg config.Config, devProv, revProv provider.Provider, opts ...func(*Options)) *Engine
```

### 4.2 本地独占写锁（`lock.go`，严格落实 Q-001）

```go
type LockMetadata struct {
    PID       int    `json:"pid"`
    Command   string `json:"command"`
    StartedAt string `json:"started_at"`
    BootID    string `json:"boot_id"`
}

type TaskLock struct {
    file *os.File
    path string
}

func AcquireTaskLock(taskDir, command, bootID string, now time.Time) (*TaskLock, error)
func (l *TaskLock) Release() error
```

行为铁律（对照 `Q-001` 与 `docs/TECH_DESIGN.md §3.2`）：
1. 锁路径固定为 `<taskDir>/task.lock`；使用 `os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)`（Go 标准库默认设置 `O_CLOEXEC`，子进程不继承锁 fd）。
2. 调用 `syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)`：
   - 遇 `syscall.EWOULDBLOCK` / `syscall.EAGAIN`：关闭 fd，只读尝试解析现有 `task.lock` 的 `LockMetadata`（解析失败时降级提示“持锁元信息不可读”），返回 `EngineError{Kind: ErrKindSafetyIntercept, Code: "TASK_LOCKED", ...}`（退出码 `2`）。
   - 遇其他系统错误：关闭 fd，同样 Fail-Closed 返回 `ErrKindSafetyIntercept`（退出码 `2`）。
   - **冲突或错误路径严禁触碰 `state.json` 与 `events.jsonl`**。
3. 获锁成功后，`Truncate(0)` + `Seek(0, 0)` 写入诊断 `LockMetadata` 并 `Sync()`（仅用于并发冲突提示，**绝不作为锁有效性判定依据**）。
4. `Release()` 仅执行 `syscall.Flock(fd, syscall.LOCK_UN)` 与 `f.Close()`，**永不 `os.Remove(task.lock)`**，杜绝 inode 分裂竞态。
5. 覆盖范围：`Run`、`Resume`（以及 M3 的 `Ignore`、`Export`）必须全程持锁；`Status` 无锁只读经原子替换的 `state.json`。

### 4.3 状态跃迁与进程预登记事务协议

```go
// commitState 每次状态跃迁先原子提交 state.json，再追加同 TransitionSeq 的 events.jsonl。
func (e *Engine) commitState(taskDir string, st *state.TaskState, eventName, stage, summary string) error
```

所有外部子进程调用（Agent 探测、设计、设计评审、开发、代码评审、修复，以及本地工程验证命令）统一经过 `runTrackedSubprocess` 封装：

```mermaid
sequenceDiagram
    participant E as Engine
    participant S as state.json / events.jsonl
    participant P as Subprocess Group (Setpgid=true)

    Note over E: 1. 若为 Agent 调用：先校验 AgentCallsUsed < MaxAgentCalls
    E->>S: 原子写入 LAUNCHING + ActiveAttemptID + ActiveBootID + ActiveStage (+ AgentCallsUsed++ / PendingRevision)
    alt 预登记失败
        E-->>E: 立即停止（无新进程启动）
    end
    E->>P: cmd.Start() (Setpgid=true, stdout/stderr 重定向到磁盘文件)
    alt cmd.Start() 明确失败
        E->>S: 写回 IDLE（保留已预占的 AgentCallsUsed）
    else cmd.Start() 成功
        E->>S: onStart 回调原子写入 RUNNING + ActivePID + ActivePGID
        alt onStart 持久化失败
            E->>P: TerminateProcessGroup(-pgid, SIGTERM->SIGKILL) + cmd.Wait() + ProbeProcessGroup
            alt 确认 GroupExited
                E->>S: 尝试写回 IDLE（若再次写盘失败则保留原 LAUNCHING 供恢复拦截）
            else 清理失败/未知
                E->>S: 尝试写回 UNKNOWN 并暂停 WAITING_USER
            end
        end
        P-->>E: 退出 / 超时 / ctx 取消
        E->>P: ProbeProcessGroup(-pgid)（若存活则 TerminateProcessGroup 并再次复核）
        alt 确认 GroupExited
            E->>S: 清空 Active* 并写回 IDLE
        else 仍存活或 GroupUnknown
            E->>S: 写回 UNKNOWN + TaskWaitingUser 并中止本轮
        end
    end
```

**预算与修订计数铁律（AC-08）**：
- `AgentCallsUsed` 在 `LAUNCHING` 同一次原子写中预增 1；启动失败、超时、中断、身份漂移、篡改均**不返还额度**。
- 新一轮自动修订（设计或代码）在开始前：
  - 若 `Pending*Revision == 0`（首次分配新轮次）：须同时满足 `*RevisionCount < MaxRevisions` 与 `AgentCallsUsed < MaxAgentCalls`；在同一次 `LAUNCHING` 预登记中原子设置 `Version++`、`*RevisionCount++`、`Pending*Revision = *RevisionCount`、`AgentCallsUsed++`。
  - 若 `Pending*Revision > 0`（同一未完成修订的失败/中断重试）：**沿用 `Pending*Revision` 与当前 `Version`**（不再次递增 `*RevisionCount`），但仍检查并预占 `AgentCallsUsed++`；重试产物存入 `v<Version>/attempts/<new_attempt_id>/`。
  - 修订成功产生新有效 `design.md` 或新 `checkpoint` 时，在完成提交中清零 `Pending*Revision = 0`。
- 本地 Git 操作与工程验证命令（`test` 阶段）**不消耗 `AgentCallsUsed`**，但工程验证命令仍走完整 `LAUNCHING → RUNNING → 退出核验 → IDLE` 进程组协议。

### 4.4 `Init` 与版本化目录契约

```go
type InitRequest struct {
    TaskID            string // 必填，仅允许安全文件名字符 [A-Za-z0-9._-]
    OrigRepo          string // 原仓库路径
    BaseSHA           string // 基准提交（支持 ref，Init 解析为完整 SHA）
    Template          string // "bug" | "feature"
    EnableDesignStage bool   // feature 模板下按需启用；bug 模板强制 false（或显式报错）
    Goal              string // 必填
    NonGoals          []string
    AcceptanceCriteria []string
    TestCmd           string // 为空则回退 cfg.DefaultTestCmd
}
```

`Init` 执行步骤：
1. 校验 `TaskID` 格式（禁止 `/`、`..`、空串），确认 `<cfg.RunsRoot>/<TaskID>` 尚不存在。
2. 调用 `config.Load(req.OrigRepo)` 重新校验 `RunsRoot` 不位于 `/tmp`、`/private/tmp`、`$TMPDIR` 或 `OrigRepo` 内部，以及 `MaxRevisions ∈ [0,2]`、`MaxAgentCalls > 0`。
3. 校验 `devProv` / `revProv` 角色能力准入（`CanWriteWorkspace` / `CanReadOnlyReview`）。
4. 解析 `resolvedBase := gitops.RevParse(origRepo, req.BaseSHA)`（确认是有效 commit）。
5. 克隆隔离副本：`gitops.CloneIsolatedRepo(origRepo, resolvedBase, filepath.Join(taskDir, "repo"))`（内部已校验 `--no-hardlinks`、`Nlink == 1`、`remote -v` 为空）。若后续步骤失败，清理半成品 `taskDir`。
6. 按 `docs/IMPLEMENTATION.md §2.2` 模板写入 `<taskDir>/task.md`。
7. 计算初始哈希：
   - `TaskSpec := state.HashTaskSpec(taskMDPath)`
   - `TestCmd := state.SHA256String(extractedCmd)`
   - `TestRule := state.SHA256String(cfg.TestEvidenceRegex)`
   - `DecisionMD := ""`、`DesignMD := ""`
8. 初始化并原子提交 `TaskState`（`Version: 1`, `TaskStatus: state.TaskWaitingUser`, `QualityStatus: state.QualityPending`, `ProcessState: state.ProcessIdle`, `CurrentStage: firstRequiredStage`, `MaxRevisions: cfg.MaxRevisions`, `MaxAgentCalls: cfg.MaxAgentCalls`），追加事件 `task_initialized`（`TransitionSeq = 1`）。

**尝试目录与版本目录布局（永不覆盖历史）**：
```text
<runs_root>/<task-id>/
  task.lock                          # flock 独占写锁（永不 unlink）
  task.md
  decision.md                        # 可选：人工创建/编辑
  state.json                         # 恢复唯一权威源（原子写）
  events.jsonl                       # 审计与通知事件流（追加写）
  repo/                              # 隔离副本
  probes/
    <attempt_id>/                    # 首次模型探测日志归档
  v<N>/
    design.md                        # 当前版本设计稿（启用设计阶段）
    design-review.json               # 指向最新有效设计评审的归档副本
    handoff.md                       # 当前版本代码交接包
    findings.json                    # 指向最新有效代码评审的归档副本
    checks.log                       # 当前版本工程验证日志
    tamper.diff                      # 若发生评审/验证篡改时保存差异
    attempts/
      <attempt_id>/                  # 每次尝试独立归档（原始日志、产物、备份、漂移/篡改 diff）
  candidate.patch
  delivery.md                        # M3 渲染
```

> **重要绑定约定**：`ReviewEvidence.ReportPath` 与 `StageRecord.ReportPath` 始终记录 `<taskDir>` 内的唯一归档路径 `v<N>/attempts/<attempt_id>/findings.json`（或 `design-review.json`），同时复制一份到 `v<N>/findings.json` 方便人工直接查阅；同轮重试绝不覆盖历史 `<attempt_id>` 目录，完美契合 AC-07 与 `TECH_DESIGN.md §5.5`。

### 4.5 `Run` 与双评审闭环主状态机

`Run(ctx, taskID)` 步骤：
1. 获取 `task.lock`；加载 `state.json`。
2. 进程组状态前置检查：若 `st.ProcessState != state.ProcessIdle`，委托与 `Resume` 相同的进程组核验拦截逻辑（禁止绕过 `resume` 强跑存活/未知任务，返回 `ErrKindSafetyIntercept`，退出码 `2`）。
3. 调用 `state.ReconcileEvents(taskDir, st)` 对齐事件流。
4. 刷新配置（`config.Load(st.OrigRepo)`，保持 `st.MaxRevisions` / `st.MaxAgentCalls` 冻结值不变）。
5. **双模型准入探测与冻结（`ensureModelsAdmitted`）**：
   - 若 `st.Models.Dev == nil || st.Models.Review == nil`：
     - 依次对 `devProv` 和 `revProv` 执行只读 `Probe`（每次通过 `runTrackedSubprocess` 占用 1 次 `AgentCallsUsed`，记录 `StageRecord{Stage: "probe"}`）；
     - 校验 `provider.AssertHeterogeneous(devID.ActualModel, revID.ActualModel)`：
       - 若返回 `ErrUnknownModelIdentity` 或 `ErrSameModelIdentity`：保留原始探测日志，不冻结身份，更新 `st.TaskStatus = state.TaskFailed` 并返回 `ErrKindSafetyIntercept`（退出码 `2`）；
     - 双方身份明确且异构 → 冻结写入 `st.Models.Dev` 与 `st.Models.Review`，原子提交事件 `models_admitted`。
   - 若 `st.Models` 已冻结：检查当前 `devProv.Name() == st.Models.Dev.CLI` 且 `revProv.Name() == st.Models.Review.CLI`，不符则拒绝（改变模型组合须新建任务，退出码 `2`）。
6. 确定入口阶段：
   - 若为首次运行（尚无已完成阶段且无变更），从 `st.RequiredStages()[0]` 开始；
   - 若任务曾中途暂停，按 `ComputeEarliestRequiredStage` 校验是否有未处理输入变更（`Run` 对已暂停且有外部修改的任务可直接提示使用 `fuga resume`，或严格执行同一安全起点计算；为防误用，当 `st.TransitionSeq > 1` 且检测到输入哈希变化或 `repoDirty` 时返回 `ErrKindSafetyIntercept` 要求走 `fuga resume` 显式恢复）。
7. 进入统一主循环 `executeFromStage(ctx, taskDir, &st, startStage)`：

```mermaid
flowchart TD
    S0["ensureModelsAdmitted (探测并冻结异构模型)"] --> D_CHK{"EnableDesignStage?"}
    D_CHK -- 是 --> S1["Stage: design (Dev 产出 v<V>/design.md)"]
    S1 --> S1_ID{"身份一致 & repo 未改动 & 非空?"}
    S1_ID -- 否 --> W_USER["保留日志 + 还原(若改 repo) -> WAITING_USER"]
    S1_ID -- 是 --> S2["Stage: design-review (审前备份 + 新会话只读评审)"]
    S2 --> S2_CHK{"身份一致 & design.md/repo 未篡改 & validator 通过?"}
    S2_CHK -- 否 --> S2_RST["还原 design.md/repo -> 不入账 -> WAITING_USER"]
    S2_CHK -- 是 --> S2_BLK{"有效 OpenBlocking > 0?"}
    S2_BLK -- 是 --> S2_BUD{"DesignRevision < Max && Calls < Max?"}
    S2_BUD -- 否 --> W_USER
    S2_BUD -- 是 --> S2_INC["分配修订轮次 (Version++, DesignRevision++, Pending)"] --> S1
    S2_BLK -- 否 --> S3["Stage: dev (Dev 改代码 + handoff.md + checkpoint)"]
    D_CHK -- 否 --> S3
    S3 --> S3_CHK{"身份一致 & checkpoint != prevSHA?"}
    S3_CHK -- 否 --> S3_RST["漂移时保存 diff 并 RestoreCheckpointClean -> WAITING_USER"]
    S3_CHK -- 是 --> S4["Stage: review (审前一致性 + 新会话只读评审)"]
    S4 --> S4_CHK{"身份一致 & 审后一致性通过 & validator 通过?"}
    S4_CHK -- 否 --> S4_RST["篡改时保存 tamper.diff 并 RestoreCheckpointClean -> WAITING_USER"]
    S4_CHK -- 是 --> S4_BLK{"有效 OpenBlocking > 0?"}
    S4_BLK -- 是 --> S4_BUD{"CodeRevision < Max && Calls < Max?"}
    S4_BUD -- 否 --> W_USER
    S4_BUD -- 是 --> S4_INC["分配修订轮次 (Version++, CodeRevision++, Pending)"] --> S3
    S4_BLK -- 否 --> S5["Stage: test (同快照验证 + 验前后一致性 + 非零用例确认)"]
    S5 --> S5_CHK{"exit==0 && consistent && executedConfirmed?"}
    S5_CHK -- 否 --> S5_FAIL["记录 TestEvidence(FAILED), 若篡改保留差异不 reset -> WAITING_USER"]
    S5_CHK -- 是 --> S6["Patch 重建校验 (ExportAndVerifyPatch / 复用同 Tree 证据)"]
    S6 --> S6_CHK{"Patch.Verified?"}
    S6_CHK -- 否 --> S6_FAIL["QualityStatus=FAILED -> WAITING_USER"]
    S6_CHK -- 是 --> DONE["TaskStatus=COMPLETED, QualityStatus=PASSED 或 ACCEPTED_WITH_RISKS"]
```

**关键防线细则**：
1. **每次调用后必核验模型身份（AC-02）**：
   - 将 `res.Identity.ActualModel` 与冻结值比对（同时再次检查与对方角色不相同）：
     - 若为空 → `unknown`；
     - 若与对方冻结模型等价 → `same_model`；
     - 若与己方冻结模型不等 → `drifted`。
   - 任一异常发生：记录 `StageRecord{Result: StageResultBlocked, Model: res.Identity.RawModel}`，**产物绝不入账**；若发生在 `design` / `dev` / `fix` 等可能写入的阶段且 `repo/` 被修改，保存 `<attemptDir>/drifted.diff` 并调用 `gitops.RestoreCheckpointClean(repoDir, prevSHA)` 还原到阶段前候选，置 `TaskWaitingUser` 暂停。
2. **设计评审双向防篡改（AC-05）**：
   - `design-review` 启动前：读取 `designPath` 备份为 `<attemptDir>/design.before.md` 并计算 `beforeDesignHash`；同时检查 `repo/` 当前快照一致（`BaseSHA` 或当前 `CheckpointSHA`）。
   - `design-review` 结束后：重算 `afterDesignHash` 并检查 `repo/` 一致性；若 `afterDesignHash != beforeDesignHash` 或 `repo/` 被修改，立即从 `design.before.md` 原子还原 `designPath`（并按需 `RestoreCheckpointClean` 还原 `repo/`），保存 `tamper.diff`，本轮评审判失效不入账，置 `TaskWaitingUser`。
3. **代码评审防篡改（AC-05）**：
   - `review` 前后均执行 `gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)`；
   - 审后 `!clean`：写入 `<attemptDir>/tamper.diff` 与 `v<V>/tamper.diff`，调用 `gitops.RestoreCheckpointClean(repoDir, st.CheckpointSHA)`，本轮失效不入账，置 `TaskWaitingUser`。
4. **评审报告机器校验与模型字段交叉核对（AC-06, AC-07）**：
   - 调用 `validator.ValidateReviewReport(reportPath, expectedTargetRef, mode, repoDir)`（`design` 模式 `repoDir = ""`）及 `validator.CheckReviewerModel(report, st.Models.Review.ActualModel)`（已确认：Prompt 向 Reviewer 明确注入冻结的归一化 `ActualModel`，`CheckReviewerModel` 保持精确匹配，零改动兼容 `validator.go`）。
   - 任一校验失败：保留原始文件，不写入 `st.Evidence.*`，置 `TaskWaitingUser`。
   - 有效报告入账后，用 `report.BlockingFindingIDs()` 写入 `ReviewEvidence.BlockingFindingIDs`；计算剩余阻塞数时，遍历 `BlockingFindingIDs` 并排除已匹配当前精确四元组 `(stage, target_hash, attempt_id, finding_id)` 的 `st.IgnoredFindings`（保证同号旧处置绝不关闭新报告）。
5. **工程验证与非零用例解析（`testparse.go`，AC-11）**：
   - 验证前检查 `gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)`（不干净则阻断）；
   - 通过 `runTrackedSubprocess` 执行 `[]string{"/bin/sh", "-c", testCmd}`，stdout/stderr 合并或分别落盘后归档为 `v<V>/attempts/<attempt_id>/checks.log` 并同步至 `v<V>/checks.log`；
   - 验证后再次执行 `gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)`：
     - **已跟踪文件与索引零豁免**（由 M1 `gitops` 保证，即便命中 `dist/*` 等 `ignore_build_globs` 也返回 `clean=false`）；
     - 若 `!clean`：保存差异至 `v<V>/test-tamper.diff`，**保留工作区现场供排查（不自动 reset）**，写入 `TestEvidence{Consistent: false, Passed: false, ...}`，`QualityStatus = FAILED`，`TaskStatus = WAITING_USER`。
   - **非零用例解析器（`ParseTestEvidence(logText, customRegex string) TestParseResult`）**：
     - 优先级 1（`customRegex != ""`）：使用已校验正则匹配本次日志；命中则 `ExecutedConfirmed = true, ExecutedCount = nil, RuleUsed = "regex:" + customRegex`，未命中则 `ExecutedConfirmed = false`。
     - 优先级 2（内置解析器，按确定性顺序）：
       1. **`go test -json`**：逐行解析 JSON，统计 `Action == "pass" && Test != ""` 计数 `n`；若出现 `Action == "fail"` 则不通过；`n > 0` → `ExecutedConfirmed = true, ExecutedCount = &n, RuleUsed = "builtin:go-test-json"`。
       2. **`go test` 文本输出**：
          - 若含 `--- PASS:` 行：统计数量 `n > 0` → `ExecutedConfirmed = true, ExecutedCount = &n, RuleUsed = "builtin:go-test-verbose"`（若同时全为 `--- SKIP:` 且 `PASS` 为 0 → `false`）。
          - 否则检查非 verbose 包汇总行 `^ok\s+\S+\s+(\S+)`：过滤掉包含 `[no test files]`、`[no tests to run]`、`testing: warning: no tests to run` 的包行；统计至少包含 1 个真实执行通过的包行即记 `ExecutedConfirmed = true, ExecutedCount = nil, RuleUsed = "builtin:go-test-pkg"`（已确认，见 [Q-003](../../questions/Q-003.md)）。
       3. **`pytest`**：扫描 summary 行（如 `= 3 passed in 0.12s =` 或 `5 passed, 1 skipped`），提取 `(\d+)\s+passed` 累加 `n`；排除 `0 passed` / `no tests ran` / `collected 0 items`；`n > 0` → `ExecutedConfirmed = true, ExecutedCount = &n, RuleUsed = "builtin:pytest"`。
       4. **`Jest` / `Vitest`**：扫描 `Tests:\s+.*\b(\d+)\s+passed`（兼容 ANSI 颜色码剥离后匹配），累加 `n`；排除 `0 passed` / `No tests found`；`n > 0` → `ExecutedConfirmed = true, ExecutedCount = &n, RuleUsed = "builtin:jest-vitest"`。
       5. **均无法识别**：`ExecutedConfirmed = false, ExecutedCount = nil, RuleUsed = "builtin:unrecognized"`（Fail-Closed，不得标 `PASSED`）。

---

## 5. T2.5：`internal/engine` 进程检查与安全恢复

### 5.1 `Resume` 完整决策流（AC-09, AC-10）

```go
func (e *Engine) Resume(ctx context.Context, taskID, fromStage string) (state.TaskState, error)
```

严格按以下 9 步顺序执行，前 3 步发现任何异常**绝不推进任何阶段、不消耗任何预算**：

| 步骤 | 操作 | 异常/拦截行为 |
| :--- | :--- | :--- |
| **1. 获取写锁** | `AcquireTaskLock(taskDir, "resume", ...)` | 冲突或 `flock` 错误 → 不改 `state.json`/`events.jsonl`，返回 `TASK_LOCKED`（退出码 `2`） |
| **2. 读取状态** | `st, err := state.Load(taskDir)` | 读取/解析失败 → 返回错误 |
| **3. 进程组守卫（AC-09）** | 按下表 §5.2 判定 `st.ProcessState` | 存活 / `LAUNCHING` / `UNKNOWN`（无系统重启证明）→ 返回 `PROCESS_GUARD_BLOCKED`（退出码 `2`），**不发终止信号** |
| **4. 事件对账** | `state.ReconcileEvents(taskDir, st)` | 幂等补齐崩溃窗口缺失的 `state_reconciled` 事件 |
| **5. 采集当前输入与工作区状态** | 加载 `config.Load(st.OrigRepo)`；计算 `cur := currentHashes(taskDir, &st, cfg)`；检测 `repoDirty`（对比 `st.CheckpointSHA`，无则对比 `st.BaseSHA`） | 读取失败返回错误 |
| **6. 计算最早必要阶段 & 校验 `--from`（AC-10）** | `required := state.ComputeEarliestRequiredStage(st, cur, repoDirty)`；`state.ValidateResumeFrom(st, required, fromStage)` | 越级 `--from` → 返回 `INVALID_RESUME_FROM`（退出码 `2`），错误信息含 `required` |
| **7. 空起点收敛** | 当 `startStage == ""`（所有必要阶段已完成且无输入变化） | 若当前候选尚未完成补丁重建，仅执行 `ExportAndVerifyPatch` 并更新状态；已有完整通过交付则直接幂等返回 `st`（零 Agent 调用） |
| **8. 人工手改代码打新 Checkpoint** | 当 `startStage == StageReview && repoDirty` | `st.Version++` → `gitops.CreateCheckpointCommit(repoDir, st.Version)` → 更新 `CheckpointSHA/CheckpointTree/CandidateAvailable` → 记事件 `manual_code_checkpoint` |
| **9. 阶段失效、哈希同步与重入主循环** | `st.InvalidateFromStage(startStage)`；按规则更新 `st.Hashes` 与 `Pending*Revision`；原子提交 `resume_started` 事件 → 调用 `executeFromStage(ctx, taskDir, &st, startStage)` | 复用 `Run` 主闭环逻辑（沿用冻结 `MaxRevisions`/`MaxAgentCalls`/`AgentCallsUsed`/`Models`） |

### 5.2 进程组守卫决策矩阵（AC-09）

| `st.ProcessState` | `st.ActiveBootID` 与 `curBootID` | `ProbeProcessGroup(st.ActivePGID)` | 判定与动作 |
| :--- | :--- | :--- | :--- |
| `IDLE` | 任意 | 不调用 | 直接放行 |
| `RUNNING` | 两者均非空且 **不相等**（已确认系统重启） | 不调用 | 确认旧组已随重启消失：原子重置为 `IDLE`，记 `process_cleared_after_reboot`（含旧/新 `boot_id`），放行 |
| `RUNNING` | 相等或 `ActiveBootID == ""` | `ActivePGID <= 0` 或 `GroupUnknown` | **拦截（退出码 `2`）**：身份或状态不可确认，保留现场 |
| `RUNNING` | 相等或 `ActiveBootID == ""` | `GroupAlive` | **拦截（退出码 `2`）**：原进程组仍存活（含孤儿/孙进程），提示等待或人工处理，**严禁自动 `kill`** |
| `RUNNING` | 相等或 `ActiveBootID == ""` | `GroupExited`（`ESRCH`） | 确认整组已退：原子重置为 `IDLE`，记 `process_exit_verified`，放行 |
| `LAUNCHING` / `UNKNOWN` | 两者均非空且 **不相等**（已确认系统重启） | 不调用 | 系统已重启可证明旧组已退：原子重置为 `IDLE`，记 `process_cleared_after_reboot`，放行 |
| `LAUNCHING` / `UNKNOWN` | 相等、任一为空（含历史缺失 `ActiveBootID`） | 不调用 | **一律拦截（退出码 `2`）**：启动窗口中断或未知状态无法确认旧组是否已退，保留任务与日志供人工核实，不得靠重试解除 |

### 5.3 多变更失效与未完成阶段边界处理（AC-10）

1. **绝不越过未完成阶段**：如 `design-review` 未完成时人工修改 `repo/` 代码，`ComputeEarliestRequiredStage` 返回 `design-review`（序 2 < `review` 序 4），`--from test` 或 `--from review` 均被拒绝。在 `design-review` 期间，引擎不对用户尚未完成设计评审的代码改动执行 `reset`，而是先在 `design.md` 上完成设计评审（防篡改仅比对 `design.md` 与 `repo/` 审前/审后相对变化或先提示）；更严谨的做法是：**设计评审前记录 `repo/` 现状基线（含审前 status），审后校验 `repo/` 相对审前无新增改动**，从而既不破坏用户未提交代码，又能捕获设计 Reviewer 越权改代码！
2. **仅改 `test_cmd` 或 `test_evidence_regex`**：`startStage == StageTest`。更新 `st.Hashes.TestCmd`、`st.Hashes.TestRule`，调用 `st.InvalidateFromStage(StageTest)`（清除旧 `TestEvidence`、**保留**绑定当前 `CheckpointSHA`/`CheckpointTree` 的 `DesignReview`、`CodeReview`、`Patch` 证据），仅重跑 `test` 并重算 `QualityStatus`。
3. **目标变更 vs 中断重试的 `Pending*Revision` 处理**：
   - 若因输入变更回退（如 `TaskSpec`/`DecisionMD` 变化回 `design` 或 `dev`，或人工修改 `design.md` 回 `design-review`，或人工改代码打新 checkpoint 回 `review`）：旧目标已替换，清零对应及下游的 `PendingDesignRevision` / `PendingCodeRevision`（但保留历史 `DesignRevisionCount` / `CodeRevisionCount` 与 `AgentCallsUsed`，确保任务级冻结预算不被绕过）。
   - 若无输入变更（纯失败/超时/中断重试）：保留 `PendingDesignRevision` / `PendingCodeRevision`，沿用当前修订轮次继续重试，且本次重试仍占 1 次 `AgentCallsUsed`。

---

## 6. 对 M1 `internal/state` 基线的最小增量衔接

经核查 `internal/state/state.go`（基线 `9404c94`），需要两处极小、完全向后兼容的改动：

1. **新增 `ActiveDesignPath string` 字段**（`internal/state/state.go:220` 附近）：
   - `ActiveDesignPath string \`json:"active_design_path,omitempty"\``
   - 原因：启用设计阶段且经过修订后，当前生效设计稿位于 `v<N>/design.md`（如 `v2/design.md`），当后续代码阶段把 `st.Version` 推进到 `v4` 时，`Resume` 必须知道当前生效 `design.md` 的唯一路径以计算 `cur.DesignMD` 并与 `st.Hashes.DesignMD` 对比；`fuga status` 也可清晰展示该路径。
2. **修正 `InvalidateFromStage(StageTest)` 保留有效 `PatchEvidence`**（`internal/state/state.go:758-780`）：
   - 当前实现第 779 行无条件 `st.Evidence.Patch = nil`，与 `.ket/references/task-state-recovery/rules.md:17`（`idle-test-cmd`：“仅 `test_cmd` 或测试证据规则变化时从 `test` 重跑；保留已有评审与补丁证据，但必须使旧测试结果失效”）存在偏差。
   - 改为仅当 `stage != StageTest` 时清空 `st.Evidence.Patch = nil`（当 `stage == StageTest` 时 `CheckpointSHA`/`CheckpointTree` 未变，保留原补丁证据；若旧补丁未绑定当前快照，`QualityEvidence()` 已会自动将其视为无效）。

---

## 7. 实施顺序与分层验收矩阵

推荐按 **T2.2 → T2.3 → T2.4 → T2.5** 四个原子迭代依次落地（每个任务通过 `go vet ./... && go test -race ./...` 后独立提交）：

| 迭代建议 | 对应任务 | 核心单测与集成验证点 | 验收覆盖 |
| :--- | :--- | :--- | :--- |
| `003-t2-2-provider` | T2.2 `internal/provider` | ① `CodexAdapter` / `ClaudeReadOnlyAdapter` 命令行参数与权限阻断单测；② Codex header + hooks 污染隔离解析、Claude `modelUsage` 单/多模型解析与可空用量单测；③ 归一化与同模型/未知/漂移断言单测；④ **真实进程组测试**：孤儿孙进程（父退子存）清理、`onStart` 失败即清理、`ESRCH` vs `EPERM`、`CurrentBootID` 非空 | AC-02, AC-09, AC-15 |
| `004-t2-3-prompt` | T2.3 `internal/prompt` | ① 5 阶段渲染完整字段与缺失必填报错单测；② 动态围栏防注入测试（diff 内含 ```` ``` ````）；③ 评审 Prompt 不含开发对话且显式声明 Handoff 非事实；④ 示例输出直接喂入 `validator.ValidateReviewReport` 通过 | AC-04, AC-06 |
| `005-t2-4-engine-loop` | T2.4 `internal/engine` + `state` 小衔接 | 基于 `FakeProvider` + 真实临时 Git 仓：① Bug / Feature 双模板正常闭环；② `max_revisions` = `0/1/2` 有界停止与 `max_agent_calls` 预算耗尽（预检/修订/重试）；③ 双向防篡改（改源码、改 `design.md`）与自动还原；④ 身份漂移隔离并还原候选；⑤ 验证前后一致性（含已跟踪 `dist/*` 变更）与 4 类测试框架 + 自定义 regex + 零用例检测；⑥ `task.lock` 并发冲突 Fail-Closed（不写 `state.json`/`events.jsonl`） | AC-03, AC-05, AC-08, AC-11, Q-001 |
| `006-t2-5-engine-resume` | T2.5 `internal/engine` | ① 真实进程组存活（含父退子存）与 `LAUNCHING`/`UNKNOWN` 拦截（退出码 `2`、不发信号）；② 模拟系统重启（注入不同 `BootID`）合法解除并记事件；③ `ReconcileEvents` 崩溃补齐幂等；④ 设计评审中断后手改代码回到 `design-review`、仅改 `test_cmd`/`test_evidence_regex` 仅重跑 `test`、同时改 `decision.md` 与代码取最早阶段、越级 `--from` 退出码 `2`；⑤ 人工手改代码自动新 checkpoint 再评审；⑥ 未完成修订重试沿用轮次但重占调用额度 | AC-09, AC-10 |
