# Fuga（赋格）用户使用手册

**适用版本**：v0.3.0

Fuga 是一款面向个人软件工程师的本地轻量多 Agent 研发协作工具。它在独立隔离的 Git 副本中自动编排“设计/设计评审 → 代码实现 → 异构独立代码评审 → 同快照工程验证 → 完整补丁交付”，并提供本地/局域网 Web 控制台与飞书 Bot 双向通知及交互卡片遥控。

你始终保留完整的架构决策权与代码合入权——Fuga **绝不修改你的原仓库，也绝不自动 `merge` 或 `push`**。

---

## 目录

- [1. 环境要求与安装](#1-环境要求与安装)
- [2. 5 分钟快速上手](#2-5-分钟快速上手)
- [3. 配置文件与环境变量](#3-配置文件与环境变量)
- [4. CLI 命令参考](#4-cli-命令参考)
- [5. 人工介入、状态解读与安全恢复](#5-人工介入状态解读与安全恢复)
- [6. 远程控制：Web 控制台与飞书 Bot](#6-远程控制web-控制台与飞书-bot)
- [7. 任务产物与本地合入](#7-任务产物与本地合入)
- [8. 常见问题排查（FAQ）](#8-常见问题排查faq)

---

## 1. 环境要求与安装

### 环境要求

| 组件 | 最低要求 | 说明 |
| :--- | :--- | :--- |
| **操作系统** | macOS | 当前版本面向 macOS 单机环境 |
| **Git** | 2.50+ | 用于 detached worktree 隔离、快照与补丁重建校验 |
| **Go** | 1.22+ | 仅从源码编译时需要，编译产物为单二进制 |
| **开发 Agent** | `codex` CLI `>= 0.171.0` | 默认使用 `-s workspace-write` 执行设计与编码 |
| **评审 Agent** | `claude` CLI `>= 2.1.332`（或异构模型 `codex`） | 默认使用 `--disallowedTools "Edit,Write,Bash"` 只读盲审 |

> **异构要求**：Fuga 会在任务启动前自动对开发与评审后端做只读预检，**双方实际运行的底层模型必须不同**，否则将拒绝启动。

### 编译与安装

```bash
git clone <your-fuga-repo-url> fuga
cd fuga
go build -o ~/.local/bin/fuga ./cmd/fuga

# 验证安装
fuga --version
fuga --help
```

确保 `~/.local/bin` 已加入你的 `PATH`。

---

## 2. 5 分钟快速上手

### 场景 A：修复一个 Bug（不含前置设计）

```bash
# 1. 初始化任务（在原仓库外部建立隔离副本，原仓完全不动）
fuga init /path/to/your-repo \
  --base HEAD \
  --template bug \
  --goal "修复分页查询在 page_size=0 时触发除零异常" \
  --accept "page_size<=0 返回明确参数错误，不 panic" \
  --accept "补充单元测试覆盖边界值" \
  --test-cmd "go test -v ./..."
```

执行后会输出任务 ID 和目录，例如：

```text
task_id = task-8c0406ff3528
task_dir = /Users/<you>/.fuga/runs/task-8c0406ff3528
```

```bash
# 2. 运行闭环（开发 → 快照 → 异构盲审 → 有界修复 → 同快照测试 → 补丁校验）
fuga run task-8c0406ff3528

# 3. 查看状态、评审结果、耗时与用量
fuga status task-8c0406ff3528
```

若 `task_status = COMPLETED` 且 `quality_status = PASSED`，即可审阅交付报告并将补丁应用到原仓库：

```bash
# 查看交付报告
cat ~/.fuga/runs/task-8c0406ff3528/delivery.md

# 在原仓库先预检再应用补丁
cd /path/to/your-repo
git apply --check ~/.fuga/runs/task-8c0406ff3528/candidate.patch
git apply ~/.fuga/runs/task-8c0406ff3528/candidate.patch
```

### 场景 B：复杂功能开发（启用前置设计与设计评审）

对涉及架构或接口变动的任务，建议加上 `--design`；如果希望设计评审通过后先停下来由你人工确认再写代码，额外加上 `--pause-after-design`：

```bash
fuga init /path/to/your-repo \
  --base main \
  --template feature \
  --design \
  --pause-after-design \
  --goal "为导出接口增加异步任务与进度查询能力" \
  --non-goal "不改动现有同步导出路由的兼容性" \
  --accept "异步任务状态持久化，重启后可查" \
  --test-cmd "go test -v ./..."

fuga run <task-id>
```

当任务在设计评审通过后暂停时，审阅 `~/.fuga/runs/<task-id>/v1/design.md`。若满意直接继续：

```bash
fuga resume <task-id>
```

若你有补充架构决策或约束，可编辑 `~/.fuga/runs/<task-id>/decision.md` 后再运行 `fuga resume <task-id>`，Fuga 会自动检测变更并从正确阶段重新校验。

---

## 3. 配置文件与环境变量

常规配置按内置默认值、全局 `~/.fuga/config.json`、项目 `<repo>/.fuga.json` 和环境变量的顺序合并。各阶段的 Agent 和模型优先读取 `~/.fuga/agents.json`。

### 3.1 全局配置 `~/.fuga/config.json`

首次使用可按需创建 `~/.fuga/config.json`（仅填需要覆盖的字段即可）：

```json
{
  "runs_root": "~/.fuga/runs",
  "max_revisions": 2,
  "max_agent_calls": 16,
  "stage_timeout_sec": 600,
  "ignore_build_globs": [
    "*.pyc",
    "__pycache__/*",
    ".pytest_cache/*",
    "node_modules/*",
    "dist/*",
    "build/*"
  ],
  "default_test_cmd": "",
  "test_evidence_regex": "",
  "remote": {
    "listen_addr": "127.0.0.1:7788",
    "poll_interval_ms": 1000,
    "allowed_repos": {},
    "feishu": {
      "enabled": false,
      "discussion": {
        "enabled": true,
        "max_calls": 16,
        "timeout_sec": 120,
        "retention_days": 7,
        "context_paths": {}
      },
      "app_id": "",
      "app_secret": "",
      "notify_chat_id": "",
      "allowed_open_ids": [],
      "allowed_chat_ids": [],
      "console_base_url": ""
    }
  }
}
```

### 3.2 字段说明

| 字段 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `runs_root` | `~/.fuga/runs` | 任务运行根目录。**禁止**设为 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库目录内部 |
| `max_revisions` | `2` | 设计与代码各自允许的最大自动修订轮数，仅支持 `0`、`1`、`2` |
| `max_agent_calls` | `16` | 单任务总 Agent 调用预算（含模型探测、开发、评审与重试）；Git 和测试命令不占预算 |
| `stage_timeout_sec` | `600` | 单次子进程调用超时秒数 |
| `ignore_build_globs` | 见上 | 验证阶段允许忽略的**未跟踪（`??`）**构建产物模式；**已跟踪文件或暂存区改动永不豁免** |
| `default_test_cmd` | `""` | 默认验证命令（未在 `fuga init --test-cmd` 指定时生效） |
| `test_evidence_regex` | `""` | 自定义验证命令时用于证明“至少执行了有效用例”的正则表达式 |
| `dev_provider` | `codex` | 开发/设计后端配置（支持 `codex` / `agy` / `pi` / `dsh`）；`model` 留空时自动探测并冻结实际模型；自定义 `command` 仅全局允许 |
| `review_provider` | `claude` | 只读评审后端配置（支持 `claude` / `codex` / `agy` / `pi` / `dsh`）；各后端均强制只读权限；自定义 `command` 仅全局允许 |
| `hooks` | `{}` | 只读命令钩子配置（`pre_context` / `pre_code_review`），详见 §3.3 |
| `remote` | 见上 | `fuga serve` 与飞书配置（含 `remote.allowed_repos` 可信仓库别名白名单），**仅允许在全局 `~/.fuga/config.json` 中配置** |
| `remote.feishu.discussion` | 见上 | 飞书通道启用时默认开启讨论。设 `enabled: false` 恢复直接建单。预算、超时、保留期限和资料白名单均在全局配置 |

#### 独立配置各阶段的 Agent 和模型

首次执行 `fuga agents init`，从全局配置和默认值生成 `~/.fuga/agents.json`。文件权限为 `0600`，已有文件不会被覆盖。命令不会导出飞书凭据、可执行命令或项目配置，也不会改写旧配置。可以设置 `FUGA_AGENTS_FILE` 为其他绝对路径，初始化和运行时需使用相同路径。显式指定的文件缺失时，运行会报错。

```json
{
  "discussion":    {"cli": "codex", "model": "gpt-6.3-astra", "effort": "high"},
  "design":        {"cli": "codex", "model": "", "sandbox": "workspace-write"},
  "design-review": {"cli": "claude", "model": "", "disallowed_tools": "Edit,Write,Bash"},
  "design-qa":     {"cli": "codex", "model": "gpt-6.3-astra", "effort": "medium"},
  "dev":           {"cli": "codex", "model": "", "sandbox": "workspace-write"},
  "review":        {"cli": "claude", "model": "", "disallowed_tools": "Edit,Write,Bash"}
}
```

| 键 | 用途 | 可选 CLI |
| --- | --- | --- |
| `discussion` | 需求澄清、整理草稿 | codex、claude、pi |
| `design` | 技术设计和修订 | codex、agy、pi、dsh |
| `design-review` | 只读设计评审和复审 | claude、codex、agy、pi、dsh |
| `design-qa` | 暂停确认设计时的单聊问答 | codex、claude、pi |
| `dev` | 代码实现和修复 | codex、agy、pi、dsh |
| `review` | 只读代码评审和复审 | claude、codex、agy、pi、dsh |

- 文件中每个阶段独立生效，必须填写 `cli`。配置的阶段整项优先于旧角色配置和 `stage_efforts`，请一并填写所需的上游、权限和推理档位。自定义 `command` 只允许写在全局 `config.json` 的对应角色下，且只在 CLI 一致时沿用。
- 没有文件或省略某个阶段时，按旧配置回退。设计和开发使用 `dev_provider`，两类评审使用 `review_provider`，讨论使用 `remote.feishu.discussion.provider`，未单设的设计问答跟随讨论。项目配置无法指定独立文件。修改后重启 `fuga serve`。
- 正式阶段的 `model` 留空时探测 CLI 默认模型。设计与设计评审、开发与代码评审分别要求实际模型不同。相同角色在探测条件一致时共享一次探测，额外探测计入调用预算。未启用设计的任务不探测设计模型。恢复已有任务若变更模型、CLI 或已记录的上游，需显式执行 `fuga resume <task-id> --rebind-models`。
- 工程验证使用任务验证命令，交付使用本地 Git。两者无需配置 Agent。

### 3.3 项目级 `<repo>/.fuga.json`

你可以在具体项目根目录放置 `.fuga.json` 覆盖项目专属设置（如 `default_test_cmd`、`test_evidence_regex`、`ignore_build_globs`、`max_revisions`、`dev_provider` / `review_provider`）：

```json
{
  "default_test_cmd": "pytest -q",
  "ignore_build_globs": [".pytest_cache/*", "*.pyc", "__pycache__/*"]
}
```

> **安全限制**：项目级 `.fuga.json` **严禁包含 `remote` 字段以及 `dev_provider.command` / `review_provider.command`**（否则报错拒绝加载），防止第三方仓库篡改你的飞书凭据、白名单或劫持本机可执行命令（Q-008 / ADR-004）。此外，若项目设置了自定义 `runs_root`，请在该项目目录下执行 `run` / `resume` / `status` 等任务命令。

#### 只读命令钩子

在全局或项目配置中添加 `hooks`。项目中声明的列表会整体覆盖全局同名列表，`[]` 可关闭继承的钩子。

```json
{
  "hooks": {
    "pre_context": [{"name": "repo-layout", "cmd": "git ls-files"}],
    "pre_code_review": [{"name": "patch-check", "cmd": "git diff --check \"$FUGA_BASE_SHA\" \"$FUGA_CHECKPOINT_SHA\"", "on_error": "warn"}]
  }
}
```

- `pre_context` 在首次设计前运行。禁用设计阶段时，在首次开发前运行。渲染结果保存在 `v<N>/hooks/pre_context/rendered.txt`，供设计、设计评审、开发及定向修复复用。修改任务目标或人工决策后，从首个阶段恢复时会重新采集。
- `pre_code_review` 在每次新代码评审前运行，结果绑定本次 checkpoint。`delivery.md` 的 `External checks` 记录前置上下文钩子和当前 checkpoint 的评审前钩子。
- 每条命令默认限时 30 秒（可设为 1–120 秒），注入 Prompt 的输出默认限 16 KiB（可设为 256–65536 字节）。完整 stdout、stderr 保存在 `v<N>/hooks/`。`on_error` 默认 `warn`，设为 `fail` 会在检查失败时暂停任务。
- 钩子在隔离副本 `repo/` 中由 `/bin/sh` 以当前用户权限运行，继承环境变量，并额外获得 `FUGA_TASK_ID`、`FUGA_STAGE`、`FUGA_BASE_SHA`、`FUGA_CHECKPOINT_SHA` 和 `FUGA_REPO_DIR`。仅对受信任的配置启用钩子。工作区检查通过 Git 检测变更，进程权限由当前用户决定。

#### 与 KET v3 联动

Fuga 的[项目知识库](../.ket/)（导航见 [AGENTS.md](../AGENTS.md#1-ket-工作流入口与知识导航)）和根目录 [.fuga.json](../.fuga.json) 使用 KET v3。确保 `PATH` 能找到 KET v3（CLI `0.3.0`），并使用包含 v3 知识文档的 Git 提交作为 `--base`，供隔离副本读取。其他 KET v3 仓库也可以复用这份钩子配置。

```bash
fuga init . --base HEAD --template feature --design \
  --goal-file /path/to/goal.md --decision-file /path/to/decision.md \
  --env 'FUGA_TARGET_FILES=internal/engine/hooks.go,internal/state/state.go'
fuga run <task-id>
```

`pre_context` 按 `FUGA_TARGET_FILES` 读取规则，省略时用 `**` 匹配[全局约束](../.ket/rules/global-conventions.md)。`pre_code_review` 按基础提交到当前 checkpoint 的变更范围运行 `ket context` 和 `ket check`。模板对 KET 错误采用 `warn`，记录诊断后继续流程。

### 3.4 环境变量

推荐通过环境变量注入敏感凭据，避免明文落盘：

| 环境变量 | 用途 |
| :--- | :--- |
| `FUGA_SERVE_TOKEN` | `fuga serve` 非回环监听时的访问令牌（优先级高于 `--token-file`，须 ≥ 16 字节） |
| `FUGA_FEISHU_APP_ID` | 覆盖 `remote.feishu.app_id` |
| `FUGA_FEISHU_APP_SECRET` | 覆盖 `remote.feishu.app_secret` |
| `FUGA_FEISHU_NOTIFY_CHAT_ID` | 覆盖 `remote.feishu.notify_chat_id` |

### 3.5 工程验证命令与非零用例确认

Fuga 不仅检查测试退出码为 `0`，还要求确认**确实执行了至少 1 条用例**（避免空跑或误配测试过滤条件导致假通过）：

- **开箱即用的内置解析器**：`go test`（推荐 `-v` 或 `-json`）、`pytest`、`jest`、`vitest`。
- **自定义测试框架**（如 `cargo test`、`mvn test`、自定义脚本）：在配置中设置 `test_evidence_regex` 匹配正向通过输出（例如 `test result: ok\. [1-9][0-9]* passed`）。

---

## 4. CLI 命令参考

### 命令一览

```bash
# 初始化任务
fuga init <repo> --base <sha> --template <bug|feature> (--goal <text> | --goal-file <path>) \
  [--design] [--pause-after-design] \
  [--decision-file <path>] [--env KEY=VAL ...] \
  [--test-cmd <cmd>] \
  [--accept <text> ...] \
  [--non-goal <text> ...]

# 运行任务直至 COMPLETED 或 WAITING_USER
fuga run <task-id>

# 恢复已暂停/中断的任务（可选指定起始阶段）
fuga resume <task-id> [--from <design|design-review|dev|review|test>]

# 忽略指定阻塞 Finding（保留原始证据与原因）
fuga ignore <task-id> <finding-id> --reason <text> [--report <attempt-id>]

# 只读查看任务状态、活跃评审报告与用量
fuga status <task-id> [--raw]

# 按更新时间从新到旧列出任务
fuga list [--raw] [--runs-root <path>] [--status <RUNNING|WAITING_USER|COMPLETED|FAILED>]

# 预览或清理超过保留期的终态任务
fuga prune [--runs-root <path>] [--older-than 14d] [--status COMPLETED,FAILED] [--dry-run]

# 刷新并导出 delivery.md 与经 Tree SHA 校验的 candidate.patch
fuga export <task-id> [--force]

# 启动本地/局域网 Web 控制台与飞书 Bot 长连接服务
fuga serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--no-feishu]

# 查看版本号
fuga version
```

默认 `list` 使用中文列名，`list` 和 `status` 的枚举显示为 `中文标签（RAW_VALUE）`。例如 `task_status = 等待人工处理（WAITING_USER）`。依赖旧表头或裸值的脚本应使用：

```bash
fuga list --raw --status WAITING_USER
fuga status "$task_id" --raw | awk -F ' = ' '$1 == "task_status" { print $2 }'
```

`init`、`run`、`resume`、`ignore`、`export` 和 `version` 的固定 stdout 结果行沿用原格式。运行进度和错误提示使用简体中文。


> 所有子命令均支持 `fuga <command> --help` 查看参数默认值。

`--goal` 与 `--goal-file` 二选一。`--goal-file` 的正文写入 `task.md` 的 Goal 区块。`--decision-file` 在初始化时复制为 `decision.md`，并登记初始哈希。

`--env KEY=VAL` 可重复使用，同名键取最后一次设置。值保存在任务的 `state.json` 中，后续从 CLI 或远程恢复时仍会传给钩子。请仅传路径等非敏感参数。键名须匹配 `^[A-Z][A-Z0-9_]{0,63}$`。保留键包括 `PATH`、`HOME`、`FUGA_SERVE_*`、`FUGA_FEISHU_*` 和上文列出的引擎内置变量。

`list` 输出任务 ID、任务状态、质量状态、当前阶段、更新时间和原仓库。`list` 与 `prune` 都支持在任意目录用 `--runs-root <path>` 指定任务根目录。省略该参数时使用当前目录的项目配置或全局默认值。启用飞书讨论后，默认 `list`、`status` 和 Web 控制台可查看需求讨论阶段及进度。显式指定 `list --runs-root` 只枚举该执行目录。讨论正文仅在原单聊查看，`prune` 仍只清理已终止的执行任务。

`prune` 按 `updated_at` 计算保留期，默认选择超过 14 天的 `COMPLETED` 和 `FAILED` 任务。清理前会持有任务锁并重新核对状态，只清理进程状态为 `IDLE` 的任务。成功清理会删除整个任务目录，包括隔离副本、日志和交付产物。`--dry-run` 显示候选目录和普通文件的逻辑字节数。

本地合并提交成功并记录交付后，Fuga 自动删除任务目录下的 `repo/` 并注销 Git worktree。任务状态、事件、补丁、报告和日志仍可查阅，`fuga export` 可继续返回已校验的补丁与交付报告。合并失败或仅创建新本地分支时保留工作区。

### 统一退出码

| 退出码 | 含义 |
| :---: | :--- |
| `0` | 正常完成（或质量已通过 `PASSED` / `ACCEPTED_WITH_RISKS`） |
| `1` | 质量未通过、任务暂停等待人工介入（`WAITING_USER`）、工程验证或校验失败 |
| `2` | 参数/配置错误、非回环缺 Token、并发锁冲突或安全拦截（原进程未退、模型非异构、越级 `resume`） |

---

## 5. 人工介入、状态解读与安全恢复

### 5.1 区分 `task_status` 与 `quality_status`

Fuga 将**任务生命周期**与**候选代码质量结论**严格分离：

- **`task_status`**（生命周期）：
  - `RUNNING`：正在执行
  - `WAITING_USER`：已暂停，等待人工介入
  - `COMPLETED`：流程已跑完
  - `FAILED`：发生不可自动继续的错误
- **`quality_status`**（质量结论）：
  - `PASSED`：当前快照的所有必要评审（0 阻塞且无忽略项）、工程验证（>0 用例）与 Tree SHA 补丁校验全部通过
  - `ACCEPTED_WITH_RISKS`：所有必要证据与工程验证、补丁校验通过，但其中存在人工 `ignore` 的阻塞 Finding（**不会伪装成 `PASSED`**）
  - `PENDING`：进行中，或当前快照缺少最新评审/测试/补丁证据
  - `FAILED`：存在未解决阻塞项、工程验证失败/零用例，或补丁重建校验失败

### 5.2 遇到 `WAITING_USER` 怎么办？

常见暂停原因与处理方式：

1. **评审阻塞且达到修订上限（`max_revisions`）或预算耗尽**
   - 运行 `fuga status <task-id>` 查看当前阻塞的 `finding_id` 与报告 `attempt_id`，并阅读对应 `v<N>/findings.json` 或 `v<N>/design-review.json`。
   - **选择 A（认为该条可接受/误报）**：显式忽略该阻塞项，然后恢复任务：
     ```bash
     fuga ignore <task-id> F-001 --reason "此处上游已做参数校验，风险可控"
     # 若历史轮次存在同号 Finding，按提示附带 --report <attempt-id>
     fuga resume <task-id>
     ```
   - **选择 B（自己手动修复）**：直接修改 `~/.fuga/runs/<task-id>/repo` 中的代码（或编辑 `design.md` / `decision.md`），然后运行 `fuga resume <task-id>`。Fuga 会自动打新的 checkpoint 并进入独立评审与验证。
   - **选择 C（直接带走当前快照）**：使用 `fuga export <task-id> --force` 导出已通过 Tree SHA 校验的 `candidate.patch`（注意：`--force` 会保留原始 `task_status` 和 `quality_status = FAILED`，不会篡改质量记录，退出码为 `1`）。
2. **启用了 `--pause-after-design`**
   - 审阅 `v<N>/design.md` 与 `v<N>/design-review.json`，直接运行 `fuga resume <task-id>` 进入编码；如需补充设计约束，写入 `decision.md` 后再恢复。
3. **测试命令配置有误**
   - 仅修改 `~/.fuga/runs/<task-id>/task.md` 中 `## Verification Command` 代码块，再运行 `fuga resume <task-id>`——Fuga 仅重跑 `test` 阶段，不会浪费额度重跑开发与代码评审。

### 5.3 安全恢复规则（改了什么，从哪重跑）

执行 `fuga resume` 时，Fuga 会对比输入哈希并自动计算**允许的最早恢复阶段**（绝不跳过未完成或已失效的前置阶段）：

| 你修改的内容 | 最早重跑阶段 |
| :--- | :--- |
| `task.md` 目标/验收正文 或 `decision.md`（启用设计） | `design` |
| `design.md` | `design-review` |
| `task.md` 目标/验收正文 或 `decision.md`（未启用设计） | `dev` |
| 隔离副本 `repo/` 内的代码 | `review` |
| 仅修改 `task.md` 的 `## Verification Command` 或 `test_evidence_regex` | `test` |

若显式传了越级参数（例如改了代码却执行 `fuga resume <task-id> --from test`），Fuga 会以退出码 `2` 拒绝并提示所需的正确阶段。

---

## 6. 远程控制：Web 控制台与飞书 Bot

当你离开工位时，可通过 `fuga serve` 实时查看任务进展、接收阻塞/完成通知，并在手机或浏览器中遥控 `resume` / `ignore` / `export`。

### 6.1 启动本机 Web 控制台（最简模式）

```bash
# 默认监听 127.0.0.1:7788，仅本机可访问（免 Token，自动开启 CSRF/Host 防护）
fuga serve --no-feishu
```

打开浏览器访问 `http://127.0.0.1:7788`，可查看所有任务列表、单任务详情、实时 SSE 事件时间线、评审 Findings、`delivery.md`，并直接在网页执行 `Resume`、`Ignore` 与 `Export`。

### 6.2 局域网 / Tailscale 远程访问（非回环监听）

当监听非回环地址（如 `0.0.0.0:7788` 或局域网/Tailscale IP）时，Fuga 强制要求 Token 鉴权（**不提供命令行明文 `--token` 参数**，缺失或不安全权限将以退出码 `2` 拒绝启动）：

```bash
# 方式一：生成 0600 权限的 Token 文件（须 >= 16 字节，非符号链接）
mkdir -p ~/.fuga
openssl rand -hex 24 > ~/.fuga/serve.token
chmod 600 ~/.fuga/serve.token

fuga serve --listen 0.0.0.0:7788 --token-file ~/.fuga/serve.token

# 方式二：通过环境变量传入（优先级高于 --token-file）
FUGA_SERVE_TOKEN="$(cat ~/.fuga/serve.token)" fuga serve --listen 0.0.0.0:7788
```

手机或远端浏览器访问控制台时会自动跳转至 `/login`，输入 Token 后换取 `HttpOnly; SameSite=Strict` 会话 Cookie；程序调用 API 时使用 `Authorization: Bearer <token>` 请求头。

### 6.3 接入飞书自建应用（长连接，免公网服务器）

Fuga 使用飞书 WebSocket 长连接收发消息与卡片回调，**无需公网 IP、域名或反向代理**。

#### 第一步：在飞书开放平台配置自建应用

1. 创建企业自建应用，获取 **App ID** 与 **App Secret**，并启用**机器人**能力。
2. 进入 **权限管理**，开通以下权限：
   - `im:message:send_as_bot`（以应用身份发消息/卡片）。
   - 使用需求讨论时，开通 `im:message.p2p_msg:readonly`（接收机器人单聊消息）。
3. 进入 **事件与回调 → 事件配置**：
   - 订阅方式选择 **「使用长连接接收事件」** 并保存；
   - 添加事件 **`application.bot.menu_v6`**（机器人自定义菜单事件）。使用需求讨论时添加或保留 **`im.message.receive_v1`**。
4. 进入 **事件与回调 → 回调配置**（启用 v0.3 交互卡片按钮必备）：
   - 订阅方式选择 **「使用长连接接收回调」** 并保存；
   - 添加回调 **`card.action.trigger`**（卡片回传交互）。
5. 在 **机器人 → 机器人自定义菜单** 中，将「新建任务」「任务列表」「仓库列表」「帮助」设为 **「推送事件」**，事件键分别填 `new`、`list`、`repos`、`help`。确认联调用户在应用可用范围内，然后进入 **版本管理与发布**，创建并发布版本。 [飞书机器人菜单配置示例](https://open.feishu.cn/community/articles/7271149634339454978?lang=zh-CN)

> 提示：长连接模式要求你的 `fuga serve` 先启动连上飞书，开放平台后台才能保存“使用长连接接收事件/回调”。

已有菜单的部署应先升级并启动 `fuga serve`，确认长连接在线，再修改菜单动作并发布。菜单事件只有点击者的 `open_id`。启用菜单需要 `remote.feishu.allowed_chat_ids` 为空，并通过 `remote.feishu.allowed_open_ids` 授权点击者。

#### 第二步：配置全局 `~/.fuga/config.json` 与获取白名单 ID

1. 先填入 `app_id`、`app_secret`（或通过 `FUGA_FEISHU_APP_ID` / `FUGA_FEISHU_APP_SECRET` 环境变量注入），将 `enabled` 设为 `true`，按需配置 `remote.allowed_repos`（移动端远程建单的本机仓库白名单映射，键为短别名，值为绝对路径或 `~/` 路径），然后启动 `fuga serve`：
   ```json
   {
     "remote": {
       "allowed_repos": {
         "fuga": "~/workspace/fuga"
       },
       "feishu": {
         "enabled": true,
         "app_id": "cli_xxxxxxxx",
         "app_secret": "xxxxxxxx",
         "notify_chat_id": "",
         "allowed_open_ids": [],
         "allowed_chat_ids": [],
         "console_base_url": "http://<your-tailscale-ip>:7788"
       }
     }
   }
   ```
2. 在机器人单聊点击「帮助」。白名单尚未配置时，服务会拒绝菜单事件，并在 **`fuga serve` 的本地日志**中记录点击者的 `open_id`。
3. 将日志中的 `open_id` 填入 `allowed_open_ids` 并重启 `fuga serve`。需要给 CLI 发起的任务配置默认通知目标时，可填写 `notify_chat_id`。

### 6.4 飞书菜单与任务卡片

完整交互分工见[飞书交互与任务生命周期](FEISHU_INTERACTION.md)。在机器人单聊中使用「新建任务」「任务列表」「仓库列表」和「帮助」四个菜单。普通文本和群聊 @ 不触发任务指令。开启需求讨论后，单聊文字可补充已开启的需求草稿。

- **新建任务表单卡片**：
  - 需求讨论关闭时，点击「新建任务」会在授权用户的单聊发送建单表单。开启时，表单从讨论入口的「快速创建」打开。
  - 在表单（`fuga_create_form`）中选择全局 `remote.allowed_repos` 已注册的仓库别名（单仓库自动预选）及流程模板（功能开发 / 含设计评审 / 设计评审后暂停确认 / 缺陷修复），填写任务目标（支持手机语音转文字）。也可填写任务标题（留空取目标首行）、基线引用（默认 `HEAD`，支持本地分支或提交 SHA）、验证命令和涉及路径（写入 `FUGA_TARGET_FILES` 供 `hooks` 消费）。
  - 提交通过校验后初始化隔离副本并后台启动 `fuga run`，原卡片成为该任务的**实时进度主卡**，原地刷新阶段、执行 Agent 和模型、耗时及修订进度。
  - 菜单发卡被权限或配置拒绝、或飞书发送失败时，到 `fuga serve` 本地日志查看原因。
- **任务列表**：开启讨论后立即列入任务列表。点击「查看讨论」可翻阅聊天记录和草稿，查看不会切换当前讨论。确认后同一 ID 进入研发，第一阶段展示需求确认版本，保留期内可回看原讨论。点击「打开任务」查看进程状态、工程验证结论、待处置阻塞项和当前设计稿。
  - 通知卡与任务详情共用操作规则，优先显示当前阶段能执行的动作。点「更多操作」可按状态指定恢复阶段、重绑模型、强制导出或自定义提交说明与本地分支。提交后在详情顶部查看分支和提交号。
  - 操作后可刷新任务，或返回列表继续选择。
- **通知卡片按钮与内嵌「忽略阻塞项」表单**：
  - 常规推进（模型准入、阶段开始/完成、自动打回修订）原地刷新主进度卡；阻塞、失败、等待确认、取消与任务完成会新发强提醒卡片，展示任务标题、执行 Agent 与模型、质量结论、工程验证结论、简短诊断及截断后的事件摘要。例如验证未通过时显示「工程验证：验证未通过」，并提示到控制台或本机验证日志查阅详情。
  - `RUNNING` 态（本服务托管）：主进度卡显示 **中止任务（Cancel）** 红色按钮（带二次确认弹窗）。
  - `WAITING_USER`（设计评审后暂停确认）：正文直接展示设计评审总结与设计稿概要，提供 **确认设计并进入开发**、**查看完整设计稿**（分页卡片推送，超过 24,000 字符会显示截断提示）按钮。点「讨论这版设计」后可发“问：说明取舍”或以问号结尾的问题。讨论 Agent 会收到当前设计稿（最多 24000 字）、本次问答及已记录意见。其余文字作为修改意见，发“意见：”可明确指定意见，发“撤回上一条”可撤回。发“核对意见”或点同名按钮查看全文，再点「提交意见并重写设计」并确认，才写入 `decision.md` 并重跑。补充后需重新核对。退出、切换讨论、服务重启或 30 分钟无操作会清空未提交意见。关闭讨论时保留表单。
  - `WAITING_USER` / `FAILED` 态且无阻塞项时，可恢复任务。
  - 存在阻塞 Finding 且非 `RUNNING` 态：卡片底部内嵌 **忽略阻塞项表单**（`fuga_ignore_form`，单阻塞项自动预选），点选 Finding 并填写忽略原因提交后，原卡片原地刷新最新状态序号与剩余阻塞项；全部忽略后表单自动消失，可直接点击原卡片的 **恢复任务（Resume）** 继续推进。
  - 存在候选快照且已通过（`COMPLETED` + `PASSED` / `ACCEPTED_WITH_RISKS`）：显示 **本地合并提交**（合入原仓当前本地分支并 `git commit`，严禁 `git push`，完成后可点击「新建任务」继续迭代）、**新建本地分支**（原仓有未提交改动时的零触碰兜底 `fuga/<task-id>`，均附二次确认弹窗）和 **导出补丁（Export）** 按钮。
  - 存在候选快照但质量未通过或任务未完成时，空闲任务的「更多操作」显示 **强制导出（--force）** 红色按钮，点击会弹出飞书原生二次确认框。完成和强制导出卡均在按钮前展示质量和验证结论。没有控制台链接时，可在运行 Fuga 的主机上查阅该任务产物。
  - 同一次本地提交优先更新原卡，异步更新失败时用文本兜底。已有回执时只同步刷新主进度卡。独立交付或未能回执时保留交付提醒。
  - **防误触保护**：每张卡片绑定发卡时的状态序号，若任务已继续推进，再点击历史旧卡片按钮或提交旧卡忽略表单都会自动拦截、弹过期 Toast 并移除旧卡片控件。

旧 Diff、验证日志和交付报告预览入口会提示已停用。在「任务列表」打开任务可查看结论。详细差异、验证日志和交付报告可通过 Web 控制台或本机任务产物查看。

#### 在飞书讨论并确认需求

飞书通道开启时默认提供需求讨论。完成 §6.3 的单聊权限和事件订阅后，按 §3.1 配置 `remote.feishu.discussion`。默认使用 Codex CLI 0.174.0 或以上版本，模型为 `gpt-6.3-astra`，推理档位为 `high`。服务账号需要可用的 Codex 登录或 API 凭据及模型访问权限。改用 `claude` 时，通过服务环境提供 `ANTHROPIC_API_KEY`。

使用 Pi 1.10.0 及以上版本讨论时，在 `agents.json` 的 `discussion` 或 `design-qa` 填写下列对象。也兼容旧格式 `provider/模型ID`。示例使用本机 Magpie 的 CodeFree 路由，按你的 Pi 注册表调整。

```json
{"cli":"pi","provider":"magpie","model":"codefree/DeepSeek-V4.1-Flash-1017-TokenPlan","effort":"low"}
```

使用 Pi 时，讨论和设计问答只加载 Pi 的 `models.json`（默认位于 `~/.pi/agent`，可用 `PI_CODING_AGENT_DIR` 指定目录），需要该注册表能独立完成鉴权。禁用工具、扩展、MCP 和会话保存。修改配置后重启服务。开发和评审仍各自读取对应配置。

`context_paths` 默认留空，模型只接收讨论内容。可为已登记的仓库别名配置相对路径，例如 `"fuga": ["docs/PRD.md", ".ket/rules/**"]`。以 `/**` 结尾的路径允许读取该子树。

1. 只有一个授权仓库时，直接在单聊发需求。第一条需求会保存并触发分析，确认前不创建工作区。多个仓库时，先点「新建任务」选择仓库，选好后再发需求。也可选择「快速创建」。配置会话白名单时，发“新建任务”取得入口。
2. **直接在飞书聊天框对话。** 例如发送“接入 agy CLI”，收到问题后回复“是 Google Antigravity CLI，按 Codex 的功能验收”。也可以发“按建议整理”或“生成草稿”先看方案。发“完成这个任务”只会请求整理或展示草稿。若仍有待决问题，继续回答，或手动编辑并说明取舍。
   - 发“查看草稿”打开操作卡，可编辑、调整配置或暂存。暂存后从「任务列表」→「查看讨论」→「继续讨论」恢复。引用回复只接受最新讨论消息，重启后请直接发消息。
   - 缺少验证命令时，在「调整配置」填写并保存。设置、重试与启动结果优先更新原卡，失败后补发。放弃草稿只需确认一次。提示“本轮未核对仓库资料”表示本轮仅依据讨论内容分析。
3. 在最新版卡片末页点击「确认需求并启动」。若基线移动，请在「调整配置」中固定原提交或保存新基线，再确认新版。建单回执显示任务号，研发进度随后从同一单聊推送。原会话路由缺失或授权撤销时，通知不会改发到全局通知群。
4. 分析失败时可查看草稿并手动编辑，或修正讨论 Agent 的登录或模型配置后重试。建单结果待核对时，保留 `~/.fuga/discussions` 中的本机记录，并用任务号核对任务列表与状态。将 `remote.feishu.discussion.enabled` 设为 `false` 后重启，可回到直接建单菜单。回滚时保留已落盘任务、通知游标和待核对记录。

启用前请按 [PRD 的发布验证](PRD.md#需求讨论发布验证)演练。

### 6.5 优雅停机与 macOS `launchd` 托管示例

按 `Ctrl+C` 或发送 `SIGTERM` 停止 `fuga serve` 时，服务会先停止接收新请求、关闭飞书长连接，再取消并等待活跃的 `resume` 子进程组与在途异步任务（包括菜单发卡）退出。

`fuga serve` 按设计为**按需前台进程**（非内置常驻守护进程）。若希望在 macOS 登录会话内自动拉起并随退出优雅停机，可按需使用用户级 `LaunchAgent`（非回环监听须按 §6.2 预先创建 `0600` 权限的 `~/.fuga/serve.token`）：

<details>
<summary>展开：<code>~/Library/LaunchAgents/local.fuga.serve.plist</code> 模板与 <code>launchctl</code> 命令</summary>

将以下内容保存为 `~/Library/LaunchAgents/local.fuga.serve.plist`（替换 `<USER>` 与 `fuga` 二进制路径）：

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>local.fuga.serve</string>

  <key>ProgramArguments</key>
  <array>
    <string>/Users/&lt;USER&gt;/bin/fuga</string>
    <string>serve</string>
    <string>--listen</string>
    <string>127.0.0.1:7788</string>
  </array>

  <key>EnvironmentVariables</key>
  <dict>
    <!-- 可选：通过环境变量注入飞书凭据，避免明文写入 ~/.fuga/config.json -->
    <!-- <key>FUGA_FEISHU_APP_ID</key><string>cli_xxx</string> -->
    <!-- <key>FUGA_FEISHU_APP_SECRET</key><string>xxx</string> -->
    <!-- <key>FUGA_FEISHU_NOTIFY_CHAT_ID</key><string>oc_xxx</string> -->
    <key>PATH</key>
    <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string>
  </dict>

  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <false/>
  <!-- 留足时间让 fuga serve 响应 SIGTERM 并等待活跃 resume 子进程组确认退出 -->
  <key>ExitTimeOut</key>
  <integer>35</integer>

  <key>StandardOutPath</key>
  <string>/Users/&lt;USER&gt;/.fuga/serve.stdout.log</string>
  <key>StandardErrorPath</key>
  <string>/Users/&lt;USER&gt;/.fuga/serve.stderr.log</string>
</dict>
</plist>
```

加载、重启与优雅停止：

```bash
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/local.fuga.serve.plist
launchctl kickstart -k gui/$(id -u)/local.fuga.serve
# 优雅停止（发送 SIGTERM，fuga serve 会先清理活跃 resume 子进程组再退出）
launchctl bootout gui/$(id -u) ~/Library/LaunchAgents/local.fuga.serve.plist
```

</details>

---

## 7. 任务产物与本地合入

每个任务的所有文件都独立存放在 `~/.fuga/runs/<task-id>/` 下：

```text
~/.fuga/runs/<task-id>/
  task.md            # 任务目标、不做事项、验收清单与验证命令
  decision.md        # 可选：人工补充的架构决策与约束
  state.json         # 任务状态、模型身份、修订计数、证据绑定与耗时/用量
  events.jsonl       # 按时间顺序记录的状态跃迁事件流
  repo/              # detached git worktree 隔离工作区（子进程注入 GIT_CONFIG 禁 push）
  v1/, v2/, ...      # 各轮 design.md、design-review.json、handoff.md、findings.json、checks.log 及可选 hooks/
  delivery.md        # 面向人工审阅的最终交付报告
  candidate.patch    # 经独立工作区 Tree SHA 验证完整的补丁文件
```

**推荐合入流程**：
1. 阅读 `delivery.md` 确认改动范围、评审结论、忽略项与测试证据。
2. 切回你的原仓库并确认处于预期的基线分支：
   ```bash
   git apply --check ~/.fuga/runs/<task-id>/candidate.patch
   git apply ~/.fuga/runs/<task-id>/candidate.patch
   git status && git diff
   ```
3. 自行检查并 `git commit` / `git push`。

---

## 8. 常见问题排查（FAQ）

**Q1：`fuga init` 报错拒绝 `runs_root`？**  
`runs_root` 不允许位于 `/tmp`、`/private/tmp`、`$TMPDIR` 或原仓库目录内部（避免 Agent 沙箱越界写入或污染原仓）。保持默认 `~/.fuga/runs` 或指定主目录下的独立目录即可。

**Q2：启动时提示模型非异构或身份未知（退出码 `2`）？**  
检查 `codex` 与 `claude` 实际路由的底层模型是否相同（例如两者都指向同一个模型），或检查本地 CLI 版本是否满足 `codex >= 0.171.0`、`claude >= 2.1.332`。可在 `~/.fuga/config.json` 中为 `dev_provider.model` / `review_provider.model` 显式指定不同的模型。

**Q3：`fuga resume` 提示锁冲突或原进程状态 `UNKNOWN` / 仍在运行？**  
- **锁冲突**：说明另一个 CLI 窗口或 `fuga serve` 正在操作同一任务，等待其结束后重试。
- **进程组存活 / `UNKNOWN`**：按 `status` 输出确认是否仍有残留子进程在运行；只有在确认原进程组已完全退出（或机器重启）后，Fuga 才允许恢复，防止并发写坏隔离副本。

**Q4：测试命令退出码为 `0`，为什么 `quality_status` 仍为 `FAILED`？**  
常见原因有两种：
1. **零用例匹配**：测试命令虽然退出 0，但实际未运行任何用例（如 `no tests to run`），或使用了非内置格式的自定义测试框架——请检查 `v<N>/checks.log`，自定义测试命令需配置 `test_evidence_regex`。
2. **测试篡改已跟踪文件**：验证命令执行期间修改了仓库里已跟踪的文件或 Git 索引（即使路径在 `dist/*` 等目录内）——查看 `v<N>/tamper.diff` 排查测试副作用。

**Q5：飞书菜单没反应或提示“远程遥控未启用”？**

这是安全默认策略（Fail-Closed）：`remote.feishu.allowed_open_ids` 为空时，菜单和卡片点击均会被拒绝（仅保留出站通知）。请从 `fuga serve` 本地终端日志复制你的 `open_id` 填入全局 `~/.fuga/config.json` 后重启服务。

**Q6：`fuga serve --listen 0.0.0.0:7788` 启动失败并返回退出码 `2`？**  
非回环监听必须通过 `FUGA_SERVE_TOKEN` 或权限严格为 `0600`（且非软链接）的 `--token-file` 提供至少 16 字节的令牌。运行 `chmod 600 ~/.fuga/serve.token` 后重试。
