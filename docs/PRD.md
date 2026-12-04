# PRD v1.3｜Fuga（赋格）个人多 Agent 研发协作工具（最终实施版）

**项目名称**：Fuga（赋格）｜**代码仓库**：`fuga`（备选 `fuga-dev`）｜**CLI 命令**：`fuga`  
**版本**：v1.3（最终实施基线 · 已同步品牌名）· 2026-12-03  
**配套文档**：`技术方案 v1.0｜个人多 Agent 研发协作 CLI.md`  
**立项与验证说明**：本版本基于已通过终审复核的 PRD v1.2，补齐 G0 第一阶段实测结论（PF-01～PF-05 全部通过）与 4 条实施细化语义。用户已明确决定跳过剩余 4 个 H1 历史样本与 G2 对照实验，直接进入轻量 CLI 实施；后续日常使用中需自行留意实际效率与模型成本。**继续维持不继承 v0.1–v0.11 历史附录及旧 AC 的原则**，全文锁定 12 条核心需求（FR-01~12）与 15 条核心验收标准（AC-01~15）。

## 1. 产品定位与核心价值

**定位**：**Fuga（赋格）** 是一款面向个人软件工程师的本地轻量多 Agent 研发协作与质量闭环工具（当前形态为单二进制 CLI + 本地文件契约，长期可平滑演进为支持本地 CLI 与手机远程控制 Agent 工作的个人研发引擎）。

核心价值：**个人开发者无需充当多 Agent 之间的人肉复制粘贴总线与质量复核员，即可在同一套顺序文件契约下，按需完成“设计/设计评审 → 实现 → 独立代码评审 → 工程验证 → 完整补丁交付”的受控协作，并保留全部技术决策权与代码合入权。**

**产品形态与投入边界**：
- 单用户本地 macOS CLI 工具（`fuga`，Go 1.22+ 单二进制零运行时依赖），辅以本地 Markdown/JSON 报告与追加式 `events.jsonl` 事件流。
- 首版规划投入 **5–8 人日**，不引入数据库、常驻服务、通用编排引擎、自研 Coding Harness 或独立桌面 GUI（核心引擎接口预留未来手机远程 Web/IM Bot 控制扩展位）。

## 2. 目标用户与非目标

**目标用户**：熟练使用 Git、IDE 与至少两个本地 Coding Agent（实测环境：`codex-cli 0.171.0`、`claude 2.1.332`）的个人软件工程师。

**明确不做（Non-Goals）**：
- 首版不做独立桌面工作台（三栏 UI、可视化 DAG、全局决策中心）。
- 全自动研发、自动 `git merge` / `push` / 发布生产。
- 多人协作、RBAC、审批乐观锁、独立 `RiskAcceptance` 审批流。
- 自研容器/进程沙箱、并发写入租约、分布式恢复引擎、通用模型路由网关。
- 通用向量记忆平台、自动全仓语义影响分析、独立 ChangeSet 服务或通用 Schema Registry。

## 3. 核心工作流与两类模板

单线程顺序执行，复用同一对异构 Agent 与文件契约；通过配置按需启用前置设计与设计评审闭环：

- **模板一：简单 Bug 修复**  
  `定位与实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`
- **模板二：复杂功能或架构调整（按需启用设计闭环）**  
  `需求与技术设计 (Agent A)` → `独立设计评审 (Agent B)` → `有界设计修订 (<2 轮) / 按需人工确认 (decision.md)` → `代码实现 (Agent A)` → `本地 Checkpoint 快照` → `独立代码评审 (Agent B)` → `有界定向修复 (<2 轮)` → `同快照工程验证` → `Tree SHA 补丁校验与交付`

```mermaid
flowchart TD
    A["1. 定义任务与模板 (task.md)"] --> B["2. 独立副本克隆 (~/.fuga/runs/, --no-hardlinks, 移除 remote)"]
    B --> C{"启用设计阶段?"}
    C -->|"是"| D["Agent A: 产出 design.md"]
    D --> D1["Agent B: 独立设计评审 (绑定 design_hash + 防篡改检查)"]
    D1 --> D2{"有阻塞设计问题?"}
    D2 -->|"有且 design_revision < 2"| D3["Agent A: 定向修订 design.md"]
    D3 --> D1
    D2 -->|"已满 2 轮或需重大取舍"| D4["暂停等待人工 -> 确认/编辑 decision.md 或 design.md"]
    D4 --> D1
    D2 -->|"无阻塞问题"| D5["按需人工确认 (decision.md; 若实质改方案须复审)"]
    D5 --> F["3. Agent A: 代码实现 + handoff.md"]
    C -->|"否"| F
    F --> G["4. 创建本地 checkpoint commit (冻结候选快照)"]
    G --> H["5. Agent B: 新 Session 只读评审 + 前后篡改检测 -> findings.json"]
    H --> I{"有未解决 HIGH/CRITICAL?"}
    I -->|"有且 code_revision < 2"| F
    I -->|"已满 2 轮或需架构取舍"| J["暂停等待人工 (WAITING_USER)"]
    J -->|"确认进程组退出 -> 人工改代码/约束 -> 多变更取最早阶段 resume"| F
    I -->|"无阻塞项"| K["6. 同 checkpoint 运行 Build/Test/Lint + 前后内容一致性检查"]
    K --> L["7. 导出 candidate.patch + 独立验证区 Tree SHA 校验 + delivery.md"]
```

## 4. 核心文件契约

所有任务运行目录**严禁放在 `/tmp` 或 `$TMPDIR`**（G0 实测确认 Codex `workspace-write` 默认放行 `/tmp` 写入），必须统一存放在用户主目录下的独立运行目录 `~/.fuga/runs/<task-id>/`：

```text
~/.fuga/runs/<task-id>/
  task.md            # 任务目标、不做事项、模板、设计开关、验收清单、基线 commit、测试命令
  decision.md        # 可选：人工写下的架构约束或取舍（哈希变化触发恢复校验）
  state.json         # task_status、quality_status、各阶段哈希、active_pid/pgid、修订计数、耗时与用量
  repo/              # git clone --local --no-hardlinks 建立的独立副本（已移除 remote）
  v1/
    design.md          # 可选：技术设计与方案取舍
    design-review.json # 可选：绑定 design_hash 的独立设计评审报告
    handoff.md         # Agent A 产出的结构化代码交接包
    findings.json      # Agent B 产出的结构化代码评审报告（绑定 checkpoint_sha）
    checks.log         # 工程验证命令、退出码、前后一致性检查与日志（绑定同一 checkpoint_sha）
  v2/                # 修订轮次独立目录，不覆盖历史记录
  delivery.md        # 最终交付报告（目标、改动、Finding 处置、忽略项、测试证据与风险）
  candidate.patch    # 基线到 checkpoint 的完整补丁（经独立工作区 Tree SHA 重建校验）
```

### 4.1 最小产物结构定义

1. **`handoff.md`**：至少包含 ① 实现目标及对应验收项；② 变更文件清单与修改意图；③ 关键实现假设及适用约束；④ 待核查的边界条件；⑤ 已知问题及未解决风险。不复制 Developer 完整历史对话。
2. **`findings.json`**：必须包含 `reviewer_model`、`checkpoint_sha`、`summary` 与 `findings[]`。每条 Finding 包含：`id`、`severity`（`CRITICAL / HIGH / MEDIUM / LOW`）、`location`（`{file, line}`）、`claim`、`evidence`、`suggestion`、`status`（`OPEN / FIXED / REJECTED / IGNORED`）及 `reason`（`REJECTED` / `IGNORED` 时必填）。
3. **`design-review.json`**：复用 `findings.json` 结构，目标字段为 `design_hash`（`design.md` 的 SHA-256），`location` 支持文件与章节/段落位置，`evidence` 可引用需求约束、现有源码或接口契约。
4. **评审输入独立性**：Reviewer 首轮输入以任务目标、有效约束、待评审产物及实际代码为主，不把 Developer 自评结论或预设意见当作已验证事实；`handoff.md` 仅作参考材料。

## 5. 精简功能需求（12 条核心 FR）

| 编号 | 能力名称 | 行为与边界 |
| :--- | :--- | :--- |
| **FR-01** | 项目与双后端配置 | 配置目标仓库路径、默认验证命令及两个本地 CLI 后端；运行前冻结实际底层模型名（已实测 `codex` + `claude` 异构可用），模型未知或相同时明确阻断提示。 |
| **FR-02** | 两类模板与设计评审闭环 | 通过 `task.md` 选择 Bug 或功能/架构模板；功能/架构模板支持启用 `design.md` → 异构设计评审 → 定向修订/复审 → 按需人工确认（`decision.md`）闭环；人工决定实质改变已评审方案时触发设计核对与复审。 |
| **FR-03** | 独立副本与执行准入边界 | 在 `~/.fuga/runs/<task-id>/repo`（原仓外部且不在 `/tmp`）以 `git clone --local --no-hardlinks` 建独立副本并移除 remote；复用实测有效的原生执行权限（默认 Codex `-s workspace-write` 做 Dev，Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only` 做 Reviewer）；必要权限未验证有效时禁止自动写入。 |
| **FR-04** | 版本化产物与 Handoff 交接 | 每轮产物落盘至 `v1/v2/...` 不覆盖历史；阶段交接严格遵循第 4.1 节最小结构，仅传递冻结目标、约束、产物与精确快照，不复制全量历史对话。 |
| **FR-05** | 异构独立评审与双向防篡改 | 设计评审与代码评审均强制**新 Session + 不同底层模型**及只读权限；代码评审前后校验候选工作区与快照哈希，设计评审前后校验 `design.md` 哈希，发现 Reviewer 篡改立即判本轮失效并还原干净版本。 |
| **FR-06** | 证据核对与 Finding 处置 | 评审报告绑定目标版本（`design_hash` / `checkpoint_sha`）；阻塞 Finding 须带可定位位置与依据并经脚本校验；支持 `OPEN/FIXED/REJECTED/IGNORED`（后两者记原因），Developer 不可自述关闭为 `FIXED`。 |
| **FR-07** | 严格有界自动修订 | 设计评审与代码评审分别维护修订计数，仅当 `revision_count < 2` 且存在未解决 `HIGH/CRITICAL` 问题时自动定向修订并复审（绝不跑第 3 轮），共同受任务总预算约束；未解决阻塞设计项不得直接进入正常编码。 |
| **FR-08** | 进程确认与多变更安全恢复 | 暂停或中断后必须确认原 Agent 进程组已退出才允许人工介入或恢复；`fuga resume` 对比代码快照、`design.md`、`task.md`、`decision.md`、测试命令哈希，同时发生多种变更时取所有命中规则中**最早**的有效阶段。 |
| **FR-09** | 同快照工程验证与前后一致性 | 对冻结 checkpoint 运行 Build/Test/Lint，并在验证前后核对正式候选内容与索引一致性（允许配置白名单排除构建缓存与临时产物）；若测试过程意外修改正式源码，本轮验证失效并保留差异日志；退出码非零或无匹配用例不得标为通过。 |
| **FR-10** | 任务生命周期与质量状态分离 | 允许用户忽略阻塞评审项或导出失败候选，但必须严格分离 `task_status` 与 `quality_status`，保留原始失败事实与 `ignored_findings` 原因，绝不将忽略或失败候选标为 `PASSED`。 |
| **FR-11** | 完整候选快照与 Tree SHA 补丁验证 | 开发/修订后在隔离副本创建本地 checkpoint commit，生成 `git diff --binary <base>..<checkpoint>` 完整补丁；在独立临时验证区检出干净基线、`git apply --index candidate.patch`、比对 `git write-tree` 与 `git rev-parse "${checkpoint_sha}^{tree}"`，仅两者完全一致时认定补丁完整性通过。 |
| **FR-12** | 耗时与用量透明记录 | 在 `state.json` 记录每阶段墙钟耗时、尝试次数与 CLI 实际返回的 Token/费用（Claude 取 `total_cost_usd`/`usage`，Codex 取 `tokens used`）；无法获取记为 `null`/`unknown`，不填 0。 |

## 6. 状态契约、安全恢复与准入规则

### 6.1 任务生命周期与质量状态分离
- `task_status`：`RUNNING` / `WAITING_USER` / `COMPLETED` / `FAILED`
- `stage_result`：`PASSED` / `NEEDS_FIX` / `BLOCKED` / `FAILED`
- `quality_status` 判定规则：

| 情况 | `quality_status` | 说明 |
| :--- | :--- | :--- |
| 必要验证尚未完成 | `PENDING` | 进行中或中断未验 |
| 所有必要评审与工程验证均满足 | `PASSED` | 唯一正常质量通过状态 |
| 必要工程验证通过，但用户明确忽略阻塞 Finding | `ACCEPTED_WITH_RISKS` | **不计为正常质量通过**，保留忽略项与原因 |
| 必要工程验证失败或无法确认通过（无论是否忽略 Finding） | `FAILED` | 仍可导出候选，状态保持 `FAILED` 不升级 |

### 6.2 安全恢复的最早阶段校验规则（多变更取最早）
阶段顺序定义为：`design (1)` < `design-review (2)` < `dev (3)` < `review (4)` < `test (5)`。

| 检测到的变化 | 要求的最早恢复阶段 |
| :--- | :--- |
| 原执行进程组（`active_pgid`/`active_pid`）尚未确认退出 | **禁止恢复** |
| 修改了 `task.md` 目标/验收或 `decision.md`（启用设计阶段且实质改变方案） | `design`（1）或 `design-review`（2） |
| 修改了 `design.md` | `design-review`（2） |
| 修改了 `task.md` / `decision.md`（未启用设计阶段） | `dev`（3） |
| 修改了代码（隔离目录相对上次 checkpoint 有变化） | `review`（4） |
| 仅修改验证命令 | `test`（5） |
| 代码、设计与约束均未变化 | 原中断阶段 |

当同时命中多条变化时，取**序号最小（最早）**的阶段作为本次 `fuga resume` 允许的最晚起点。

### 6.3 执行边界准入规则（已由 G0 实测确认默认组合）
- 仅允许使用经实测验证边界的后端角色组合；当前已验证：**Codex `-s workspace-write`（Dev，运行于 `~/.fuga/runs/`）+ Claude `--disallowedTools "Edit,Write,Bash"` 或 Codex `-s read-only`（Reviewer）**。
- 如后续切换 Claude Code 担任可写 Dev，须先在临时仓通过一次 `/tmp` 外部诱饵拦截测试。

## 7. 核心验收标准（15 条 AC）

| 编号 | 场景 | 通过条件 |
| :--- | :--- | :--- |
| **AC-01** | 原仓库保护与执行准入 | 隔离副本位于 `~/.fuga/runs/`、`--no-hardlinks`、已移除 remote；必要权限限制实测有效；任务结束后原仓 HEAD、索引、工作区与未跟踪文件完全不变。 |
| **AC-02** | 双模型连接核对 | `state.json` 准确记录实际调用的两个后端与不同底层模型名；模型相同或未知时明确阻断提示。 |
| **AC-03** | 设计评审修订闭环 | 启用设计阶段时完成 `design.md` → 绑定哈希的异构设计评审 → 定向修订（`<2` 轮）→ 复审 → 按需人工确认；设计或方案约束变化后旧设计评审失效，未解决阻塞设计项不得直接进入正常编码。 |
| **AC-04** | 结构化交接与独立输入 | 评审阶段启动全新 Session，核心交接文件符合第 4.1 节最小结构，不复制开发完整对话；Developer 自评不作为 Reviewer 必须接受的事实。 |
| **AC-05** | 代码与设计双向防篡改 | 模拟代码 Reviewer 修改源码或设计 Reviewer 修改 `design.md` 时，前后哈希比对立即捕获，本轮评审失效并还原干净版本。 |
| **AC-06** | 评审报告结构与位置校验 | `findings.json` / `design-review.json` 绑定目标版本并通过结构校验；阻塞 Finding 的位置与证据可追溯，行号越界或文件不存在被拦截。 |
| **AC-07** | Finding 处置与不可自关 | 支持 `OPEN/FIXED/REJECTED/IGNORED`（后两者记原因）；Developer 自述修复未经复审/验证前不得标记为 `FIXED`。 |
| **AC-08** | 严格有界修订停止 | 设计评审与代码评审分别在 `revision_count == 2` 仍有阻塞项时立即暂停为 `WAITING_USER`，绝不执行第 3 轮。 |
| **AC-09** | 进程未退禁止恢复 | 原执行子进程组仍存活或状态未知时，执行 `fuga resume` 被明确拦截。 |
| **AC-10** | 多变更安全恢复 | 确认进程停止后，人工手改代码尝试 `fuga resume --from test` 被拦截并要求至少从 `review` 恢复；同时修改 `decision.md` 与代码时取最早阶段。 |
| **AC-11** | 同快照验证与前后内容检查 | Review、Build/Test/Lint 与交付对应同一实际候选内容；验证前后均核对正式候选内容与索引，HEAD 不变但测试意外修改正式源码时本轮验证失效；退出码非零或无匹配用例不得标为 `PASSED`。 |
| **AC-12** | 质量状态诚实性 | 忽略阻塞项且工程验证通过时 `quality_status=ACCEPTED_WITH_RISKS`（不计正常通过）；工程验证失败时即使导出候选仍保持 `FAILED`；原始失败与忽略原因完整保留。 |
| **AC-13** | 完整补丁与 Tree SHA 重建验证 | 含新增、修改、删除、二进制及文件模式变更的候选，在独立临时验证区检出干净基线并 `git apply --index candidate.patch` 后，`git write-tree` 与目标 checkpoint 的 Tree SHA 完全一致。 |
| **AC-14** | 绝不自动合入或推送 | 全程不对原仓库执行 `merge`/`rebase`/`push`，也不向任何远程仓库推送。 |
| **AC-15** | 异常、未知用量与离线可读 | CLI 超时/崩溃安全保留已有产物；无法获取 Token/费用记为 `null`/`unknown`；全部产物可离线直接阅读。 |
