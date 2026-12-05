# M2 技术方案评审前检查报告（`002-m2-tech-design`）

> 本报告依据 `.ket/skills/review/SKILL.md` 生成。2026-12-05 维护者 `guanz42` 已全部按推荐方案拍板确认第 4 节全部 5 项 `ai_draft`，其中 3 项已沉淀为已答复问题（[Q-002](../../questions/Q-002.md)、[Q-003](../../questions/Q-003.md)、[Q-004](../../questions/Q-004.md)），全部 5 项结论均已回写至对应能力规则与 `docs/TECH_DESIGN.md`。

---

## 1. 触发条件与范围（Triggers & Scope）

- **任务 slug**：`002-m2-tech-design`（M2 技术方案设计：T2.2 `internal/provider`、T2.3 `internal/prompt`、T2.4/T2.5 `internal/engine` 及对 `internal/state` 的最小衔接）
- **固定知识提交 SHA**：`9404c9421f567e8533121659fc3bfa381fa7d3d1`
- **固定代码基线 SHA**：`9404c9421f567e8533121659fc3bfa381fa7d3d1`（本机实测环境补充：`macOS 26.6.2`、`git 2.50.1`、`codex-cli 0.174.0`、`claude 2.1.336`）
- **受影响能力**：`provider-governance`、`workflow-orchestration`、`task-state-recovery`、`workspace-integrity`、`report-validation`（全部 5 个已声明能力）
- **数据契约 / 共享表**：`none`（Fuga 零数据库架构，全部状态基于本地文件）
- **关联仓库**：`main`（单仓 CLI）
- **KET 确定性收集摘要**：
  - `ket doctor --json`：`environment_state: READY`，`knowledge_readiness: USABLE`
  - `ket context --task 002-m2-tech-design --include-worktree --format markdown`：`Discovery: COMPLETE`，`Rule coverage: enabled (5/5 recorded rule(s))`，`Open questions: 0`，`Pending writebacks: 0`
  - `ket validate --as-of 2026-12-05 --json`：`errors: 0, warnings: 0, review_required: 0`
  - `Readiness notices`：`No data contracts linked (Related tables: none)`（符合 Fuga 零数据库定位；本次直接核查了 `state.json`/`events.jsonl`/`task.lock`/报告 JSON 契约与 Go 基线源码）
- **省略/未检索范围**：无外部仓库；未调用真实收费 LLM API 执行探测（仅运行只读 `--version`/`--help` 与 `sysctl` 核查）。

---

## 2. 已有权威依据（Existing Evidence）

### 2.1 已记录权威规则与已采纳 ADR（`recorded` · `written`）

1. **`provider-governance`**（`.ket/references/provider-governance/rules.md`）：
   - 首次业务调用前分别只读探测并冻结双方模型身份；每次执行复核实际身份与冻结值，`same_model` / `unknown` / `drifted` 均阻断且产物不得入账，可写调用发生漂移须隔离并恢复阶段前候选。
   - 进程组统一 `Setpgid: true`，启动前原子登记 `attempt_id`、`boot_id`、`LAUNCHING` 与预占预算（失败/中断不返还）；终止先 `SIGTERM` 后 `SIGKILL` 并复核，仅 `ESRCH` 判已退，权限错误归 `UNKNOWN`。
   - Codex 产物仅读 `-o` 文件，严禁从 stdout 解析业务 JSON；Claude 解析末行 JSON envelope；未知 Token/费用记 `null`/`unknown`。
2. **`workflow-orchestration`**（`.ket/references/workflow-orchestration/rules.md`）与 **[Q-001](../../questions/Q-001.md)**（`answered`，`guanz42` 于 `2026-12-04` 经 `chat` 确认、已回写）：
   - Bug 与 Feature 双模板、设计与代码各自 `revision_count < max_revisions`（仅允许 `0/1/2`）且共享 `max_agent_calls`（默认 `16`）；`task_status` 与 `quality_status` 严格分离；退出码 `0/1/2`（安全拦截优先 `2`）。
   - `<task-dir>/task.lock` 采用非阻塞 `syscall.Flock(fd, LOCK_EX|LOCK_NB)`（永不 `unlink`，Go 默认 `O_CLOEXEC` 不继承给子进程，锁内 JSON 仅作诊断），覆盖 `run`/`resume`/`ignore`/`export`，`status` 无锁只读；锁冲突或系统错误时 Fail-Closed，严禁改写 `state.json`/`events.jsonl`，返回退出码 `2`。
3. **`task-state-recovery`**（`.ket/references/task-state-recovery/rules.md`）：
   - `state.json` 原子写为唯一权威源；先提交状态再追加同 `transition_seq` 的 `events.jsonl`；恢复前先幂等补齐 `state_reconciled`。
   - `resume` 取 `min(first_unfinished, earliest_invalidated)`；`RUNNING` 存活、`LAUNCHING`、`UNKNOWN`（除明确系统重启证明外）一律拒绝恢复并退出 `2`，严禁向未确认 PGID 发终止信号。
   - 仅修改 `test_cmd` 或 `test_evidence_regex` 时仅从 `test` 重跑，保留已有评审与补丁证据，使旧测试结果失效。
4. **`workspace-integrity`**（`.ket/references/workspace-integrity/rules.md`）与 **`report-validation`**（`.ket/references/report-validation/rules.md`）：
   - `runs_root` 拒绝 `/tmp`、`/private/tmp`、`$TMPDIR` 与原仓内部；`ignore_build_globs` 仅豁免 `??` 未跟踪产物；评审与验证前后核对一致性；补丁重建须满足 `git write-tree == checkpoint_tree`。
   - 评审报告绑定当前目标哈希；人工处置键为 `(stage, target_hash, report_attempt_id, finding_id)`，模型不得自关或自忽略。
5. **已采纳 ADR**：[ADR-001](../../decisions/ADR-001.md)（`written` · `accepted`，KET v2 自举知识管理与 `ai_draft` 来源纪律）。

### 2.2 基线源码已核查安全项（附 `file:line`）

- **P2 · 未知用量/用例数 `null` 语义**：`internal/state/state.go:103-118`（`TestEvidence.ExecutedCount *int`）与 `internal/state/state.go:169-187`（`StageRecord.TokensUsed *int64`, `CostUSD *float64`）均无 `omitempty`，`internal/state/state_test.go:53-60, 797-839` 已覆盖显式 `null` 与 `0` 的区分。
- **P2 · 事件流崩溃截断修复**：`internal/state/state.go:394-505`（`ReconcileEvents`）仅修复未换行截断尾行且按 `transition_seq` 幂等去重，保留中间或已闭合的损坏审计行报错。
- **P3 · 路径红线与已跟踪文件零豁免**：`internal/config/config.go:165-231` 已校验 `/tmp`、`/private/tmp`、`$TMPDIR`、`os.TempDir()` 与原仓内部；`internal/gitops/gitops.go:222-355` 对所有非 `??` 条目及可执行权限位（`100644`/`100755`）零豁免。
- **P3 · 模型自忽略防御**：`internal/validator/validator.go:90-101`（`BlockingFindingIDs`）保留模型自标 `IGNORED` 的阻塞项，最终由 `internal/state/state.go:844-889`（`HasIgnoredFinding`）按用户四元组严格裁决。

### 2.3 候选材料分区（`ai_draft`）

- [01-design.md](01-design.md) 为本次 M2 技术方案草案，其中涉及的 5 条待拍板边界在下方第 4 节均以 `ai_draft` 显式标出，不得视为已确认规则。

---

## 3. 冲突、覆盖缺口与跨仓触点（Conflicts, Coverage Gaps & Cross-Repo Touchpoints）

### 3.1 规格与基线代码矛盾（Spec-to-Baseline Conflicts）

1. **`internal/state/state.go:758-780` 与 `task-state-recovery` 规则 `idle-test-cmd` 冲突**：
   - **基线代码**：`TaskState.InvalidateFromStage(stage)` 第 778–779 行无条件执行 `st.Evidence.Patch = nil`，即使 `stage == StageTest` 也会抹除已绑定当前 `checkpoint_tree` 的补丁重建证据。
   - **权威规则**：`.ket/references/task-state-recovery/rules.md:17`（`idle-test-cmd`）明确要求“仅 `test_cmd` 或测试证据规则变化时从 `test` 重跑；**保留已有评审与补丁证据**，但必须使旧测试结果失效”。
   - **处理方案**：已纳入 `01-design.md` §6，在 T2.4/T2.5 实施前同步修正 `InvalidateFromStage`（`stage != StageTest` 时才清空 `st.Evidence.Patch`）并补单测。

2. **`internal/validator/validator.go:121-134` 与模型归一化契约存在潜在衔接冲突**：
   - **基线代码**：`CheckReviewerModel(report, expectedModel)` 对 `report.ReviewerModel` 与 `expectedModel` 做精确字符串相等比较（`actual != expected`）。
   - **设计触点**：`docs/G0_PREFLIGHT_RECORD.md:10` 实测 Claude 路由返回模型名为 `workbuddy/deepseek-v4.1-flash[1m]`；若 `provider` 将冻结的 `ActualModel` 归一化为 `deepseek-v4.1-flash`，而评审报告中填写的是原始名或归一化名之一，直接传未对齐字符串会导致确定性误拒（见第 4 节 `ai_draft-05`）。

### 3.2 KET 知识过期信号（`ket stale`）

`ket stale --json` 在基线 `9404c94` 上报出 5 条 `KET_STALE_CANDIDATE`（`REVIEW_REQUIRED`）：
- `provider-governance`（`8e963f51..9404c942`：`AGENTS.md`、`docs/TECH_DESIGN.md` 变更）
- `report-validation`（`8e963f51..9404c942`：`AGENTS.md`、`docs/TECH_DESIGN.md`、`internal/validator/*` 变更）
- `task-state-recovery`（`fb50011b..9404c942`：`AGENTS.md` 变更）
- `workflow-orchestration`（`fb50011b..9404c942`：`AGENTS.md` 变更）
- `workspace-integrity`（`8e963f51..9404c942`：`AGENTS.md`、`docs/TECH_DESIGN.md` 变更）

> 说明：上述变更来自 `c3574f5`（AGENTS.md 精简）与 `9404c94`（T2.1 落地），规则语义未发生破坏性漂移；建议在本次 M2 设计确认后或 M2 知识回写时复核并统一刷新五份规则 `.meta.json` 中的 `verified_against`。

### 3.3 规则覆盖缺口与跨仓触点

- `ket validate --as-of 2026-12-05` 报告 `rule_coverage: PASS`（0 个未覆盖组合）。
- 单仓项目（`main`），无跨仓共享表触点。

---

## 4. 待确认问题（Questions to Confirm）

当前仓库无 `open` 状态的已有 `Q-ID`（`Q-001` 已答复并回写）。以下 5 项均为本次 M2 基线核查与详细设计暴露的 **`ai_draft`** 缺口，请维护者拍板确认后再锁定到 T2.2–T2.5 实现（如确认需沉淀为长期规则或跨迭代追踪，可按需建 `Q-002`+ 或直接回写）：

### `ai_draft-01`：启用设计阶段且设计评审 0 阻塞时，`fuga run` 默认继续 `dev` 还是强制暂停等待人工确认？
- **触发条件**：任务以 `--template feature --design` 初始化，运行 `fuga run <task-id>` 完成 `design` → `design-review` 且有效报告无 OPEN 阻塞项时。
- **基线证据**：
  - `docs/PRD.md:37, 50, 96` 流程图标注 `D5["按需人工确认 (decision.md; 若实质改方案须复审)"]`，未说明默认是否阻塞暂停；
  - `docs/IMPLEMENTATION.md:186`（T3.3 烟雾测试）写明 `fuga init ... && fuga run ... && fuga status ...` 跑通启用设计评审的功能任务。
- **待确认行为**：
  - **推荐方案 A**：默认 0 阻塞后**自动继续进入 `dev`**（保证 `fuga run` 端到端闭环）；用户如需在编码前审阅设计稿，可在 `init` 时传入可选标志（如 `--pause-after-design`，或在 `decision.md` / `design.md` 修改后经 `fuga resume` 触发复审）。
  - **备选方案 B**：只要启用设计阶段，设计评审 0 阻塞后也一律置 `WAITING_USER`，必须由用户显式 `fuga resume` 才进入 `dev`。

### `ai_draft-02`：`TaskState` 活跃 `design.md` 路径定位与人工编辑入口约定
- **触发条件**：启用设计阶段并发生至少 1 轮设计修订（如 `v2/design.md`），随后代码阶段递增 `st.Version`（如到 `v4/`），此时用户编辑设计稿或执行 `fuga resume` 计算 `cur.DesignMD`。
- **基线证据**：
  - `internal/state/state.go:190-230`：`TaskState` 仅存 `Version`、`Hashes.DesignMD` 和 `Evidence.DesignReview.ReportPath`，无字段记录当前生效 `design.md` 路径；
  - `internal/validator/validator.go:562-569` 同时允许 `design.md` 与 `v<N>/design.md`。
- **待确认行为**：
  - **推荐方案 A**：在 `TaskState` 增加 `active_design_path`（如 `v2/design.md`），每次设计产出/修订更新该字段并在 `status` 展示，人工修改设计直接编辑该单一路径（避免维护顶层副本导致双源漂移）。
  - **备选方案 B**：每次设计产出除归档 `v<N>/design.md` 外，额外同步一份任务根目录 `design.md` 作为人工唯一编辑入口。

### `ai_draft-03`：本机 CLI 版本演进后的准入校验粒度（`codex-cli 0.174.0` / `claude 2.1.336`）
- **触发条件**：`docs/G0_PREFLIGHT_RECORD.md:9-10` 实测版本为 `codex-cli 0.171.0` / `claude 2.1.332`，而当前本机已升级至 `codex-cli 0.174.0` / `claude 2.1.336`，执行 `Provider.Probe` 准入检查时。
- **基线证据**：
  - `docs/TECH_DESIGN.md:57`：“按已验证的 CLI 版本与有效权限配置选择适配器”；
  - 本机实测 `codex --version` 输出 `codex-cli 0.174.0`，`claude --version` 输出 `2.1.336 (Claude Code)`。
- **待确认行为**：
  - **推荐方案 A**：按**最低兼容版本基线**（`codex >= 0.171.0`、`claude >= 2.1.332`）+ 必需权限参数组合 + 可信元数据字段实测解析通过即准入，并在 `state.json` 冻结本次实测版本字符串。
  - **备选方案 B**：严格白名单锁死精确版本号（升级本地 CLI 后须同步改代码白名单才能运行）。

### `ai_draft-04`：`CheckReviewerModel` 与归一化模型身份的比对口径
- **触发条件**：Claude Code 等路由后端元数据返回带路由前缀与窗口后缀的原始模型名（如 `workbuddy/deepseek-v4.1-flash[1m]`），而 `provider.NormalizeModelID` 归一化为 `deepseek-v4.1-flash`；随后校验 `findings.json` / `design-review.json` 中的 `reviewer_model` 字段时。
- **基线证据**：
  - `docs/G0_PREFLIGHT_RECORD.md:10`：实测模型标识为 `workbuddy/deepseek-v4.1-flash[1m]`；
  - `internal/validator/validator.go:121-134`：`CheckReviewerModel` 当前执行精确字符串相等比对（`actual != expected`）。
- **待确认行为**：
  - **推荐方案 A**：Prompt 向 Reviewer 明确注入冻结的 `ActualModel`（归一化名，如 `deepseek-v4.1-flash`），`CheckReviewerModel` 仍保持严格精确比对（同时引擎在调用前允许按 `NormalizeModelID(report.ReviewerModel) == frozen.ActualModel` 或仅接受精确匹配？推荐**仅要求报告填写 Prompt 注入的冻结 `ActualModel` 精确匹配**，与 `validator.go:130` 零改动兼容）。
  - **备选方案 B**：放宽 `CheckReviewerModel` 允许 `report.ReviewerModel` 匹配 `RawModel` 或 `ActualModel` 任一值。

### `ai_draft-05`：内置 `go test` 解析器对非 `-v` / 非 `-json` 命令（如 `go test -race ./...`）的判定策略
- **触发条件**：用户在 `task.md` 的 `## Verification Command` 中填写标准 `go test -race ./...`（不带 `-v` 也不带 `-json`，且未配置 `test_evidence_regex`），验证命令退出码 `0` 时。
- **基线证据**：
  - `docs/TECH_DESIGN.md:200`：“内置解析器累计已实际执行且成功的测试，例如 Go 测试事件中具名用例的通过记录，或 pytest、Jest、Vitest 的非零通过数。单个包零用例不否定其他包的有效用例。全部跳过、零用例、无法识别输出或命令退出非零均判失败”；
  - `AGENTS.md:24` 与 `docs/IMPLEMENTATION.md:46` 自身推荐命令均为 `go test -race ./...`（非 `-v`、非 `-json`），其输出仅含 `ok <pkg> <dur>` 行（无测试文件会印 `[no test files]`，过滤零匹配会印 `[no tests to run]`，全跳过在 Go 1.22+ 仍可能印 `ok <pkg> 0.1s`）。
- **待确认行为**：
  - **推荐方案 A（严格保守）**：内置 `go test` 解析器识别 `go test -json`（`Action=="pass" && Test!=""`）与 `go test -v`（`--- PASS:`）给出精确非零计数；对普通 `go test ./...`（仅见 `ok <pkg> <dur>` 且不含 `[no test files]`/`[no tests to run]`/`testing: warning: no tests to run`），视为 `ExecutedConfirmed = true, ExecutedCount = nil, RuleUsed = "builtin:go-test-pkg"`（兼顾常见 `go test -race ./...` 开箱可用，同时拦截零测试文件与 `-run` 零匹配；若需严格防“包内用例全部 `t.Skip`”，推荐使用 `go test -v` 或 `go test -json`）。
  - **备选方案 B（极严模式）**：普通 `go test ./...` 一律判定“无法确认非零用例”（`ExecutedConfirmed = false`），强制用户显式写成 `go test -v ./...`、`go test -json ./...` 或配置 `test_evidence_regex`。

---

## 5. 参与人、责任人与截止日期（Required Participants, Owners & Due Dates）

| 类别 | 对象 / 事项 | 责任人（Owner） | 截止日期（Due） | 状态 |
| :--- | :--- | :--- | :--- | :--- |
| **参会与拍板人** | M2 技术方案评审（覆盖全部 5 个能力与 `main` 仓库） | `guanz42` | `2026-12-07` | 已于 `2026-12-05` 拍板通过 |
| **基线修复** | 修正 `internal/state/state.go:779` `InvalidateFromStage(StageTest)` 保留有效补丁证据 | `guanz42`（Agent 实施） | `2026-12-08` | 随 T2.4 实施迭代落地 |
| **ai_draft-01 → Q-002** | 设计评审 0 阻塞默认自动进入 `dev`（可选 `--pause-after-design`） | `guanz42` | `2026-12-07` | 已确认（方案 A）并回写 `workflow-orchestration` |
| **ai_draft-02** | `TaskState` 增加 `active_design_path` 单一活跃设计路径 | `guanz42` | `2026-12-07` | 已确认（方案 A）并直接回写 `task-state-recovery` |
| **ai_draft-03 → Q-004** | CLI 版本准入按最低兼容版本基线 + 权限与可信元数据契约 | `guanz42` | `2026-12-07` | 已确认（方案 A）并回写 `provider-governance` |
| **ai_draft-04** | `CheckReviewerModel` 保持精确匹配 Prompt 注入的归一化 `ActualModel` | `guanz42` | `2026-12-07` | 已确认（方案 A）并直接回写 `provider-governance` / `report-validation` |
| **ai_draft-05 → Q-003** | 内置 `go test` 解析器三档分级规则（`-json`/`-v` 计数 + 普通 `ok <pkg>` 保守确认） | `guanz42` | `2026-12-07` | 已确认（方案 A）并回写 `workflow-orchestration` |
| **知识刷新** | 复核 5 份 `STALE_CANDIDATE` 能力规则并刷新 `verified_against` | `guanz42`（Agent 执行） | `2026-12-10` | 已于 `2026-12-05` 全部复核刷新 |
