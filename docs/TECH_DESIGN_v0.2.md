# 技术方案与实施拆解 v0.2｜Fuga Remote（`fuga serve` + 飞书长连接）

**对应需求基线**：[PRD_v0.2.md](PRD_v0.2.md)（v0.2 正式基线）
**上游 v0.1 基线（保持冻结）**：[PRD.md](PRD.md) · [TECH_DESIGN.md](TECH_DESIGN.md) · [IMPLEMENTATION.md](IMPLEMENTATION.md)
**关联决策**：[Q-006](../.ket/questions/Q-006.md) · [Q-007](../.ket/questions/Q-007.md) · [Q-008](../.ket/questions/Q-008.md) · [ADR-002](../.ket/decisions/ADR-002.md)
**所属迭代**：`012-fuga-remote-impl`（M-A → M-B → M-C）

---

## 1. 架构总览与依赖边界

### 1.1 分层与单向依赖

```text
cmd/fuga (main.go + serve.go)
  ├──► internal/serve (HTTP 控制台 / SSE / 游标轮询 / 异步 resume 调度 / 安全中间件)
  │      ├──► internal/serve/feishu (边缘适配层：飞书自建应用 WebSocket 长连接 + 卡片推送 + 指令解析)
  │      ├──► internal/engine (Status / Ignore / Export / Resume + 按 orig_repo 构造 Engine)
  │      ├──► internal/provider (按任务 orig_repo 配置构造 Dev / Review Provider)
  │      ├──► internal/report (CurrentReviews / ReadReview / 证据汇总)
  │      ├──► internal/state (Load / ReadEventsSince / Event)
  │      └──► internal/config (全局 Remote 配置 / RunsRoot 校验)
  └──► internal/engine (原有 v0.1 CLI 路径不变)
```

- **核心包零依赖不变（ADR-002）**：`internal/{config,state,gitops,provider,validator,prompt,engine,report}` 严禁引入任何第三方依赖，且 `internal/engine` 严禁反向依赖 `internal/serve`。
- **边缘适配层克制引入**：仅 `internal/serve/feishu` 允许引入飞书官方 Go SDK（`github.com/larksuite/oapi-sdk-go/v3`，包含 `ws` 长连接客户端与消息/卡片 API），并通过 `internal/serve` 定义的 `Notifier` / `CommandSource` 接口隔离，确保单测与离线模式可完全替换 Fake 实现。
- **无终端耦合**：`internal/serve` 及其子包严禁读取 `os.Stdin` 或调用 `os.Exit`；所有退出码映射仅发生在 `cmd/fuga`。

### 1.2 目录结构规划

```text
cmd/fuga/
  main.go                      # 增加 serve 子命令路由
  serve.go                     # fuga serve 参数解析、Token 门禁校验、signal 优雅停机
internal/
  config/
    config.go                  # 新增 RemoteConfig（仅全局加载，严禁 .fuga.json 覆盖）
  state/
    state.go                   # Event 新增必填 TaskStatus；新增 ReadEventsSince（容忍并发半行）
  engine/
    engine.go                  # commitState 写入 ev.TaskStatus = st.TaskStatus
  serve/
    server.go                  # HTTP Server、路由、中间件、生命周期管理
    auth.go                    # 回环检测、Host/Origin/CSRF 校验、--token-file (0600) / Bearer 常量时间比对
    tasks.go                   # runs_root 任务枚举、损坏容错、详情视图聚合
    actions.go                 # 同步 ignore/export、按 orig_repo 动态建 Engine、异步 resume JobManager、HTTP 错误映射
    watcher.go                 # 定时扫描 runs_root、消费逻辑游标、分发 SSE 与 Notifier
    cursor.go                  # ~/.fuga/serve-state.json 原子持久化（task_seq 游标 + event_id 去重表）
    notifier.go                # Notifier / Command / CommandDispatcher 抽象接口
    web.go                     # go:embed 静态资源 + html/template 服务端渲染控制台
    web/                       # 嵌入的最小 HTML 模板与原生 JS（EventSource + 表单/fetch，无 Node 构建链）
    feishu/
      client.go                # 飞书自建应用 WebSocket 长连接客户端与消息/卡片推送实现
      commands.go              # 飞书指令解析、allowed_open_ids/chat_id 白名单 Fail-Closed、event_id 去重
```

---

## 2. 配置、CLI 入口与凭据隔离（`internal/config` & `cmd/fuga`）

### 2.1 `fuga serve` CLI 契约

```text
fuga serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--no-feishu]
```

| 参数 | 默认值 | 说明与安全门禁 |
| :--- | :--- | :--- |
| `--listen` | `127.0.0.1:7788` | 仅当解析出的 host 为标准回环地址（`127.0.0.1`、`::1`、`localhost`）时视为本机回环监听；其余地址（含 `0.0.0.0`、`::`、局域网 IP）均视为非回环。 |
| `--runs-root` | 配置中的 `runs_root` | 经 `config.ValidateRunsRoot(runsRoot, "")` 校验，拒绝 `/tmp`、`/private/tmp`、`$TMPDIR`、文件系统根目录。 |
| `--token-file` | `~/.fuga/serve.token`（非回环时生效） | **不提供命令行明文 `--token` 参数**。非回环监听时按优先级读取：`FUGA_SERVE_TOKEN` 环境变量 > `--token-file` 文件内容（Trim 后须非空且长度 ≥ 16 字节）。从文件读取时强制校验 `mode.Perm() == 0o600`（且非符号链接）；缺失、为空或权限不安全一律**拒绝启动并返回退出码 `2`**。 |
| `--no-feishu` | `false` | 显式禁用飞书出站通知与长连接（离线/排障场景）。 |

### 2.2 全局远程配置结构与隔离规则

在 `internal/config/config.go` 中扩展 `RemoteConfig`（归属 `Config.Remote`）：

```go
type FeishuConfig struct {
	Enabled        bool     `json:"enabled"`
	AppID          string   `json:"app_id,omitempty"`
	AppSecret      string   `json:"app_secret,omitempty"`
	NotifyChatID   string   `json:"notify_chat_id,omitempty"`   // 主动推送通知的目标会话/群 ID
	AllowedOpenIDs []string `json:"allowed_open_ids,omitempty"` // 飞书入站写指令白名单；为空时 Fail-Closed 禁用写指令
	AllowedChatIDs []string `json:"allowed_chat_ids,omitempty"` // 可选：限定接收指令的会话 ID 列表
	ConsoleBaseURL string   `json:"console_base_url,omitempty"` // 可选：卡片附带的控制台链接前缀（如 Tailscale URL）
}

type RemoteConfig struct {
	ListenAddr   string       `json:"listen_addr,omitempty"`
	PollInterval int          `json:"poll_interval_ms,omitempty"` // 默认 1000ms，范围 [200, 30000]
	Feishu       FeishuConfig `json:"feishu,omitempty"`
}
```

**凭据隔离强制规则（Q-008）：**
1. `config.Load(origRepo)` 合并 `<origRepo>/.fuga.json` 时，**禁止项目级 `.fuga.json` 包含 `remote` 字段**（通过单独的 `projectConfig` 解码结构体或合并前拦截未知字段，一旦 `.fuga.json` 出现 `remote` 直接返回配置错误，严禁静默忽略或覆盖全局飞书凭据/白名单）。
2. 环境变量覆盖（仅全局生效）：支持 `FUGA_FEISHU_APP_ID`、`FUGA_FEISHU_APP_SECRET`、`FUGA_FEISHU_NOTIFY_CHAT_ID`、`FUGA_SERVE_TOKEN`，避免用户必须在明文 JSON 中存放 `app_secret`。
3. 飞书启用但缺少 `app_id`/`app_secret` 时，若未传 `--no-feishu` 应返回配置错误（退出码 `2`），Fail-Closed 提示补齐配置或显式使用 `--no-feishu`。

---

## 3. 状态事件演进与逻辑游标（`internal/state` & `internal/serve`）

### 3.1 `state.Event` 新增必填 `TaskStatus`（不做旧格式后向兼容）

按 Q-008 拍板，研发阶段不保留旧格式 `events.jsonl` 的兼容逻辑，避免技术债：

```go
type Event struct {
	TS            string `json:"ts"`
	TaskID        string `json:"task_id"`
	TransitionSeq int64  `json:"transition_seq"`
	Version       int    `json:"version"`
	Stage         string `json:"stage"`
	Event         string `json:"event"`
	Summary       string `json:"summary"`
	TaskStatus    string `json:"task_status"`
	QualityStatus string `json:"quality_status"`
}
```

- `engine.commitState`（[engine.go](file:///Users/gz/workspace/fuga/internal/engine/engine.go#L366-L388)）与 `state.ReconcileEvents`（[state.go](file:///Users/gz/workspace/fuga/internal/state/state.go#L417-L426)）均直接填充 `TaskStatus: st.TaskStatus`。
- 同步更新 `internal/state` 与 `internal/engine` 单测，验证每条事件均包含非空 `task_status`。

### 3.2 容错增量读：`state.ReadEventsSince`

```go
// ReadEventsSince 返回 taskDir 下 events.jsonl 中 TransitionSeq > afterSeq 的有效事件。
// - 文件不存在时返回 nil, nil。
// - 若末行尚未换行且 JSON 解码遇 io.ErrUnexpectedEOF（并发写半行或崩溃截断），静默跳过该未完成尾行。
// - 若中间行损坏则返回解析错误。
// - 自动按 TransitionSeq 去重并保序。
func ReadEventsSince(taskDir string, afterSeq int64) ([]Event, error)
```

该设计彻底规避文件字节 offset 在 `ReconcileEvents` 原子重写替换 inode 后的错位问题：无论文件被追加还是被 `os.Rename` 重写，只要按 `afterSeq` 过滤，事件流天然单调不重不漏。

### 3.3 `serve` 游标与去重状态持久化（`~/.fuga/serve-state.json`）

- 存放路径：`~/.fuga/serve-state.json`（与任务目录完全隔离，不污染 `~/.fuga/runs/<task-id>/`），原子落盘（`.tmp → Sync → Close → Rename`，权限 `0600`）。
- 数据结构：

```go
type ServeState struct {
	Version          int                        `json:"version"`
	TaskCursors      map[string]TaskCursor      `json:"task_cursors"`       // key = task_id
	ProcessedEvents  map[string]int64           `json:"processed_events"`   // key = feishu event_id, val = unix ts (定期裁剪 >7d)
}

type TaskCursor struct {
	LastTransitionSeq int64  `json:"last_transition_seq"`
	LastTaskStatus    string `json:"last_task_status"`
	LastQualityStatus string `json:"last_quality_status"`
	UpdatedAt         string `json:"updated_at"`
}
```

- **首次启动防历史洪泛策略**：`fuga serve` 首次发现某个尚未记录在 `TaskCursors` 中的历史任务时，仅将其当前最大 `TransitionSeq`、`TaskStatus`、`QualityStatus` 写入游标作为基线（不把过去已完成的历史事件轰炸一遍）；若任务在 `serve` 启动之后新产生（`LastTransitionSeq == 0` 且在运行期出现），则正常按新事件触发通知。

---

## 4. 只读控制台、任务枚举与 SSE 时间线

### 4.1 任务枚举容错策略（R-FR-01 / R-AC-02）

`ListTasks(runsRoot string)` 遍历 `os.ReadDir(runsRoot)`：
1. 跳过非目录项与符号链接（`entry.Type()&os.ModeSymlink != 0`）；跳过名称不匹配 `safeTaskIDRe` 的目录。
2. 检查 `<taskDir>/state.json` 是否存在：不存在则跳过（非任务目录）。
3. 调用 `state.Load(taskDir)` 并核对 `st.TaskID == entry.Name()` 与 `ValidateRunsRoot`；若某个任务损坏，返回带 `Corrupt: true`、`Error: err.Error()` 的占位条目而非中断整个列表。
4. 按 `UpdatedAt` 倒序排列；每个条目额外计算轻量只读字段（如 `Locked` 状态不通过写锁探测，仅在展示时呈现 `state.json` 事实与 `active_job` 状态）。

### 4.2 HTTP API 契约

| Method & Path | 认证/安全要求 | 说明 |
| :--- | :--- | :--- |
| `GET /` | 非回环需 Token | SSR HTML 任务列表页（含状态徽标、进度、最新更新时间） |
| `GET /tasks/{id}` | 非回环需 Token | SSR HTML 任务详情页（状态摘要、当前活跃评审 findings 及 `attempt_id`、忽略列表、验证/补丁证据、`delivery.md`、实时 SSE 时间线、受控操作表单） |
| `GET /api/tasks` | 非回环需 Token | JSON 任务列表（含 `corrupt` 项，字段与 `state.json` 一致） |
| `GET /api/tasks/{id}` | 非回环需 Token | JSON 任务详情：`state`（原样 `state.TaskState`）、`active_reviews`（含 `attempt_id`、`report_path`、解析后的 findings 与有效处置状态）、`delivery_markdown`、`active_job`（当前 serve 进程内是否有运行中 `resume`） |
| `GET /api/tasks/{id}/events` | 非回环需 Token | 支持 `?after_seq=<N>` 返回 JSON 数组；当 `Accept: text/event-stream` 时提供 **SSE** 流（支持 `Last-Event-ID` 映射为 `after_seq`，每条事件 `id: <transition_seq>`、`event: <ev.Event>`、`data: <Event JSON>`，30s 注释心跳 `: ping`） |
| `POST /api/tasks/{id}/ignore` | 非回环需 Token + 本机写 CSRF | JSON/表单体：`{finding_id, reason, report?}` → 同步调 `engine.Ignore` |
| `POST /api/tasks/{id}/export` | 非回环需 Token + 本机写 CSRF | JSON/表单体：`{force?}` → 同步调 `engine.Export` |
| `POST /api/tasks/{id}/resume` | 非回环需 Token + 本机写 CSRF | JSON/表单体：`{from?}` → 前置锁/任务校验 → 异步派发 `engine.Resume`，返回 `202 Accepted` |

---

## 5. 受控遥控写路径、异步 `resume` 与错误映射

### 5.1 按 `st.OrigRepo` 动态构造 `Engine`

长生命周期的 `fuga serve` 不持有全局静态 `Provider` 单例，而是通过工厂方法为每次任务写操作构造与 CLI（[main.go](file:///Users/gz/workspace/fuga/cmd/fuga/main.go#L146-L165)）完全等价的 `Engine`：

1. 先用只读 `Engine(baseCfg, nil, nil)` 调 `Status(taskID)` 读出 `st.OrigRepo`；
2. 对 `ignore` / `export`：可直接复用无 Provider 的 `Engine`（其内部 `effectiveConfig` 会安全重载 `<st.OrigRepo>/.fuga.json`）；
3. 对 `resume`：加载 `taskCfg, err := config.Load(st.OrigRepo)`，强制保持 `taskCfg.RunsRoot = runsRoot`，按 `taskCfg.DevProvider` / `taskCfg.ReviewProvider` 构造 `devProv`/`revProv` 并创建 `engine.New(taskCfg, devProv, revProv, SkipConfigReload=true)`。

### 5.2 异步 `resume` JobManager 与优雅停机

```go
type JobManager struct {
	mu      sync.Mutex
	active  map[string]*activeJob // taskID -> cancel + done chan
	wg      sync.WaitGroup
}
```

触发 `StartResume(taskID, fromStage)` 的严格顺序：
1. **同进程去重**：在 `mu` 下检查 `active[taskID]` 是否已存在；若存在直接返回 `ErrAlreadyRunning`（映射 HTTP `409`）。
2. **前置锁与基本校验**：在返回 `202` 之前，先在主请求 goroutine 中完成：
   - 加载状态与 `st.OrigRepo` 配置、构造专属 `Engine`；
   - 预检 `fromStage` 合法性（非空时须在 `state.IsValidStage`）；
   - 做一次非阻塞 `flock` 试探（或直接把 `AcquireTaskLock` / `Resume` 交由子协程前的就绪信号通道 `readyCh` 同步回报：**最优做法**是启动 goroutine 后，等待引擎进入执行或返回启动阶段即时错误，超时阈值如 300ms 内若遇到 `CodeTaskLocked`/`CodeProcessGuard`/`CodeInvalidResumeFrom`/`CodeInvalidInput` 直接向调用方同步返回精确 `409`/`400`，一旦通过前置守卫开始执行则立即向调用方返回 `202 Accepted`！）。
   - *注*：由于 `Engine.Resume` 内 `AcquireTaskLock`、`verifyAndClearProcessGuard`、`ValidateResumeFrom` 均在几毫秒内完成，只需在 `Engine` 或 `JobManager` 预检锁状态（试锁后立即释放再启动 goroutine 并在 `active[taskID]` 占位），即可避免修改 `Engine.Resume` 核心签名，同时消除绝大多数即时冲突误报 `202` 的体验问题；若极窄时间窗内仍被外部 CLI 抢锁，后台失败会落日志并经通知回调告知用户。
3. **优雅停机（R-AC-05）**：`cmd/fuga/serve.go` 监听 `os.Interrupt`/`syscall.SIGTERM`：
   - 先调用 `httpServer.Shutdown(ctx)` 停止接收新请求并关闭飞书长连接；
   - 调用 `jobManager.CancelAllAndWait(graceTimeout)`：取消所有活跃 `resume` 的 `ctx`，等待各 goroutine 内的 `engine.Resume` 完成 `TerminateProcessGroup` 与 `finishTrackedAttempt` 落盘后再退出主进程（避免粗暴退出导致 `process_state=UNKNOWN`）。

### 5.3 `EngineError.Code` → HTTP 状态码映射

| `engine.EngineError.Code` / 场景 | HTTP 状态码 | 说明 |
| :--- | :--- | :--- |
| `CodeTaskLocked` / 同任务活跃 `resume` | `409 Conflict` | 并发写冲突，Fail-Closed，响应体附持锁诊断信息 |
| `CodeProcessGuard` / `CodeResumeRequired` / `CodeInvalidResumeFrom` | `409 Conflict` | 状态机/进程组守卫拦截，提示先核验或正确阶段恢复 |
| `CodeBudgetExhausted` / `CodeRevisionExhausted` / `CodeStageBlocked` / `CodeTestsFailed` / `CodePatchVerifyFailed` | `422 Unprocessable Entity` | 业务门禁未通过或证据未满足（如非 `--force` 导出未通过候选） |
| `CodeInvalidInput` / `CodeUnsafeConfig` | `400 Bad Request` | 参数缺失、非法 `task_id`/`finding_id` 歧义（附候选 `attempt_id`） |
| `CodeRoleNotAdmitted` / `CodeModelNotDistinct` / `CodeModelUnknown` / `CodeModelDrifted` | `409 Conflict` | 模型准入或身份漂移拦截 |
| 任务目录不存在 | `404 Not Found` | — |
| 认证失败（Token 无效/缺失） | `401 Unauthorized` | — |
| 本机写接口 CSRF / Host 校验失败 | `403 Forbidden` | — |

---

## 6. 飞书自建应用 WebSocket 长连接双向适配（`internal/serve/feishu`）

### 6.1 可插拔接口定义（`internal/serve/notifier.go`）

```go
type Notification struct {
	TaskID        string
	TransitionSeq int64
	Stage         string
	Event         string
	TaskStatus    string
	QualityStatus string
	Summary       string
	Blocking      []BlockingItem // 当前阻塞 finding_id + report attempt_id + severity + claim
	ConsoleURL    string
}

type Notifier interface {
	Name() string
	Notify(ctx context.Context, n Notification) error
}
```

### 6.2 触发规则与旁路降级（R-FR-04 / R-AC-06）

Watcher 消费到新事件 `ev`（`ev.TransitionSeq > cursor.LastTransitionSeq`）时，仅在以下**真实跃迁**触发通知：
1. `ev.TaskStatus` 变为 `WAITING_USER`、`COMPLETED` 或 `FAILED`（或者本身是阻塞类事件如 `stage_blocked`、`revision_exhausted`、`budget_exhausted`、`awaiting_design_confirmation`、`verification_failed`、`tamper_detected`、`process_unknown`、`patch_verify_failed`）；
2. `ev.QualityStatus` 相对 `cursor.LastQualityStatus` 发生变化（变为 `PASSED`、`ACCEPTED_WITH_RISKS`、`FAILED`）；
3. `ev.Event == "stage_completed"`（阶段完成摘要）。

- **推进游标策略**：通知发送失败时记录结构化警告日志并做有限退避重试（例如最多 2 次短重试），但**绝不阻塞引擎、不崩溃 `fuga serve`、不破坏状态机**；状态跃迁后持久化 `LastTransitionSeq`（避免网络故障导致重复推送旧事件风暴）。

### 6.3 飞书入站长连接指令协议与安全守卫

使用 `larksuite/oapi-sdk-go/v3/ws` 建立长连接，订阅 `im.message.receive_v1` 事件：

1. **鉴权与防重放（严格顺序，任一不通过直接拒绝）**：
   - 检查 `event_id` 是否已在 `ServeState.ProcessedEvents` 中：已存在则直接忽略（幂等去重）；
   - 解析发送者 `sender.sender_id.open_id` 与 `message.chat_id`；
   - **白名单 Fail-Closed**：若 `AllowedOpenIDs` 为空，拒绝一切入站写指令并回复「远程写遥控未启用：请在全局配置设置 `remote.feishu.allowed_open_ids`」（只读 `status`/`list` 同样受白名单保护，防群内陌生人窥探任务信息）；
   - 校验 `open_id ∈ AllowedOpenIDs`（且若配置了 `AllowedChatIDs`，则校验 `chat_id ∈ AllowedChatIDs`）；
   - 通过后先写入 `ProcessedEvents[event_id]` 并原子落盘，再分发指令。
2. **支持的文本指令集（去除 `@机器人` 前缀后按 shell-like 词法解析，支持引号包裹 `--reason`）**：
   - `list`：返回当前任务摘要列表；
   - `status <task-id>`：返回单任务状态、质量、预算与当前阻塞 `finding_id` / `attempt_id`；
   - `resume <task-id> [--from <stage>]`：调用 `JobManager.StartResume`，立即回复「已受理恢复」或锁冲突/拦截原因；
   - `ignore <task-id> <finding-id> --reason "<text>" [--report <attempt-id>]`：调用 `engine.Ignore`，立即回复处置结果或歧义提示；
   - `export <task-id> [--force]`：调用 `engine.Export`，立即回复补丁校验结果、路径与 `task_status`/`quality_status`。
   - 未知指令返回简洁帮助卡片，不执行任何写操作。

---

## 7. 安全模型与威胁缓解清单

| 威胁 | 防护措施 |
| :--- | :--- |
| 浏览器跨站请求伪造（本机 `127.0.0.1` 免 Token 写接口） | 写接口中间件同时校验：① `Host` 必须为回环地址（防 DNS Rebinding）；② `Sec-Fetch-Site` 若存在须为 `same-origin` 或 `none`，且 `Origin` 若存在须与 `Host` 同源；③ Web UI 表单额外携带启动期生成的 `HttpOnly`/`SameSite=Strict` + 隐藏字段 CSRF token。 |
| 非回环监听未鉴权或 Token 经命令行泄露 | 禁止 `--token` 明文参数；非回环强制从 `FUGA_SERVE_TOKEN` 或 `--token-file`（强制校验 `0600` 权限且非 symlink）读取，长度 ≥ 16 字节，缺失/违规直接退出码 `2`；请求头 `Authorization: Bearer <token>`（SSE 支持同源 Cookie 会话或 Bearer）使用 `crypto/subtle.ConstantTimeCompare` 校验。 |
| 恶意仓库 `.fuga.json` 劫持通知目标或窃取凭据 | `internal/config` 禁止项目级 `.fuga.json` 声明 `remote` 段，发现即报错拒绝加载。 |
| 飞书群内非本人下发遥控指令或重放攻击 | 强制校验 `allowed_open_ids`（空则 Fail-Closed 禁指令）+ 可选 `allowed_chat_ids` + `event_id` 持久化去重。 |
| 路径遍历 / 符号链接逃逸任务目录 | `task_id` 复用 `safeTaskIDRe` 校验；`runs_root` 经 `ValidateRunsRoot` 校验；枚举与详情读取均拒绝 symlink。 |

---

## 8. 实施里程碑与原子开发任务拆解（`012-fuga-remote-impl`）

按 **M-A → M-B → M-C** 三阶段、共 9 个原子任务推进，每个任务结束均运行 `go vet ./...` 与 `go test -race ./...`：

### M-A：事件增强、配置隔离与本地只读控制台

- **T4.1 · `state.Event` 演进与 `ReadEventsSince`**
  - 改动：`internal/state/state.go`、`internal/engine/engine.go` 及对应单测。
  - 交付：`Event` 新增必填 `TaskStatus`（不做旧格式兼容）；实现 `ReadEventsSince`（容忍半行写入、`ReconcileEvents` 重写后按 `transition_seq` 去重）。
- **T4.2 · 全局远程配置与 `.fuga.json` 隔离**
  - 改动：`internal/config/config.go`、`internal/config/config_test.go`。
  - 交付：新增 `RemoteConfig`/`FeishuConfig`、环境变量覆盖、拒绝 `.fuga.json` 包含 `remote` 字段的单测验证。
- **T4.3 · 只读任务枚举、详情视图与 SSE 时间线**
  - 改动：`internal/serve/{tasks,watcher,cursor,web,server}.go`、`internal/serve/web/*`。
  - 交付：`ListTasks`（含 symlink/损坏任务降级）、`/api/tasks`、`/api/tasks/{id}`、`/api/tasks/{id}/events`（JSON + SSE）、`go:embed` SSR 控制台与 `~/.fuga/serve-state.json` 逻辑游标原子存储。

### M-B：状态跃迁通知器与飞书长连接出站

- **T4.4 · 逻辑游标 Watcher 与可插拔 `Notifier`**
  - 改动：`internal/serve/{notifier,watcher,cursor}.go` 及 FakeNotifier 单元测试。
  - 交付：真实状态跃迁判定、防首次启动历史洪泛、重启续读不重不漏、推送失败旁路降级验证。
- **T4.5 · 飞书自建应用适配器（出站卡片 + 长连接框架）**
  - 改动：`go.mod`（仅按 ADR-002 引入 `github.com/larksuite/oapi-sdk-go/v3`）、`internal/serve/feishu/client.go`。
  - 交付：验证核心包无任何第三方 import；实现飞书结构化通知卡片（含阻塞 `finding_id`、`attempt_id` 与控制台链接）与长连接生命周期管理。

### M-C：受控遥控、安全门禁与 CLI 集成验收

- **T4.6 · 鉴权、CSRF 与启动门禁中间件**
  - 改动：`internal/serve/auth.go`、`cmd/fuga/{main,serve}.go`。
  - 交付：回环检测、本机 `Host`/`Origin`/CSRF 校验、非回环 `--token-file`（`0600`）/`FUGA_SERVE_TOKEN` 启动拒绝（退出码 `2`）与常量时间比对单测。
- **T4.7 · 受控写路径（`ignore` / `export` / 异步 `resume` + 优雅停机）**
  - 改动：`internal/serve/actions.go`、`internal/serve/actions_test.go`。
  - 交付：按 `orig_repo` 动态建 `Engine`、同步 `ignore`（含 `--report`）/ `export`（含 `--force`）、异步 `resume`（`202` / 并发 `409` / `SIGINT` 优雅停机等待进程组退出）与完整错误码映射测试。
- **T4.8 · 飞书入站长连接遥控指令与白名单/防重放**
  - 改动：`internal/serve/feishu/commands.go`、`internal/serve/feishu/commands_test.go`。
  - 交付：指令解析器、`allowed_open_ids` Fail-Closed、非白名单拒绝、`event_id` 持久化去重与端到端 Fake 集成测试。
- **T4.9 · v0.2 全链路验收、依赖边界检查与可选 `launchd` 文档**
  - 交付：覆盖 `R-AC-01`–`R-AC-07` 的集成测试；自动化测试断言核心包 `go list -f '{{.Imports}}'` 零第三方依赖且不反向依赖 `internal/serve`；补充可选 `launchd` 前台托管 plist 示例文档。
