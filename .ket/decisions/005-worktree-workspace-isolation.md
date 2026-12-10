---
status: active
paths:
  - "internal/gitops/**"
  - "internal/engine/engine.go"
  - "internal/engine/prune.go"
  - "internal/provider/process.go"
  - "docs/PRD.md"
  - "docs/TECH_DESIGN.md"
  - "docs/USER_GUIDE.md"
  - "AGENTS.md"
tags:
  - architecture
  - workspace-integrity
summary: 工作区隔离由无硬链接克隆重构为 detached git worktree + 子进程环境变量禁 push
---

# ADR-005：工作区隔离改用 detached `git worktree` 与子进程禁 `push`

## 背景

初版 Fuga 采用 `git clone --local --no-hardlinks`、`git remote remove origin` 及遍历 `.git/objects` 校验 `Nlink == 1` 来构造任务工作区与补丁验证区。实际运行与审视后发现两项主要问题：

1. **成本与体验开销过大**：在较大仓库下全量无硬链接拷贝耗时高、磁盘占用成倍放大，且补丁验证区 `verify-tmp/` 每次也会重复拷贝对象库。
2. **威胁模型错配**：工程验证阶段（Build/Test/Lint）以当前用户权限在本地执行，安全短板不在共享只读 Git 对象库（`0444` 内容寻址）上；为防对象硬链接篡改放弃 `worktree` 性价比过低。

## 决定

将工作区隔离重构为 **`git worktree add --detach`**，并保留现有 `candidate.patch` + Tree SHA 重建交付闭环：

- **任务工作区与验证区创建**：`gitops.CreateWorktree(origRepo, baseSHA, targetRepo)` 使用 `git -C <origRepo> worktree add --detach <targetRepo> <resolvedBase>` 在 `~/.fuga/runs/<task-id>/repo`（以及 `verify-tmp/`）创建分离头指针 worktree，并校验 `HEAD == resolvedBase` 且 `--git-dir != --git-common-dir`。原仓库的工作区、索引、当前分支与未跟踪文件保持零修改。
- **物理防误推改由环境变量兜底**：因 `worktree` 共享原仓 `remote` 配置，改为在 `provider.RunProcessGroup` 中统一通过 `WithGitPushDisabledEnv` 注入 `GIT_CONFIG_COUNT`/`KEY`/`VALUE`（设置 `push.gpgSign=fuga-push-disabled`），覆盖全部 Agent、只读钩子与工程验证子进程；Git 仅在 `git push` 启动时校验该配置，可无视 remote 名称、已有 `pushurl`、SSH 别名或本地路径阻断任意 `git push` 而不影响 `status`/`diff`/`commit`/`fetch`。同时 `gitops` 内部命令统一附加 `-c core.hooksPath=/dev/null`，避免继承原仓 `.git/hooks/` 干扰工作区创建与 checkpoint 提交。
- **同步清理 worktree 注册记录**：`gitops.RemoveWorktree(origRepo, targetRepo)` 优先执行 `git -C <origRepo> worktree remove --force <targetRepo>`，在原仓缺失或遇历史独立克隆任务时自动回退为 `os.RemoveAll` + 尽力 `git worktree prune`。`Engine.Init` 失败回滚、`VerifyPatch` 退出清理及 `Engine.PruneTask` 删除终态任务前均调用 `RemoveWorktree`。
- **保持不变的红线**：`runs_root` 仍严格拒绝 `/tmp`、`/private/tmp`、`$TMPDIR` 与原仓库内部；`fuga-checkpoint` 快照、双向防篡改、`candidate.patch` 与独立 `verify-tmp/` 的 `git write-tree == checkpoint_tree` 校验保持不变。
