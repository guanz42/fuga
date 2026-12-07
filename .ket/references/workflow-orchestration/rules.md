# 能力规则 — workflow-orchestration

## 适用范围与状态流转

覆盖 `fuga` 的顺序阶段工作流：`init` 冻结任务输入并建立独立副本，`run` 按 Bug 或功能/架构模板推进 `design → design-review → dev → review → test`（Bug 模板跳过设计两阶段），`resume` 从首个未完成或已失效阶段继续，`export` 生成 `delivery.md` 与 `candidate.patch`。

任务生命周期 `task_status` 与质量状态 `quality_status` 严格分离：`RUNNING / WAITING_USER / COMPLETED / FAILED` 只描述执行进度；`PENDING / PASSED / ACCEPTED_WITH_RISKS / FAILED` 只由绑定当前快照的结构化证据判定。CLI 退出码固定为 `0` 正常完成或质量通过、`1` 质量未通过/阻塞暂停/校验失败、`2` 参数或配置错误/安全拦截。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `bug-review-open` | `template=bug`, `gate=review_open` | 仅当有效 `findings.json` 仍有 OPEN 的 `CRITICAL/HIGH`，且 `code_revision_count < max_revisions` 时自动定向修复；修复后创建新 checkpoint 并重新评审。`max_revisions` 只接受 `0/1/2`，默认 `2`。 | `docs/PRD.md` FR-07、`docs/TECH_DESIGN.md` §5.2 |
| `bug-review-clear` | `template=bug`, `gate=review_clear` | 在冻结 checkpoint 上执行工程验证，验证前后核对工作区一致性；通过后重建并比对 `candidate.patch` 的 Tree SHA，再生成 `delivery.md`。只有当前评审、非零真实用例验证与补丁重建证据齐全才可 `PASSED`。 | `docs/PRD.md` FR-09/FR-11、`docs/TECH_DESIGN.md` §4.3 |
| `bug-revision-exhausted` | `template=bug`, `gate=revision_exhausted` | 达到 `max_revisions` 后仍有 OPEN 的 `CRITICAL/HIGH` 时立即暂停为 `WAITING_USER`，绝不执行第 3 轮自动修订；`status`、人工 `ignore` 与 `export` 仍可用。 | `docs/PRD.md` FR-07/FR-10、`AGENTS.md` 安全底线 |
| `bug-budget-exhausted` | `template=bug`, `gate=budget_exhausted` | `agent_calls_used == max_agent_calls` 时不再启动任何模型探测、生成、评审或重试，暂停为 `WAITING_USER` 并展示剩余额度；本地 Git、验证命令、状态查看与导出不占模型额度。 | `docs/TECH_DESIGN.md` §5.2 |
| `feature-review-open` | `template=feature`, `gate=review_open` | 先完成 `design.md` 与绑定 `design_hash` 的异构设计评审；设计评审仍有阻塞时按 `design_revision_count < max_revisions` 定向修订。进入代码阶段后，代码评审阻塞按 `bug-review-open` 相同规则处理。 | `docs/PRD.md` FR-02/FR-07、`docs/TECH_DESIGN.md` §5.2 |
| `feature-review-clear` | `template=feature`, `gate=review_clear` | 设计评审无阻塞后默认自动进入 `dev`（支持可选 `--pause-after-design` 暂停等待人工审阅）；人工修改 `decision.md` 或 `design.md` 后通过 `fuga resume` 触发复审。代码阶段完成后与 Bug 模板相同：同快照验证、补丁 Tree SHA 校验与交付。 | `docs/PRD.md` 第 3 节、`docs/TECH_DESIGN.md` §4、[Q-002](../../questions/Q-002.md) |
| `feature-revision-exhausted` | `template=feature`, `gate=revision_exhausted` | 设计与代码分别计数并分别受 `max_revisions` 约束；任一阶段耗尽仍阻塞即 `WAITING_USER`，不得用另一阶段的剩余额度越过上限。 | `docs/PRD.md` FR-07、AC-08 |
| `feature-budget-exhausted` | `template=feature`, `gate=budget_exhausted` | 设计与代码阶段共享同一持久化调用预算；预算耗尽后保留当前候选、报告与事件流，等待人工决策或重新初始化任务，不擅自续借额度。 | `docs/TECH_DESIGN.md` §5.2 |

## 边界与异常

- **状态与证据诚实：** 缺少当前快照评审、验证或补丁重建证据时保持 `PENDING`；已有失败验证或重建失败证据时优先记 `FAILED`。未知用量或费用记 `null`/`unknown`，绝不填 `0`。
- **人工处置不可自关：** 报告绑定阶段、目标哈希、`attempt_id` 与 Finding ID；新报告的同号 Finding 初始为 OPEN，旧处置不能关闭新问题。重复相同决定幂等，过期或歧义引用拒绝。
- **强制导出失败候选**。`export --force` 生成经过 Tree SHA 校验的补丁与交付报告，保留现有 `task_status`、`quality_status=FAILED` 和原始验证失败记录（见 [Q-005](../../questions/Q-005.md)）。
- **并发入口：** `run`、`resume`、`ignore`、`export` 均须获取 `<task-dir>/task.lock` 的非阻塞 `flock(LOCK_EX|LOCK_NB)` 本地独占写锁（永不 `unlink`，获锁后写入 `pid`/`command`/`started_at`/`boot_id` 仅作冲突诊断）；`status` 无锁只读原子 `state.json`。遇 `EWOULDBLOCK`/`EAGAIN` 或其他 `flock` 错误时 Fail-Closed，严禁修改 `state.json` 或 `events.jsonl`，输出提示并返回退出码 `2`（见 [Q-001](../../questions/Q-001.md) 与 `docs/TECH_DESIGN.md` §3.2）。
- **退出码优先级：** 参数、配置或安全拦截返回 `2`，优先于质量失败或阻塞暂停的 `1`。
- **设计评审通过后的流转边界：** 启用设计阶段且有效 `design-review.json` 无 OPEN 阻塞项时，`fuga run` 默认自动继续进入 `dev`；仅当显式启用 `--pause-after-design` 时暂停 `WAITING_USER` 等待人工确认（见 [Q-002](../../questions/Q-002.md)）。
- **内置 `go test` 非零用例判定边界：** `go test -json` 与 `go test -v` 按具名通过记录累计精确非零数；普通 `go test ./...`（无 `-v`/`-json`）在排除 `[no test files]`、`[no tests to run]` 与 `testing: warning: no tests to run` 后出现至少一个通过包行时，记 `ExecutedConfirmed=true`、`ExecutedCount=null`；若需严格识别全 `t.Skip`，应使用 `-v`/`-json` 或配置 `test_evidence_regex`（见 [Q-003](../../questions/Q-003.md)）。
- **远程控制形态边界（v0.2）：** `fuga serve` 提供本机只读控制台 + 飞书通知，并经 Web HTTP 与飞书自建应用 WebSocket 长连接开放受控遥控写操作（仅限 `resume` / `ignore` / `export`）。所有远程写操作必须复用 `internal/engine` 对应方法及其 `task.lock` 非阻塞 `flock` 与 `process_state` 守卫（锁冲突映射 HTTP `409` 且 Fail-Closed），严禁绕过状态机、修订上限、调用预算与异构准入；远程 `resume` 须按任务 `st.OrigRepo` 动态构造 `Engine` 并在进程内异步执行（HTTP 返回 `202 Accepted`），`fuga serve` 退出时须取消并等待子进程组确认退出；远程 `ignore` 须支持 `finding_id`、`--reason` 与消歧用 `--report <attempt-id>`。出站通知单次调用与飞书 SDK HTTP 客户端均须配置有界超时（防止卡死 Watcher 与 SSE），边缘层飞书 SDK 已升级至 `oapi-sdk-go/v3@v3.14.0`（原生支持 `ws.Client.Start(ctx)` 优雅取消与长连接 `card.action.trigger` 卡片回调）。默认仅监听 `127.0.0.1`（本机免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` 或 CSRF 校验）；非回环监听强制通过 `--token-file`（默认 `~/.fuga/serve.token`，权限 `0600` 且非符号链接）或 `FUGA_SERVE_TOKEN` 鉴权，不提供命令行明文 `--token`，缺失则拒绝启动（退出码 `2`）。飞书入站指令强制校验 `allowed_open_ids` 白名单（未配置则 Fail-Closed 拒绝含只读查询在内的全部指令，仅保留出站通知）与 `event_id` 持久化去重；飞书凭据与远程配置仅限全局 `~/.fuga/` 或环境变量，严禁项目级 `.fuga.json` 覆盖。核心包维持 Go 标准库零第三方依赖，仅边缘适配层可按 [ADR-002](../../decisions/ADR-002.md) 克制引入必要依赖；`internal/engine` 不得反向依赖 `internal/serve`，serve 层同样不读 `os.Stdin`、不 `os.Exit`（见 [Q-006](../../questions/Q-006.md)、[Q-007](../../questions/Q-007.md)、[Q-008](../../questions/Q-008.md) 与 `docs/TECH_DESIGN_v0.2.md`）。

- **飞书交互卡片按钮边界（v0.3）：** 飞书通知卡片内嵌按钮首版仅开放 `Resume` 与 `Export`（未通过或未完成候选的 `Export --force` 强制附飞书原生 `confirm` 二次确认弹窗并沿用 Q-005 状态语义，`RUNNING` 态不渲染写按钮）；需要人工理由的 `Ignore` 维持文本指令与 Web 控制台。按钮载荷须绑定发卡时的 `task_id` 与 `transition_seq`，点击陈旧卡片（`state.json` 的 `transition_seq` 已前进）直接拒绝并弹 `Toast` 提示过期同时移除按钮。卡片回调（`card.action.trigger`）严格复用文本指令的白名单 Fail-Closed（空 `allowed_open_ids` 全拒绝）与 `event_id` 持久化去重，未授权点击仅返回错误 `Toast`、不改原卡片、不泄密；回调返回 `Toast` 并回刷原卡片，其中 `Export` 采用短同步窗口 + 异步回刷/补发消息以防触碰飞书 3 秒回调超时；边缘层 `oapi-sdk-go/v3` 升级至 `v3.14.0` 仍严格遵守 [ADR-002](../../decisions/ADR-002.md)（见 [Q-009](../../questions/Q-009.md)、`docs/PRD_v0.3.md` 与 `docs/TECH_DESIGN_v0.3.md`）。

## 跨能力约束

- 阶段跃迁依赖 `task-state-recovery` 的哈希失效与最早阶段计算。
- 验证与补丁交付依赖 `workspace-integrity` 的 checkpoint 与 Tree SHA 重建。
- 模型调用与预算依赖 `provider-governance` 的身份准入与进程组生命周期。
- 阻塞判定依赖 `report-validation` 的有效报告与 Finding 处置结果。

## 来源与未知项

- **权威来源（`written`）：** `docs/PRD.md`、`docs/PRD_v0.2.md`、`docs/PRD_v0.3.md`、`docs/TECH_DESIGN.md`、`docs/TECH_DESIGN_v0.2.md`、`docs/TECH_DESIGN_v0.3.md`、`docs/IMPLEMENTATION.md`、`AGENTS.md`、[ADR-002](../../decisions/ADR-002.md)、[Q-001](../../questions/Q-001.md)、[Q-002](../../questions/Q-002.md)、[Q-003](../../questions/Q-003.md)、[Q-005](../../questions/Q-005.md)、[Q-006](../../questions/Q-006.md)、[Q-007](../../questions/Q-007.md)、[Q-008](../../questions/Q-008.md)、[Q-009](../../questions/Q-009.md)（均已确认并回写）。
- **待确认项：** 无。
