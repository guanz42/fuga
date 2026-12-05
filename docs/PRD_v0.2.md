# PRD v0.2｜Fuga Remote（赋格）远程控制与通知形态

**项目名称**：Fuga（赋格）｜**新增形态**：`fuga serve`（本地 Web 控制台）+ 飞书 Bot 双向通知/遥控
**版本**：v0.2（正式基线）· 2026-12-05
**上游基线**：[PRD.md](PRD.md)（v0.1）· [TECH_DESIGN.md](TECH_DESIGN.md)（v0.1）· [IMPLEMENTATION.md](IMPLEMENTATION.md)（v0.1）
**关联技术设计**：[TECH_DESIGN_v0.2.md](TECH_DESIGN_v0.2.md)
**立项与架构决策**：
- 范围与通道：[Q-006](../.ket/questions/Q-006.md)（方案 B：只读控制台 + 通知 + 受控遥控写操作；飞书 Bot）；
- 接入模式与依赖边界：[Q-007](../.ket/questions/Q-007.md) 与 [ADR-002](../.ket/decisions/ADR-002.md)（飞书自建应用 WebSocket 长连接；核心包零依赖、边缘适配层克制引入依赖）；
- 异步执行、安全底线与事件游标：[Q-008](../.ket/questions/Q-008.md)（进程内异步 `resume` + 优雅停机、本机防 CSRF、`--token-file`/`FUGA_SERVE_TOKEN`、飞书白名单 Fail-Closed + `event_id` 去重、`(task_id, transition_seq)` 游标、`state.Event` 新增 `task_status` 且研发阶段不做旧格式后向兼容）。

---

## 1. 背景与动机

v0.1 已交付单二进制 CLI（`fuga init/run/resume/ignore/status/export`），核心引擎 `internal/engine` 严格遵守“无终端耦合”铁律：不读 `os.Stdin`、不 `os.Exit`、进度事件同步写入 `events.jsonl`。这一约束当初即为手机远程 / IM Bot 遥控预留干净接口（见 v0.1 PRD §1 与 TECH_DESIGN）。

真实痛点：多 Agent 闭环单任务耗时可达数分钟（T3.3 实测 Bug 任务约 3 分钟、启用设计约 4.4 分钟），开发者需守在终端旁等待 `WAITING_USER` 阻塞点（评审阻塞、修订耗尽、需要 `ignore`/`export` 处置）。**Remote 形态让开发者离开工位也能：① 收到关键事件通知；② 只读查看任务进度与证据；③ 在安全范围内通过 Web 或飞书 Bot 下发有限处置指令。**

## 2. 目标与非目标

**目标用户**：v0.1 的同一批个人开发者（单用户、单机）。

**目标（Goals）**
- G1：任务到达阻塞点（`WAITING_USER`）、质量结论变化（`PASSED`/`FAILED`/`ACCEPTED_WITH_RISKS`）、以及阶段完成时，经飞书 Bot 推送**结构化通知**（阻塞卡片包含活跃报告 `attempt_id` 与阻塞 `finding_id`）。
- G2：通过本地 Web 控制台只读查看任务列表、状态、`events.jsonl` 时间线、评审 findings、验证证据与交付 `delivery.md`。
- G3：通过 Web 控制台 HTTP 接口与飞书自建应用（WebSocket 长连接）对白名单动作（`resume`、`ignore`、`export`）下发**受控指令**。
- G4：远程层不绕过核心状态机；所有写操作均经由 `internal/engine` 持有 `task.lock` 与 `process_state` 守卫执行。

**非目标（Non-Goals）**
- 不做多人协作、鉴权体系（RBAC）、租户隔离、公网多租户部署或公网回调服务器。
- 不做浏览器内代码编辑 / Diff 审批编辑器（交付仍走 `candidate.patch` + 本地 `git apply`）。
- 不引入数据库、常驻守护进程（`fuga serve` 为**按需前台进程**，非内置 launchd 常驻）、第三方 Web 框架或前端 Node 运行时构建链。
- 不做自动 `merge`/`push`/发布；远程指令不能突破 `max_revisions`、`max_agent_calls`、异构准入、`process_state` 守卫。
- 不做旧版开发期 `events.jsonl` 格式的后向兼容代码（研发阶段直接演进 `state.Event`，避免遗留技术债务）。
- 不做通用 IM 全平台适配（首版仅实现飞书 Bot，以可插拔接口预留扩展位）。

## 3. 关键约束（继承 v0.1 铁律并按 ADR-002 演进）

1. **单向依赖与无终端耦合**：新增 `internal/serve`（及其适配子包）依赖 `internal/engine`/`state`/`config`/`report`，`internal/engine` **严禁反向依赖** serve；serve 层同样**严禁读取 `os.Stdin` 或调用 `os.Exit`**。
2. **依赖克制（ADR-002）**：核心包（`internal/{config,state,gitops,provider,validator,prompt,engine,report}`）继续严守 Go 1.22+ 标准库零第三方依赖；仅在边缘适配层（飞书 WebSocket 长连接客户端）允许克制引入官方/成熟依赖；HTTP 与前端静态资源坚持 `net/http` + `go:embed`。
3. **默认仅本机与最小暴露**：默认监听 `127.0.0.1`；本机免 Token 仅限回环访问，但所有写接口强制执行同源/CSRF 与 `Host` 校验。指定非回环监听（如 `--listen 0.0.0.0:<port>`）时**必须**通过 `--token-file`（默认 `~/.fuga/serve.token`，权限强制 `0600`）或 `FUGA_SERVE_TOKEN` 环境变量提供有效 Token，**不提供命令行明文 `--token` 参数**，缺失或权限不安全时**拒绝启动（退出码 `2`）**。
4. **飞书安全与凭据隔离**：飞书入站写指令强制校验发送者白名单（`allowed_open_ids`，可选限定 `chat_id`），**未配置白名单时 Fail-Closed 自动降级为仅通知、拒绝一切飞书写指令**；持久化 `event_id` 去重防重放。飞书与远程敏感配置仅从全局 `~/.fuga/` 或环境变量加载，**严禁项目级 `<repo>/.fuga.json` 覆盖**。
5. **写路径复用引擎与异步停机纪律**：远程 `ignore`/`export` 同步调用 `engine.Ignore`/`Export`；远程 `resume` 按任务 `st.OrigRepo` 动态构造专属 `Engine` 并在进程内异步 goroutine 执行（前置预检锁/活跃任务，HTTP 返回 `202 Accepted`，飞书秒回「已受理」），锁冲突映射 HTTP `409` 且 Fail-Closed。`fuga serve` 退出（`SIGINT`/`SIGTERM`）时取消运行中的远程 `resume` 并等待子进程组确认退出。
6. **证据诚实与逻辑游标**：远程展示的 `quality_status`、用量与 `state.json` 逐字段一致（`unknown`/`null` 原样）。事件续读与通知去重以 `(task_id, transition_seq)` 为逻辑游标（存 `~/.fuga/serve-state.json`，不污染任务目录），不依赖脆弱的纯字节 offset。

## 4. 功能需求（FR）

| 编号 | 需求 | 说明 |
| :--- | :--- | :--- |
| R-FR-01 | 任务枚举 | 只读扫描 `runs_root`（支持 `--runs-root` 指定），列出合法任务及 `task_status`/`quality_status`/`current_stage`；跳过非任务目录与软链接，损坏任务的 `state.json` 单独标示异常，不阻断整体列表。 |
| R-FR-02 | 任务详情 | 展示单任务 `state.json` 摘要、当前活跃评审报告（含 `attempt_id` 与阻塞 `finding_id`）、已忽略处置、验证与补丁证据、`delivery.md`。 |
| R-FR-03 | 事件时间线 | 基于 `(task_id, transition_seq)` 增量读取 `events.jsonl`（SSE 流式推送或轮询），展示阶段、事件、`task_status` 与 `quality_status`；容忍并发写入半行并在 `ReconcileEvents` 重写后自动回退去重。 |
| R-FR-04 | 阻塞/结论通知 | 依据 `events.jsonl` 中真实状态跃迁（`task_status` 变为 `WAITING_USER`/`COMPLETED`/`FAILED`、`quality_status` 变化、阶段完成）经飞书自建应用推送结构化通知卡片；支持离线/禁用开关，推送失败旁路降级不影响任务执行。 |
| R-FR-05 | 受控遥控指令 | Web HTTP 与飞书长连接双向通道支持白名单动作：`resume [--from <stage>]`（异步受理）、`ignore <finding-id> --reason <text> [--report <attempt-id>]`（同步执行）、`export [--force]`（同步执行），全部经 `internal/engine` 执行并回传结果。 |
| R-FR-06 | 鉴权与防滥用 | 本机 `127.0.0.1` 默认免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site`（或 CSRF token）校验；非回环监听强制 `--token-file`（`0600`）或 `FUGA_SERVE_TOKEN`；飞书入站强制 `allowed_open_ids` 白名单（Fail-Closed）与 `event_id` 持久化去重。 |

## 5. 核心验收标准（AC）

- **R-AC-01（监听与鉴权启动门禁）**：`fuga serve` 默认监听 `127.0.0.1:<port>`；指定非回环地址但未提供有效 `--token-file`（权限须 `0600`）或 `FUGA_SERVE_TOKEN` 时拒绝启动（退出码 `2`）；本机写接口收到跨站 `Origin` 或非回环 `Host` 时拒绝（HTTP `403`）。
- **R-AC-02（只读一致性与容错）**：任务列表/详情返回的字段与 `state.json` 逐字段一致（`unknown`/`null` 原样），`quality_status` 与 `fuga status` 一致；`runs_root` 内含非任务目录、软链接或单个损坏 `state.json` 时接口不崩溃且如实标示。
- **R-AC-03（逻辑游标续读与重写兼容）**：事件读取与通知消费基于 `(task_id, transition_seq)` 持久化游标，不重复、不丢失；进程重启或 `ReconcileEvents` 原子重写 `events.jsonl` 后仍可准确续读并去重。
- **R-AC-04（受控 `ignore` 与 `export`）**：远程 `ignore` 完整支持 `finding_id`、`--reason` 与 `--report <attempt-id>`（歧义时返回 `400` 并提示可选 `attempt_id`）；远程 `export` 复用 `engine.Export` 且通过 Tree SHA 校验，`export --force` 保留原 `task_status` 与 `quality_status=FAILED`（沿用 Q-005）。
- **R-AC-05（异步 `resume`、并发冲突与优雅停机）**：远程 `resume` 按任务 `orig_repo` 动态构造 `Engine`，无锁冲突时立即返回 `202 Accepted`（飞书回复已受理）；`task.lock` 占用或同任务已在运行映射 HTTP `409` 且不破坏 `state.json`/`events.jsonl`（沿用 Q-001 Fail-Closed）；`fuga serve` 收到 `SIGINT`/`SIGTERM` 时取消远程 `resume` 并等待子进程组退出确认。
- **R-AC-06（飞书通知、白名单与防重放）**：通知仅在真实状态跃迁时触发一次，推送失败不影响任务执行；未配置 `allowed_open_ids` 时飞书入站写指令全部拒绝（仅保留通知）；非白名单发送者拒绝；重复 `event_id` 不重复执行写操作；项目 `.fuga.json` 无法覆盖飞书凭据与白名单配置。
- **R-AC-07（边界与回归）**：`internal/engine` 等核心包零第三方依赖且不反向依赖 `internal/serve`；serve 层不读 `os.Stdin`、不 `os.Exit`；`go vet ./...` 与 `go test -race ./...` 全绿。

## 6. 已定决策汇总（Q-006 / Q-007 / Q-008 / ADR-002）

1. **通道与协议（Q-006 / Q-007）**：首版 IM 通道为**飞书自建应用 + WebSocket 长连接**，实现双向通知与飞书内受控遥控，抽象可插拔 `Notifier` / 指令通道接口。
2. **依赖边界（ADR-002）**：核心包维持 Go 标准库零第三方依赖；边缘适配层克制引入飞书长连接 SDK/库；HTTP 与静态前端坚持 `net/http` + `go:embed`。
3. **遥控边界与执行模型（Q-006 / Q-008）**：仅限 `resume`/`ignore`/`export`，全部复用 `internal/engine` 及其 `flock`/`process_state` 守卫；`resume` 进程内异步执行 + 按 `orig_repo` 动态建 `Engine` + 优雅停机。
4. **安全底线（Q-008）**：本机写接口防 CSRF；非回环强制 `--token-file`（`0600`）或 `FUGA_SERVE_TOKEN`；飞书入站 `allowed_open_ids` 白名单 Fail-Closed + `event_id` 去重；全局凭据禁止项目 `.fuga.json` 覆盖。
5. **事件模型与游标（Q-008）**：`state.Event` 直接新增必填 `task_status`（研发阶段不做旧格式后向兼容）；以 `(task_id, transition_seq)` 逻辑游标落盘 `~/.fuga/serve-state.json`。
6. **前端与常驻策略**：标准库 `net/http` 服务端渲染 HTML + 嵌入静态资源 + SSE/轮询；`fuga serve` 仅前台按需运行，文档提供可选 `launchd` 样例（非内置守护进程）。

## 7. 依赖、风险与里程碑

- **核心改动范围**：
  - `internal/state`：`state.Event` 新增 `TaskStatus` 字段，补 `ReadEventsSince`（容忍半行写入并按 `transition_seq` 过滤）。
  - `internal/config`：扩展全局远程配置段（`remote` / 飞书配置），强制隔离项目级 `.fuga.json` 覆盖。
  - `internal/serve`（新增）：只读列表/详情、SSE 时间线、游标存储与状态跃迁通知器、飞书长连接双向适配器、异步 `resume` 调度器、HTTP 写路由与安全中间件。
  - `cmd/fuga`：新增 `fuga serve` 子命令。
- **主要风险与对策**：① 远程与本地 CLI 并发写冲突 → 严格复用 `task.lock` 与 `CodeTaskLocked`→409 映射；② 长连接断线重复投递 → `event_id` 持久化去重；③ 停机残留僵尸子进程组 → `serve` 退出等待 `Engine` 进程组退出核验；④ 跨仓 `Provider` 配置漂移 → 每次任务操作按 `st.OrigRepo` 动态构造 `Engine`。
- **里程碑**：**M-A** 状态事件增强 + 只读控制台与 SSE 时间线 → **M-B** 逻辑游标通知器 + 飞书长连接出站卡片 → **M-C** Web/飞书受控遥控（`ignore`/`export`/异步 `resume`）+ 全套安全与并发验收。

## 8. 交付边界与下一步

本 PRD 为正式 v0.2 需求基线；详细架构、接口契约、安全实现与 M-A/M-B/M-C 原子开发拆解见独立技术设计文档 [TECH_DESIGN_v0.2.md](TECH_DESIGN_v0.2.md)，在迭代 `012-fuga-remote-impl` 中实施。
