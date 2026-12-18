---
status: active
paths:
  - "cmd/fuga/tasks.go"
  - "internal/config/**"
  - "internal/gitops/**"
  - "internal/serve/**"
verified_at: d424689a7ee3803a641cfd24f1b70cbb07a7019b
tags:
  - workspace-integrity
summary: "runs_root 路径红线、detached worktree 隔离、子进程禁 push、checkpoint、篡改检测与 Tree SHA 补丁重建"
---

# 能力规则 — workspace-integrity

## 适用范围与状态流转

覆盖任务运行目录选址、独立副本建立、候选快照冻结、评审与工程验证前后的一致性核对，以及最终补丁的 Tree SHA 重建验证。

运行目录默认 `~/.fuga/runs/<task-id>/`。初始化时用 `filepath.EvalSymlinks` 解析真实路径后，强制拒绝位于 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库内部的目录。任务工作区与补丁验证区使用 `git worktree add --detach` 创建（共享原仓对象库，不触碰原仓工作区、索引与分支），所有外部子进程由 `provider.RunProcessGroup` 注入 `GIT_CONFIG_*` 环境变量禁止 `git push`，清理任务或初始化失败回滚时同步调用 `gitops.RemoveWorktree` 注销 worktree 记录（见 [ADR-005](../decisions/005-worktree-workspace-isolation.md)）。

## 决策表

| 场景 ID | 触发条件 | 预期行为 / 待确认内容 | 来源 / Q-ID |
| --- | --- | --- | --- |
| `safe-none` | `runs_location=safe_root`, `workspace_change=none` | 工作区与 `checkpoint_sha` 一致、索引无变化、无未跟踪残留时，当前候选有效，可复用已有评审与验证证据。 | `docs/TECH_DESIGN.md` §4.3 |
| `safe-tracked` | `runs_location=safe_root`, `workspace_change=tracked_or_index` | 任一已跟踪文件修改、删除、重命名或索引变化都判定正式候选被篡改，即使路径命中 `ignore_build_globs`；保存 `tamper.diff` 并使本轮失效。 | `docs/TECH_DESIGN.md` §4.3、AC-05/AC-11 |
| `safe-untracked-whitelisted` | `runs_location=safe_root`, `workspace_change=untracked_whitelisted` | 仅 `??` 状态且命中 `ignore_build_globs` 的未跟踪构建产物可豁免；不得借此掩盖已跟踪构建目录的变化。 | `docs/TECH_DESIGN.md` §4.3、AGENTS.md |
| `safe-untracked-other` | `runs_location=safe_root`, `workspace_change=untracked_other` | 未命中白名单的新增未跟踪文件视为候选污染，本轮证据失效；评审篡改自动还原，工程验证篡改保留差异并暂停人工排查。 | `docs/TECH_DESIGN.md` §4.3 |
| `tmp-any-change` | `runs_location=tmp`, `workspace_change=*` | 在创建任务目录或克隆前即拒绝初始化，退出 `2`；不得先写入再清理，避免 Codex `workspace-write` 放行 `/tmp` 造成跨任务污染。 | `docs/TECH_DESIGN.md` §4.1、AGENTS.md |
| `inside-original-repo-any-change` | `runs_location=inside_original_repo`, `workspace_change=*` | 任务目录位于原仓库内部时拒绝初始化，退出 `2`；原仓库工作区、索引、当前分支与未跟踪文件必须在整个任务生命周期内保持零修改。 | `docs/TECH_DESIGN.md` §4.1、AC-01/AC-14 |

## 边界与异常

- **路径判定先于写入：** 路径红线在初始化阶段完成，比较真实路径而非字符串前缀；符号链接逃逸按不安全处理。
- **checkpoint 冻结：** Dev/Fix 完成后 `git add -A` 并创建本地 checkpoint commit，记录 `checkpoint_sha` 与 `checkpoint_tree`；评审、测试与交付必须引用同一快照。
- **补丁完整重建：** 在 `verify-tmp/` 检出干净基线，执行 `git apply --index candidate.patch`，仅当 `git write-tree == checkpoint_tree` 才通过；新增、删除、二进制与 `chmod +x` 均需覆盖。
- **远程配置凭据隔离（v0.2）：** 飞书 AppID/AppSecret、白名单与远程监听安全配置仅从全局 `~/.fuga/` 或环境变量加载，严禁项目级 `<repo>/.fuga.json` 覆盖；因 Go `encoding/json` 大小写不敏感匹配结构体字段，拦截项目级 `remote` 须做大小写不敏感顶层键检查并解码进结构上不含 `Remote` 字段的视图。`fuga serve` 枚举与详情读取任务目录时须统一校验 `safeTaskIDRe`、拒绝软链接目录与 `st.TaskID != dirName` 篡改（见 [Q-008](../questions/Q-008.md) 与 `docs/TECH_DESIGN.md` §2.2、§7.1、§9）。
- **失败保留证据：** 补丁重建或一致性检查失败时保留日志与差异，不得删除后重试掩盖失败。
- **只读交付预检与默认验证探测：** `gitops.InspectDeliveryTarget` 在本地合入前对原仓当前分支、游离 HEAD、未提交改动及 `git apply --check --index` 进行零副作用只读预检，供工作台提前推荐「合入当前分支」或「新建本地分支」；`gitops.DetectDefaultTestCmd` 从目标提交只读识别 `go.mod`/`Cargo.toml`/`package.json`/`pyproject.toml` 默认测试命令。
- **只读钩子：** 在隔离副本中执行并检查前后快照。丢弃造成工作区变更的钩子输出。原本干净时可恢复快照，原有人工编辑须保留并暂停待核对。

## 跨能力约束

- 为 `workflow-orchestration` 提供可验证的候选快照与交付补丁。
- 为 `task-state-recovery` 提供脏工作区与快照一致性输入。
- 依赖 `provider-governance` 保证评审/验证调用不修改候选工作区。

## 来源与未知项

- **权威来源（`written`）：** [docs/TECH_DESIGN.md](../../docs/TECH_DESIGN.md)、[docs/PRD.md](../../docs/PRD.md)、[AGENTS.md](../../AGENTS.md)、[ADR-005](../decisions/005-worktree-workspace-isolation.md)、[Q-008](../questions/Q-008.md)。

原规则维护者 guanz42。v2 核对日期 2026-12-05。
