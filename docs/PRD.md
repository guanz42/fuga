# PRD｜Fuga（赋格）个人多 Agent 研发协作工具

**项目名称**：Fuga（赋格）｜**CLI 命令**：`fuga`｜**当前版本基线**：v0.3
**配套文档**：[用户手册](USER_GUIDE.md) · [技术方案](TECH_DESIGN.md) · [品牌规范](brand/BRAND.md)
**关键架构与产品决策**：[ADR-002](../.ket/decisions/002-edge-dependencies.md) · [ADR-003](../.ket/decisions/003-ket-v3-migration.md) · [Q-001](../.ket/questions/Q-001.md)–[Q-009](../.ket/questions/Q-009.md)

---

## 1. 产品定位与核心价值

**定位**：**Fuga（赋格）** 是一款面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环工具，提供单二进制本地 CLI 与按需启动的 `fuga serve` 远程控制形态（Web 控制台 + 飞书自建应用 WebSocket 长连接双向通知与交互卡片遥控）。

**核心价值**：个人开发者无需充当多 Agent 之间的人肉复制粘贴总线与质量复核员，即可在同一套顺序文件契约下，按需完成“设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → Tree SHA 完整补丁交付”的受控协作，并离开工位时也能在飞书查看任务进度和结论、下发受控处置指令，或在 Web 控制台查阅完整证据，全程保留全部技术决策权与代码合入权。

**目标用户**：熟练使用 Git、IDE 与至少两个本地 Coding Agent（准入最低基线：`codex-cli >= 0.171.0`、`claude >= 2.1.332`）的个人软件工程师（单用户、单机）。

**产品形态与核心约束**：
- **单二进制与依赖克制（ADR-004）**：不强制仅用纯 Go 标准库，但禁止随意 import 第三方依赖；仅在确有必要时克制引入权威、轻量的第三方库并封装在内部（如边缘渠道适配器 `internal/serve/channel/*` 的官方 SDK），严禁向任意 `internal/*` 公开接口泄漏第三方类型；Web 前端使用 `net/http` + `go:embed`，不引入 Node 构建链。
- **后端解耦与角色准入**：首版按角色接入 Codex 和 Claude Code；角色（设计、开发、评审）、执行后端（Coding Agent CLI）与实际底层模型分别记录，未来其他 Coding Agent 可通过适配器按实测能力逐角色准入。
- **核心引擎无终端耦合**：`internal/engine` 与 `internal/serve` 均严禁读取 `os.Stdin` 或调用 `os.Exit`；`internal/engine` 严禁反向依赖 `internal/serve`；所有远程写操作复用引擎方法、`task.lock` 与 `process_state` 守卫，不绕过状态机、修订上限、调用预算与异构准入。

**明确不做（Non-Goals）**：
- 不做独立桌面工作台（三栏 UI、可视化 DAG、浏览器内代码/Diff 编辑器）。
- 不做全自动研发、自动 `git push` 或发布生产（交付走 `candidate.patch` 校验；本地合并提交或新建本地分支仅在质量通过且经人工显式确认后于原仓本地执行，严禁 `git push`）。
- 不做多人协作、RBAC、租户隔离、公网回调服务器或独立审批流。
- 不引入数据库、内置常驻守护进程（`fuga serve` 仅按需前台运行，可选外部 `launchd` 托管）、自研容器沙箱、分布式恢复引擎或通用动态 DAG。
- 不允许未注册仓库路径的任意远程建单（移动端建单严格限定在全局 `remote.allowed_repos` 白名单内）。

---

## 2. 核心工作流与两类模板

单线程顺序执行，复用同一对异构 Agent 与文件契约；通过配置按需启用前置设计与设计评审闭环：

- **模板一：简单 Bug 修复（`--template bug`）**  
  `定位与实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`
- **模板二：复杂功能或架构调整（`--template feature [--design]`）**  
  `需求与技术设计 (Agent A)` → `独立设计评审 (Agent B)` → `有界设计修订 (<2 轮) / 按需人工确认 (decision.md)` → `代码实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`

```mermaid
flowchart TD
    A["1. 定义任务与模板 (task.md)"] --> B["2. 创建隔离 worktree (~/.fuga/runs/, git worktree --detach + 禁 push)"]
    B --> C{"启用设计阶段?"}
    C -->|"是"| D["Agent A: 产出 design.md"]
    D --> D1["Agent B: 独立设计评审 (绑定 design_hash + 防篡改检查)"]
    D1 --> D2{"有阻塞设计问题?"}
    D2 -->|"有且 设计修订与调用额度充足"| D3["Agent A: 定向修订 design.md"]
    D3 --> D1
    D2 -->|"额度不足或需重大取舍"| D4["暂停等待人工 -> 确认/编辑 decision.md 或 design.md"]
    D4 --> D1
    D2 -->|"无阻塞问题"| D5["按需人工确认 (decision.md; 若实质改方案须复审)"]
    D5 --> F["3. Agent A: 代码实现 + handoff.md"]
    C -->|"否"| F
    F --> G["4. 创建本地 checkpoint commit (冻结候选快照)"]
    G --> H["5. Agent B: 新 Session 只读评审 + 前后篡改检测 -> findings.json"]
    H --> I{"有未解决 HIGH/CRITICAL?"}
    I -->|"有且 代码修订与调用额度充足"| F
    I -->|"额度不足或需架构取舍"| J["暂停等待人工 (WAITING_USER) -> 推送通知 / 卡片按钮"]
    J -->|"确认进程组退出，按 §5.2 重算起点"| R["恢复到首个未完成或已失效的阶段"]
    I -->|"无阻塞项"| K["6. 同 checkpoint 运行 Build/Test/Lint + 前后内容一致性检查"]
    K --> L["7. 导出 candidate.patch + 独立验证区 Tree SHA 校验 + delivery.md"]
```

---

## 3. 核心文件契约与产物结构

所有任务运行目录**严禁放在 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库目录内部**（实测 Codex `workspace-write` 默认放行 `/tmp` 写入），必须存放在用户主目录下的独立运行目录（默认 `~/.fuga/runs/<task-id>/`）：

```text
~/.fuga/runs/<task-id>/
  task.md            # 任务目标、不做事项、模板、设计开关、验收清单、基线 commit、测试命令
  decision.md        # 可选：人工写下的架构约束或取舍（哈希变化触发恢复校验）
  state.json         # 恢复唯一权威源：task_status、quality_status、哈希、进程组守卫、修订计数、证据、用量
  events.jsonl       # 追加式状态跃迁事件流（含 task_status 与单调 transition_seq）
  task.lock          # 常驻非阻塞 flock 文件（永不 unlink，写入轻量诊断 JSON）
  repo/              # git worktree add --detach 建立的隔离工作区（子进程注入 GIT_CONFIG 禁 push）
  v1/
    design.md          # 可选：技术设计与方案取舍
    design-review.json # 可选：绑定 design_hash 的独立设计评审报告
    handoff.md         # Agent A 产出的结构化代码交接包
    findings.json      # Agent B 产出的结构化代码评审报告（绑定 checkpoint_sha）
    checks.log         # 工程验证命令、退出码、前后一致性检查与日志（绑定同一 checkpoint_sha）
    hooks/             # 可选：只读命令钩子原始输出与 pre_context 渲染快照
  v2/                # 修订轮次独立目录；同轮重试另存 attempts/<attempt_id>/，保留旧报告
  delivery.md        # 最终交付报告（目标、改动、Finding 处置、忽略项、测试证据与风险）
  candidate.patch    # 基线到 checkpoint 的完整补丁（经独立工作区 Tree SHA 重建校验）
```

### 3.1 最小产物结构定义

1. **`handoff.md`**：至少包含 ① 实现目标及对应验收项；② 变更文件清单与修改意图；③ 关键实现假设及适用约束；④ 待核查的边界条件；⑤ 已知问题及未解决风险。不复制 Developer 完整历史对话。
2. **`findings.json`**：必须包含 `reviewer_model`、`checkpoint_sha`、`summary` 与 `findings[]`。每条 Finding 包含：`id`、`severity`（`CRITICAL / HIGH / MEDIUM / LOW`）、`location`（`{file, line}`）、`claim`、`evidence`、`suggestion`、`status`（`OPEN / FIXED / REJECTED / IGNORED`）及 `reason`（`REJECTED` / `IGNORED` 时必填）。
3. **`design-review.json`**：复用 `findings.json` 结构，目标字段为 `design_hash`（`design.md` 的 SHA-256），`location` 支持文件与章节/段落位置，`evidence` 可引用需求约束、现有源码或接口契约。
4. **评审输入独立性**：Reviewer 首轮输入以任务目标、有效约束、待评审产物及实际代码为主，不把 Developer 自评结论或预设意见当作已验证事实；`handoff.md` 仅作参考材料。

---

## 4. 功能需求

### 4.1 核心协作与质量闭环（FR-01–FR-12）

| 编号 | 能力名称 | 行为与边界 |
| :--- | :--- | :--- |
| **FR-01** | 项目与角色后端配置 | 需求讨论、技术设计、设计评审、设计问答、开发和代码评审可在独立配置文件中分别选择 Agent 与模型。任务启动前按启用的阶段只读探测，分别核对设计与代码的作者和评审模型，冻结实际模型标识，以每次调用的运行元数据复核。角色能力未知、身份未知、同模型或路由漂移均阻断，对应产物不得作为有效证据。 |
| **FR-02** | 两类模板、文件输入与本地运维 | 通过 `task.md` 选择 Bug 或功能/架构模板；`init` 支持 `--goal`/`--goal-file`、`--decision-file` 与任务级只读钩子环境变量 `--env`；功能/架构模板支持启用 `design.md` → 异构设计评审 → 定向修订/复审 → 按需人工确认（`decision.md`）闭环；本地 CLI 提供 `list` 与持锁只删 `IDLE` 终态任务的 `prune`。 |
| **FR-03** | 隔离工作区与执行准入边界 | 在 `~/.fuga/runs/<task-id>/repo`（原仓外部且不在 `/tmp`）以 `git worktree add --detach` 建独立工作区（见 ADR-005），所有子进程由 `RunProcessGroup` 注入 `GIT_CONFIG_*` 环境变量禁止 `git push`，清理任务时同步注销 worktree；复用实测有效的原生执行权限（默认 Codex `-s workspace-write` 做 Dev，Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only` 做 Reviewer）；必要权限未验证有效时禁止自动写入。 |
| **FR-04** | 版本化产物、Handoff 与只读钩子 | 每轮产物落盘至 `v1/v2/...` 不覆盖历史；阶段交接严格遵循 §3.1 最小结构，仅传递冻结目标、约束、产物与精确快照，不复制全量历史对话。支持可选只读命令钩子（`pre_context` 采集并复用外部上下文，`pre_code_review` 绑定当前 checkpoint 执行检查），输出留痕于 `v<N>/hooks/` 与 `delivery.md`，并做前后工作区防篡改检查，不替代评审与工程验证。 |
| **FR-05** | 异构独立评审与双向防篡改 | 设计评审与代码评审均强制**新 Session + 不同底层模型**及只读权限；代码评审前后校验候选工作区与快照哈希，设计评审前后校验 `design.md` 哈希，发现 Reviewer 篡改立即判本轮失效并还原干净版本。 |
| **FR-06** | 证据核对与 Finding 处置 | 报告绑定目标。人工处置键由阶段、目标哈希、报告尝试 ID 和 Finding ID 组成，保留原报告且仅对该报告生效。新报告重新判定；`FIXED` 需有复审或验证依据，`REJECTED`/`IGNORED` 须记录原因。 |
| **FR-07** | 严格有界自动修订 | 仅在有效报告仍有 `OPEN` 的 `HIGH`/`CRITICAL` 时自动修订。设计和代码分别限修 0–2 轮（`max_revisions` 默认 2）。任务总预算 `max_agent_calls` 默认 16 次，含预检、修订、复审和失败重试；启动前持久占用一次，恢复沿用原计数。任一额度用尽则暂停 `WAITING_USER`。未解决阻塞设计项不得进入正常编码。 |
| **FR-08** | 进程确认与多变更安全恢复 | 启动子进程前先持久化 `LAUNCHING` 标记，暂停或中断后必须确认原进程状态明确且整组进程已退出才允许人工介入或恢复；`fuga resume` 分别对比 `task_spec_hash`（排除验证命令块）、`decision.md`、`design.md`、代码快照与验证命令/规则哈希，恢复起点取“首个尚未完成的必要阶段”与“输入变化使之失效的最早阶段”两者中的**较早者**。 |
| **FR-09** | 同快照工程验证与前后一致性 | 在隔离副本目录对冻结 checkpoint 运行 Build/Test/Lint，验证前后核对正式候选内容与索引一致性（白名单仅豁免**未跟踪**构建缓存与临时产物，任何已跟踪文件或索引变化均判本轮失效并保留差异日志）；须确认实际执行了非零用例（通过内置解析器或 `test_evidence_regex`），退出码非零、无匹配用例或无法确认执行结果均不得标为通过。 |
| **FR-10** | 任务生命周期与质量状态分离 | 允许用户忽略阻塞评审项或导出失败候选，但必须严格分离 `task_status` 与 `quality_status`，保留原始失败事实与 `ignored_findings` 原因，绝不将忽略或失败候选标为 `PASSED`。 |
| **FR-11** | 完整候选快照与 Tree SHA 补丁验证 | 开发/修订后在隔离副本创建本地 checkpoint commit，生成 `git diff --binary <base>..<checkpoint>` 完整补丁；在独立临时验证区检出干净基线、`git apply --index candidate.patch`、比对 `git write-tree` 与 `git rev-parse "${checkpoint_sha}^{tree}"`，仅两者完全一致时认定补丁完整性通过。 |
| **FR-12** | 耗时与用量透明记录 | 在 `state.json` 记录每阶段墙钟耗时、尝试次数与 CLI 实际返回的 Token/费用（Claude 取 `total_cost_usd`/`usage`，Codex 取 `tokens used`）；无法获取记为 `null`/`unknown`，不填 0。 |

### 4.2 远程控制台与飞书文本遥控（R-FR-01–R-FR-06）

| 编号 | 需求 | 说明 |
| :--- | :--- | :--- |
| **R-FR-01** | 任务枚举 | 只读扫描 `runs_root`（支持 `--runs-root` 指定），列出合法任务及 `task_status`/`quality_status`/`current_stage`；跳过非任务目录与软链接，损坏任务的 `state.json` 单独标示异常，不阻断整体列表。 |
| **R-FR-02** | 任务详情 | 展示单任务 `state.json` 摘要、当前活跃评审报告（含 `attempt_id` 与阻塞 `finding_id`）、已忽略处置、验证与补丁证据、`delivery.md`。 |
| **R-FR-03** | 事件时间线 | 基于 `(task_id, transition_seq)` 增量读取 `events.jsonl`（SSE 流式推送或轮询），展示阶段、事件、`task_status` 与 `quality_status`；容忍并发写入半行并在 `ReconcileEvents` 重写后自动去重。 |
| **R-FR-04** | 阻塞/结论通知 | 依据 `events.jsonl` 中真实状态跃迁（`task_status` 变为 `WAITING_USER`/`COMPLETED`/`FAILED`、`quality_status` 变化、阶段完成）经飞书自建应用推送结构化通知卡片；支持 `--no-feishu` 禁用，推送失败旁路降级不影响任务执行。 |
| **R-FR-05** | 受控遥控指令 | Web HTTP 与飞书长连接双向通道支持白名单动作：`POST /api/tasks` 或飞书「新建任务」菜单提交表单（仅限全局 `remote.allowed_repos` 已注册别名建单并异步启动）；仓库查询和帮助通过对应的飞书菜单。恢复、忽略、导出等操作可在飞书任务卡片上执行，写操作复用 `internal/engine`。 |
| **R-FR-06** | 鉴权与防滥用 | 本机 `127.0.0.1` 默认免 Token 但写接口强制 `Host` + `Origin`/`Sec-Fetch-Site` + CSRF token 校验；非回环监听强制 `--token-file`（`0600`）或 `FUGA_SERVE_TOKEN`（禁止明文 `--token`，支持 `/login` 换取 `HttpOnly; SameSite=Strict` 会话 Cookie）；飞书入站强制 `allowed_open_ids` 白名单（空即 Fail-Closed）与 `event_id` 持久化去重；项目级 `.fuga.json` 严禁覆盖远程配置与凭据。 |

### 4.3 飞书交互卡片按钮与移动端表单遥控（C-FR-01–C-FR-08）

> [飞书全流程交互](FEISHU_INTERACTION.md)说明菜单、聊天与卡片的分工。需求讨论的实现契约见[需求讨论与建单恢复](TECH_DESIGN.md#83-需求讨论与建单恢复)。

| 编号 | 需求 | 说明 |
| :--- | :--- | :--- |
| **C-FR-01** | 状态感知卡片按钮渲染 | 按 `TaskStatus`、`QualityStatus` 与 `CandidateAvailable` 渲染操作按钮：通知卡与详情共用操作规则，阻塞项优先处理，无阻塞的 `WAITING_USER`/`FAILED` 可恢复；存在候选快照时，`COMPLETED` 且通过（`PASSED`/`ACCEPTED_WITH_RISKS`）显示 `Export`，未通过或未完成在「更多操作」显示带飞书原生 `confirm` 二次弹窗的 `强制导出 (--force)`；本服务托管的 `RUNNING` 任务可经二次确认后中止。 |
| **C-FR-02** | 长连接事件与卡片回调接入 | 边缘适配层在同一 WebSocket 长连接上注册 `application.bot.menu_v6` 菜单事件与 `card.action.trigger` 卡片回调（提取 `Action.Value` 与 `Action.FormValue`），免公网回调服务器。飞书文本消息不触发命令（SDK 选型见 [TECH_DESIGN.md](TECH_DESIGN.md) §1、§8.2）。 |
| **C-FR-03** | 陈旧卡片防误触 | 按钮与阻塞忽略表单提交载荷绑定发卡时的 `task_id`、`transition_seq`、`fuga_action`（及 `force`）。回调前比对最新 `state.json`，若 `current.TransitionSeq != cardSeq`，拒绝写操作并返回过期 `Toast`，同时回刷移除该旧卡片按钮与表单。 |
| **C-FR-04** | 3 秒响应与原卡片回刷 | `Resume` 在回调内完成前置锁/守卫校验后同步返回 `Toast` 并回刷原卡片；`Export` 与 `create_task` 在 `1500ms` 短同步窗口内完成则同步返回终态 `Toast` + 更新卡片，超时未完先返回进行中 `Toast` 与锁定卡片，完成后异步更新原卡片（失败降级补发文本消息），纳入优雅停机等待。 |
| **C-FR-05** | 入站鉴权与防重放 | 卡片回调依次执行 `HasProcessedEvent(event_id)` → `allowed_open_ids`（空即 Fail-Closed 拒绝）→ 可选 `allowed_chat_ids` → 表单必填项/旧卡预检（不消费 `event_id`）→ `ClaimEvent(event_id)` 原子落盘 `~/.fuga/serve-state.json` → 业务执行。未授权点击仅返回错误 `Toast`、不改原卡片、不泄密，并在本地日志打印 `open_id`/`chat_id`。菜单事件只接受精确键 `new`、`list`、`repos` 和 `help`，要求非空 `event_id`、点击者 `open_id` 命中用户白名单且 `allowed_chat_ids` 为空。`new` 还要求有可选仓库。守卫通过后在受管后台任务中 `ClaimEvent`，并向点击者发送对应卡片或文本结果。 |
| **C-FR-06** | 移动端表单建单（`new` / `create_task`） | 需求讨论关闭时，「新建任务」直接发送单聊表单。开启时，用户可从讨论入口点选「快速创建」打开同一表单。表单含仓库别名、流程模板、目标和可选 `FUGA_TARGET_FILES`，仓库选项仅来自全局 `remote.allowed_repos`。严禁传入任意路径或由项目级配置声明仓库白名单；提交通过校验后同步 `engine.Init`、异步 `engine.Run` 并替换表单为结果卡片防重复建单。 |
| **C-FR-07** | 阻塞卡片内嵌忽略表单（`ignore`） | 非 `RUNNING` 且存在阻塞项时，阻塞卡片内嵌 `select_static` + 原因输入框的忽略表单（单阻塞项自动预选）；提交后原地刷新最新 `transition_seq` 与剩余阻塞项，清空后自动移除表单并保留一键 `Resume` 按钮。 |
| **C-FR-08** | 任务第一阶段 · 需求讨论 | 开启讨论即生成稳定的任务 ID，纳入统一任务列表。查看记录不切换当前讨论，恢复、确认及交付沿用同一 ID。 飞书通道默认提供需求讨论，可通过全局配置关闭。单仓库可直接发需求开启会话，多仓库先选择目标。日常澄清使用普通单聊，优先一次问一个影响范围或验收的问题，提示直接回答或按建议整理。草稿、执行设置与确认使用卡片，支持版本差异、暂存恢复和复制。只在用户确认最新卡片版本后初始化工作区并启动研发。保留快速创建。 |

飞书任务列表显示标题、任务状态、当前阶段和质量结论。任务详情卡、主进度卡、告警卡和完成卡同时显示工程验证结论。任务详情卡仅列出当前待处置的阻塞项，并附阶段、严重级别、简短说明及处置所需的 `finding_id` 和 `attempt_id`。飞书预览仅提供当前设计稿，设计确认卡继续提供确认和修改意见入口。详情首屏只显示当前阶段操作，指定恢复阶段、重绑模型、自定义提交及强制导出收在「更多操作」。已交付任务优先展示分支和提交号。

「讨论这版设计」将单聊输入绑定到指定任务与设计版本。用户可向讨论 Agent 提问，问答与待提交意见分开。发“核对意见”直接取得当前版本的确认卡。用户可以追加、撤回并核对意见，明确点击「提交意见并重写设计」并确认后才能写入决策并重跑。用户修改意见后旧确认失效。关闭讨论时保留设计意见表单。

本地提交优先更新按钮所在卡片。相同目标会话已获得该次提交回执时，仍更新主进度卡，省去独立交付提醒。其他渠道的提交、无成功回执的提交及所有失败事件保留提醒。逐行代码差异、变更统计、验证日志及交付报告可在 Web 控制台或任务所在主机查阅。

---

## 5. 状态契约、安全恢复与运行边界

### 5.1 任务生命周期与质量状态分离

- `task_status`：`RUNNING` / `WAITING_USER` / `COMPLETED` / `FAILED`
- `stage_result`：`PASSED` / `NEEDS_FIX` / `BLOCKED` / `FAILED`
- **必要证据绑定要求**：质量判定必须核验全部必要证据均**存在且绑定到当前有效快照**——① 启用设计阶段时存在绑定当前 `design_hash` 的有效 `design-review.json` 且无未解决阻塞项；② 存在绑定当前 `checkpoint_sha` 的有效 `findings.json`；③ 存在绑定当前 `checkpoint_sha` 的有效工程验证记录（同时绑定验证命令、证据规则）且确认执行用例数 `> 0`；④ 存在绑定当前 `checkpoint_tree` 的 Tree SHA 补丁重建通过记录。

| 情况 | `quality_status` | 说明 |
| :--- | :--- | :--- |
| 当前候选补丁重建失败，或工程验证失败/零匹配用例/无法确认用例执行（无论是否忽略 Finding） | `FAILED` | 仍可 `--force` 导出候选，保留原 `task_status` 与 `quality_status=FAILED` |
| 必要评审缺失/绑定旧快照，或工程验证、补丁重建尚未执行 | `PENDING` | 进行中、中断未验或证据未对齐当前快照 |
| 必要证据齐全且工程验证、补丁均通过，但存在未解决阻塞项 | `FAILED` | 存在未关闭阻塞风险 |
| 当前快照必要评审、工程验证与补丁重建均通过，且用户明确忽略阻塞 Finding | `ACCEPTED_WITH_RISKS` | **不计为正常质量通过**，保留忽略项与原因 |
| 当前快照所有必要评审、工程验证（`> 0` 用例）与补丁重建均通过且无忽略阻塞项 | `PASSED` | 唯一正常质量通过状态 |

### 5.2 安全恢复的最早阶段校验规则

阶段顺序：`design (1)` < `design-review (2)` < `dev (3)` < `review (4)` < `test (5)`。  
恢复起点计算公式：`required_stage = min(first_unfinished_required_stage, earliest_invalidated_stage)`。

| 检测到的状态或变化 | 要求的最早恢复阶段 |
| :--- | :--- |
| 原执行进程组仍存活，或 `process_state` 为 `LAUNCHING`/`UNKNOWN` | **禁止恢复**（解除条件见 [TECH_DESIGN.md](TECH_DESIGN.md) §3.2） |
| 修改了 `task.md` 目标/验收正文（`task_spec_hash`）或 `decision.md`（启用设计阶段） | `design`（1） |
| 修改了 `design.md` | `design-review`（2） |
| 修改了 `task.md` 目标/验收正文或 `decision.md`（未启用设计阶段） | `dev`（3） |
| 修改了代码（隔离目录相对上次 checkpoint 有变化） | `review`（4） |
| 仅修改了验证命令（`test_cmd_hash`）或测试证据规则（`test_rule`） | `test`（5） |
| 无输入变化 | 首个尚未完成的必要阶段（全数完成时仅补交付或返回已有结果） |

### 5.3 执行边界与飞书开放平台前置配置

- **Agent 执行边界**：仅允许使用经实测验证边界的后端角色组合（当前已验证 Codex `-s workspace-write` 做 Dev + Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only` 做 Reviewer）；若后续切换 Claude Code 担任可写 Dev，须先在临时仓通过一次 `/tmp` 外部诱饵拦截测试。
- **工程验证命令写入边界**：Build/Test/Lint 以当前用户权限在隔离副本目录（`~/.fuga/runs/<task-id>/repo`）运行，不引入自研容器沙箱；原仓零写入承诺在工程验证阶段以用户信任候选实际执行的验证脚本遵守写入边界为前提。
- **飞书开放平台前置配置**：启用飞书通知与遥控需开通机器人发消息权限并在开放平台以「长连接」模式订阅 `application.bot.menu_v6` 事件与 `card.action.trigger` 回调后发布版本，详细步骤见 [USER_GUIDE.md](USER_GUIDE.md#63-接入飞书自建应用长连接免公网服务器)。

---

## 6. 核心验收标准

### 6.1 核心闭环验收（AC-01–AC-15）

| 编号 | 场景 | 通过条件 |
| :--- | :--- | :--- |
| **AC-01** | 原仓库保护与执行准入 | 隔离 worktree 位于 `~/.fuga/runs/`、`--detach` 锚定基线、子进程环境变量阻断 `git push`、`prune` 同步注销 worktree；必要权限限制实测有效；任务结束后原仓工作区文件、HEAD、索引、当前分支与未跟踪文件完全不变。 |
| **AC-02** | 双模型连接核对 | 从默认空模型配置预检并记录后端、版本、实际模型和元数据来源。不同后端同模型、身份未知或执行漂移均拦截；只读后端分配可写角色在启动前拒绝。 |
| **AC-03** | 设计评审修订闭环 | 启用设计阶段时完成 `design.md` → 绑定哈希的异构设计评审 → 定向修订（`<2` 轮）→ 复审 → 按需人工确认；输入变化使旧设计评审失效，未解决阻塞设计项不得进入编码。 |
| **AC-04** | 结构化交接与独立输入 | 评审阶段启动全新 Session，交接文件符合 §3.1 最小结构，不复制开发完整对话；Developer 自评不作为 Reviewer 必须接受的事实。 |
| **AC-05** | 代码与设计双向防篡改 | 代码 Reviewer 修改源码或设计 Reviewer 修改 `design.md` 时，前后哈希比对立即捕获，本轮评审失效并还原干净版本。 |
| **AC-06** | 评审报告结构与位置校验 | `findings.json` / `design-review.json` 绑定目标版本并通过结构校验；阻塞 Finding 的文件存在性与行号范围越界被拦截。 |
| **AC-07** | Finding 处置与不可自关 | 同号 Finding 出现在不同阶段、目标或复审报告时，旧处置不能关闭新问题；过期或歧义引用拒绝。保留原因、原报告及 `FIXED` 的独立证据。 |
| **AC-08** | 严格有界修订停止 | 设计/代码分别达配置上限仍有阻塞时暂停；值为 0 直接暂停，大于 2 无效。总调用额度耗尽不再启动新调用，恢复与重试沿用计数，费用未知时同样生效。 |
| **AC-09** | 进程未退禁止恢复 | 原执行子进程组仍存活（含父退子存）或处于 `LAUNCHING`/`UNKNOWN` 状态时，`fuga resume` 被明确拦截。 |
| **AC-10** | 多变更安全恢复 | 人工改代码后 `resume --from test` 被拦截并要求至少从 `review` 恢复；设计评审中断后改代码回到 `design-review`；仅改验证命令仅重跑 `test`；多变更取最早阶段。 |
| **AC-11** | 同快照验证与前后一致性 | Review、Build/Test/Lint 与交付对应同一候选；验证前后核对正式候选与索引，白名单仅豁免未跟踪产物，已跟踪文件/索引变化即判失效；退出码非零或零匹配用例不得判 `PASSED`。 |
| **AC-12** | 质量状态诚实性 | 验证/重建失败优先记 `FAILED`；缺失当前证据保持 `PENDING`；忽略阻塞且其余证据通过记 `ACCEPTED_WITH_RISKS`；`export --force` 保留原 `task_status` 与 `quality_status=FAILED`。 |
| **AC-13** | 完整补丁与 Tree SHA 重建 | 含新增、修改、删除、二进制及执行位变更的候选，在独立验证区检出基线并 `git apply --index candidate.patch` 后，`git write-tree` 与目标 checkpoint Tree SHA 完全一致。 |
| **AC-14** | 绝不自动合入或推送 | 全程不对原仓库执行 `merge`/`rebase`/`push`，不向远程仓库推送。 |
| **AC-15** | 异常、未知用量与离线可读 | CLI 超时/崩溃保留已有产物；未知 Token/费用记为 `null`/`unknown`；全部产物可离线阅读。 |

### 6.2 远程控制台与飞书通道验收（R-AC-01–R-AC-07）

- **R-AC-01（监听与鉴权门禁）**：默认监听 `127.0.0.1:<port>`；非回环缺少有效 `--token-file`（`0600`）或 `FUGA_SERVE_TOKEN` 拒绝启动（退出码 `2`）；本机写接口收到跨站 `Origin` 或非回环 `Host` 拒绝（HTTP `403`）。
- **R-AC-02（只读一致性与容错）**：列表/详情与 `state.json` 逐字段一致；含非任务目录、软链接或损坏 `state.json` 时接口不崩溃且如实标示。
- **R-AC-03（逻辑游标续读与重写兼容）**：基于 `(task_id, transition_seq)` 持久化游标，重启或 `ReconcileEvents` 重写后不重复、不丢失。
- **R-AC-04（受控 `ignore` 与 `export`）**：支持 `finding_id`/`--reason`/`--report`（歧义返回 `400`）；`export` 通过 Tree SHA 校验，`--force` 遵守 Q-005。
- **R-AC-05（异步 `resume`、并发冲突与优雅停机）**：按 `orig_repo` 动态构造 `Engine`，受理返回 `202`；锁冲突或并发运行映射 `409` 且 Fail-Closed；`SIGINT`/`SIGTERM` 取消并等待子进程组退出确认。
- **R-AC-06（飞书通知、白名单与防重放）**：仅在真实状态跃迁触发一次，失败旁路降级；空 `allowed_open_ids` Fail-Closed；非白名单拒绝；重复 `event_id` 不重复执行；项目 `.fuga.json` 无法覆盖远程配置。
- **R-AC-07（边界与回归）**：遵循 ADR-004 依赖克制且所有 `internal/*` 导出接口不泄漏第三方类型，核心与通用移动层不导入 `internal/serve/channel/*`，`internal/engine` 不反向依赖 `internal/serve*`，无 `os.Stdin`/`os.Exit`；`go vet ./...` 与 `go test -race ./...` 全绿。

### 6.3 飞书交互卡片与移动端表单验收（C-AC-01–C-AC-09）

- **C-AC-01（按钮与表单渲染）**：`WAITING_USER` 有候选且无阻塞时提供恢复，带 `confirm` 弹窗的 `Export --force` 在「更多操作」中；`COMPLETED` + `PASSED` / `ACCEPTED_WITH_RISKS` 提供普通 `Export` 及符合条件的本地提交按钮；本服务托管的 `RUNNING` 任务提供带二次确认的中止按钮；存在阻塞项且非 `RUNNING` 时内嵌 `fuga_ignore_form`（单条预选），已终结/过期卡片移除全部按钮与表单。
- **C-AC-02（陈旧卡片拦截）**：`transition_seq` 落后于当前 `state.json` 时拒绝 `resume`/`export`/`ignore` 写操作，返回过期 `Toast` 并回刷移除按钮与表单。
- **C-AC-03（安全链与防重放）**：空 `allowed_open_ids`、非白名单操作者或非白名单会话全部拒绝且仅返错误 `Toast`、不改原卡片；相同 `event_id`（含重启后）不重复执行；表单必填项缺失时不消费 `event_id`。
- **C-AC-04（`Resume`/`Export`/`CreateTask` 回调与 3s 超时兜底）**：`Resume` 同步返受理 `Toast` + 更新卡片；快速 `Export` / `CreateTask` 同步返终态 `Toast` + 更新卡片；慢速操作在 `1500ms` 窗口内返进行中 `Toast` 并锁定卡片，完成后异步更新原卡片/降级发文本，并纳入优雅停机等待。
- **C-AC-05（架构与依赖边界）**：边缘层飞书依赖严格遵守 ADR-002，自动化边界测试 `TestArchitectureAndDependencyBoundaries` 全绿。
- **C-AC-06（真实飞书联调）**：发布菜单事件与卡片回调后，验证建单表单、分页任务列表、仓库列表和帮助。打开任务后验证状态、工程验证结论、当前设计稿及设计确认，并检查旧 Diff 按钮仅提示停用。验证失败和完成通知，以及恢复、忽略、设计意见、中止、导出与本地提交。写操作显示原生二次确认并通过状态守卫，无控制台链接时强制导出卡仍显示结论。普通文本和群聊 @ 均不触发命令。启用需求讨论后，单仓库首条普通需求开启讨论，多仓库先选择目标。修改设置、重试和启动优先更新原卡，放弃仅需一次确认。
- **C-AC-07（白名单仓库建单与 HTTP API）**：`remote.allowed_repos` 校验别名格式、大小写去重、波浪号展开与目录存在，且项目级 `.fuga.json` 仍拒绝 `remote`（Q-008）；`POST /api/tasks` 执行认证与 CSRF 校验，继承目标仓 `.fuga.json` 且锁死 `RunsRoot`，返回 `202 Accepted`。
- **C-AC-08（阻塞卡片连续忽略与一键恢复）**：忽略多条阻塞项中的一条后原卡片原地刷新最新 `transition_seq` 与剩余选项；忽略最后一条后自动移除忽略表单并保留最新 `transition_seq` 的可用 `Resume` 按钮。
- **C-AC-09（需求确认与幂等建单）**：未开始讨论时只返回入口。开启后可在任务列表查看、暂存、恢复同一讨论，交接不重复列出。进入研发后可追溯已确认版本。快速创建不补造讨论记录。入口原地切换为聊天提示。接收补充、解析基线不单独发卡，每轮只投递最终结果。普通追问用文本，卡片不另设补充输入框。未核对仓库资料不显示重试。用户可发“查看草稿”管理当前讨论，发“按建议整理”请求起草，文字“确认”只引导处理待决项或查看最新版卡片。未处理的补充或待决问题阻止确认，旧卡拒绝写入，基线前移后须重新确认。重复点击和重启恢复最多创建并启动一次任务，讨论建单的进度只回原会话。

#### 需求讨论发布验证

使用测试飞书应用和配置的受限 Agent 演练单聊、暂存重启、旧卡拒绝、分支前移、重复确认、进度回推及关闭开关后直接建单。记录 SDK 和 CLI 版本、回调耗时、任务数量及脱敏结果。

2026-12-12，D01–D08 通过本地自动化验收，覆盖配置、固定提交取证、模型适配、飞书 SDK 和讨论交接。同日使用 Codex CLI 0.177.3 和本机 ChatGPT 登录验证受限适配器，请求 `gpt-6.3-astra`（`high`）并收到符合输出 schema 的结果。飞书端到端联调留待测试应用演练。
