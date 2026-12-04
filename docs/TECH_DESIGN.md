# 技术方案 v1.1｜Fuga（赋格）多 Agent 研发协作 CLI（Go 栈）

**项目名称**：Fuga（赋格）｜**代码仓库**：`fuga`（备选 `fuga-dev`）｜**CLI 命令**：`fuga`  
**对应需求基线**：`PRD v1.3｜个人多 Agent 研发协作工具（最终实施版）.md`  
**运行环境（G0 实测）**：macOS 26.6.2 · Git 2.50.1 · Go 1.22+ · `codex-cli 0.171.0` · `claude 2.1.332`  
**规划建设周期**：5–8 人日（首版交付单二进制 CLI，零数据库、零常驻服务、零通用编排引擎，核心引擎天然预留未来手机远程控制扩展位）

## 1. 技术选型与演进架构

| 维度 | 选型 | 理由 |
| :--- | :--- | :--- |
| **语言与运行时** | **Go 1.22+（标准库为主，单二进制零运行时依赖）** | 编译出单个 `fuga` 二进制直接放入 `PATH`，彻底消除 Python/Node 运行时漂移；强类型 `struct` 管好 `state.json`/`findings.json`；后续加 `fuga serve`（手机 Web/PWA）或 IM Bot 遥控时后台常驻仅占 15–30MB 内存。 |
| **状态与事件流** | **本地文件（Markdown + JSON + `events.jsonl`）** | 单任务目录 `~/.fuga/runs/<task-id>/`，原子写入（写 `.tmp` → `Sync` → `os.Rename`）；追加式 `events.jsonl` 让今日 CLI 打印与未来手机端 SSE/Bot 推送共用同一数据源。 |
| **引擎与交互解耦** | **`internal/engine` 纯 Go 控制接口** | 所有操作（`Init/Run/Resume/Ignore/Status/Export/Stop`）收发 struct，**绝不在核心层读终端 `stdin`**；今日 `cmd/fuga` 调它，未来远程 Web/IM Bot 直接复用同一套方法，核心代码零重写。 |
| **工作区隔离** | **`git clone --local --no-hardlinks` + 移除 remote + 后端原生沙箱** | 严格存放在 `~/.fuga/runs/`（**严禁 `/tmp` 或 `$TMPDIR`**），避免 Codex `workspace-write` 放行 `/tmp` 导致的跨任务污染。 |
| **进程组控制** | **`exec.CommandContext` + `SysProcAttr{Setpgid: true}`** | `state.json` 记录 `active_pgid`，超时或中断通过 `syscall.Kill(-pgid, SIGTERM/SIGKILL)` 清理整个子进程树，彻底解决孤儿进程写文件风险。 |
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

**异构硬核对**：每次进入评审阶段前比对 Dev 与 Reviewer 实际模型名；一致或任一为空直接返回错误并阻断（AC-02）。

### 3.2 进程组生命周期与安全停止（AC-09）

```go
func RunProcessGroup(ctx context.Context, name string, args []string, dir, stdinText string, onStart func(pid, pgid int)) (stdout, stderr string, exitCode int, err error) {
    cmd := exec.Command(name, args...)
    cmd.Dir = dir
    cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
    if stdinText != "" {
        cmd.Stdin = strings.NewReader(stdinText)
    }
    var outBuf, errBuf bytes.Buffer
    cmd.Stdout = &outBuf
    cmd.Stderr = &errBuf

    if err := cmd.Start(); err != nil {
        return "", "", -1, err
    }
    pgid := cmd.Process.Pid
    if onStart != nil {
        onStart(cmd.Process.Pid, pgid)
    }

    done := make(chan error, 1)
    go func() { done <- cmd.Wait() }()

    select {
    case err = <-done:
        return outBuf.String(), errBuf.String(), exitCodeOf(err), err
    case <-ctx.Done():
        _ = TerminateProcessGroup(pgid, 3*time.Second)
        <-done
        return outBuf.String(), errBuf.String(), -1, ctx.Err()
    }
}
```

`TerminateProcessGroup(pgid, 3s)` 先发送 `syscall.Kill(-pgid, syscall.SIGTERM)`，轮询 `syscall.Kill(-pgid, 0)` 至多 3 秒，仍存活则发送 `SIGKILL`。执行 `fuga resume` 前检查 `state.ActivePGID`：若非 0 且进程组仍存活，立即拦截拒绝恢复。

## 4. 工作区隔离、快照与完整补丁验证（`internal/gitops`）

### 4.1 独立副本初始化（AC-01 / AC-14）
```bash
git clone --local --no-hardlinks "<orig_repo>" "~/.fuga/runs/<task-id>/repo"
git -C "<repo>" checkout "<base_sha>"
git -C "<repo>" remote remove origin
```
初始化后通过 Go `os.Stat` + `syscall.Stat_t.Nlink` 抽检 `.git/objects` 确认全部对象硬链接数为 `1`，并校验 `git remote -v` 输出为空。

### 4.2 本地 Checkpoint Commit 与 Tree SHA 补丁校验（R-01 / AC-13）
1. 每次 Dev / Fix 完成后在隔离副本中 `git add -A`，有变更则 `git commit -m "fuga-checkpoint: v<N>"`，记录 `checkpoint_sha = git rev-parse HEAD` 与 `checkpoint_tree = git rev-parse HEAD^{tree}`。
2. 导出 `git diff --binary <base_sha>..<checkpoint_sha>` 至 `candidate.patch`。
3. 在 `<task_dir>/verify-tmp/` 克隆并检出干净 `<base_sha>` → `git apply --index candidate.patch` → 比较 `git write-tree` 与 `checkpoint_tree`；仅两者完全一致才通过，随后删除 `verify-tmp/`。

### 4.3 双向防篡改与验证前后内容一致性（R-02 / AC-05 / AC-11）
- **设计评审防篡改**：评审前备份 `design.md` 并计算 SHA-256，评审后哈希变化则判本轮设计评审失效并自动还原备份。
- **代码评审 & 工程验证前后一致性**：执行前后分别检查 `HEAD == checkpoint_sha` 且过滤 `ignore_build_globs` 后的 `git status --porcelain --untracked-files=all` 为空；若正式源码或索引被意外修改，保存 `v<N>/tamper.diff` 并判本轮失效（Reviewer 篡改时自动 `git reset --hard <checkpoint_sha> && git clean -fd` 还原，工程验证篡改时暂停提示排查）。

## 5. 状态数据模型、事件流与核心算法（`internal/state`）

### 5.1 `state.json` 与 `events.jsonl`
`state.json` 关键字段与 PRD v1.3 完全一致，包含 `task_status`（`RUNNING/WAITING_USER/COMPLETED/FAILED`）、`quality_status`（`PENDING/PASSED/ACCEPTED_WITH_RISKS/FAILED`）、`ignored_findings`、`candidate_available`、`active_pid/active_pgid`、`design_revision_count`、`code_revision_count`、`hashes`、`models` 与 `stage_history`。

每次阶段开始、完成、暂停或出错，向 `events.jsonl` 追加一行标准事件（为未来手机远程 SSE / IM Bot 推送铺路）：
```json
{"ts":"2026-12-03T21:50:12+08:00","task_id":"T-01","version":1,"stage":"review","event":"stage_blocked","summary":"发现 2 条 HIGH 问题，已达修订上限等待人工确认","quality_status":"PENDING"}
```

### 5.2 有界修订循环（精确 `< 2` 边界）
```go
const MaxRevisions = 2

if openBlocking > 0 {
    if st.CodeRevisionCount < MaxRevisions {
        st.CodeRevisionCount++
        st.CurrentVersion++
        // 进入定向修订 -> 新 checkpoint -> 重新进入 review
    } else {
        st.TaskStatus = TaskWaitingUser
        return StageBlocked, nil // 绝不跑第 3 轮
    }
}
```

### 5.3 多变更安全恢复纯函数（AC-09 / AC-10）
```go
var StageOrder = []string{"design", "design-review", "dev", "review", "test"}

func ComputeEarliestRequiredStage(st TaskState, cur Hashes, repoDirty bool) string {
    var candidates []string
    if cur.TaskMD != st.Hashes.TaskMD || cur.DecisionMD != st.Hashes.DecisionMD {
        if st.EnableDesignStage {
            candidates = append(candidates, "design")
        } else {
            candidates = append(candidates, "dev")
        }
    }
    if st.EnableDesignStage && cur.DesignMD != st.Hashes.DesignMD {
        candidates = append(candidates, "design-review")
    }
    if repoDirty {
        candidates = append(candidates, "review")
    }
    if cur.TestCmd != st.Hashes.TestCmd {
        candidates = append(candidates, "test")
    }
    if len(candidates) == 0 {
        return st.CurrentStage
    }
    earliest := candidates[0]
    for _, c := range candidates[1:] {
        if stageIndex(c) < stageIndex(earliest) {
            earliest = c
        }
    }
    return earliest
}
```

### 5.4 质量状态判定纯函数（R-06 / AC-12）
```go
func ComputeQualityStatus(testsRan, testsPassed, patchVerified bool, openBlocking, ignoredBlocking int) string {
    if !testsRan {
        return "PENDING"
    }
    if !testsPassed || !patchVerified || openBlocking > 0 {
        return "FAILED"
    }
    if ignoredBlocking > 0 {
        return "ACCEPTED_WITH_RISKS"
    }
    return "PASSED"
}
```

## 6. CLI 命令面设计

| 命令 | 用途 |
| :--- | :--- |
| `fuga init <repo> --base <sha> --template <bug\|feature> [--design] --goal "..."` | 在 `~/.fuga/runs/<task-id>/` 初始化独立副本、`task.md`、`state.json`、`events.jsonl` |
| `fuga run <task-id>` | 按模板顺序运行全部阶段，直至 `COMPLETED` 或 `WAITING_USER` |
| `fuga resume <task-id> [--from <stage>]` | 确认原进程组退出 → 多变更哈希校验最早阶段 → 继续运行 |
| `fuga ignore <task-id> <F-ID> --reason "..."` | 将指定阻塞 Finding 标为 `IGNORED` 并记录原因（不篡改原始证据） |
| `fuga status <task-id>` | 打印 `task_status`、`quality_status`、修订轮次、最新 Finding 与耗时/费用 |
| `fuga export <task-id> [--force]` | 刷新 `delivery.md` 与 `candidate.patch`（`--force` 允许导出失败候选，状态保持 `FAILED`） |

## 7. 实施拆解（5–8 人日）

| 里程碑 | 预计人日 | 交付内容 | 对应验收 |
| :--- | :--- | :--- | :--- |
| **M1：骨架、隔离与补丁校验** | 2–2.5 | `go.mod`、`cmd/fuga`、`config`、`state`、`gitops`（`--no-hardlinks`、local checkpoint、Tree SHA 补丁重建、前后篡改检测） | AC-01、AC-13、AC-14 |
| **M2：双后端与双评审闭环** | 2–3 | `provider`（`Setpgid` + Codex `-o`/Claude JSON）、`validator`、`prompt`、`engine`（设计/代码双评审 `<2` 轮 + 多变更安全恢复 + `events.jsonl`） | AC-02～AC-11 |
| **M3：报告导出与全量 AC 回归** | 1–2.5 | `ignore`/`export`/`report`、`FakeProvider` 全量 15 条 AC 自动化测试与真实双 CLI 烟雾测试 | AC-12、AC-15 |
