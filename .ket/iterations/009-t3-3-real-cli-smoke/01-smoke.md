# T3.3 本机真实双 CLI 烟雾测试

2026-12-05 使用 `go build -o <临时路径>/fuga ./cmd/fuga` 构建二进制，在两个一次性 Go 样例仓运行 Bug 修复和启用设计评审的功能任务。
开发使用 Codex CLI 0.174.0，实际模型为 `gpt-6.2-sol`，权限配置为 `workspace-write`。
评审使用 Claude Code 2.1.336，实际模型为 `deepseek-v4.1-flash`，禁用 Edit、Write 和 Bash。

| 样例 | 任务与质量 | 调用 | 阶段总耗时 | 独立重建 Tree SHA |
| --- | --- | ---: | ---: | --- |
| Bug | COMPLETED / PASSED | 4 | 180928 ms | `c6b6a8a61474427f9e6bbbaff56ef9149c9b1737` |
| 启用设计的功能 | COMPLETED / PASSED | 6 | 264045 ms | `51ddaacefe89ca0ed326b08f7274e7c04d8a00de` |

两个候选都通过 `go test -v ./...`，各确认执行 1 个用例。功能样例的设计报告哈希与实际设计稿一致。
代码评审与工程验证绑定交付 checkpoint。两份补丁均通过独立、干净基线中的 `git apply --index`，`git write-tree` 与对应 checkpoint 的 Tree SHA 一致。
两个原样例仓的 HEAD 和工作区保持原样，隔离副本无 remote。

## Bug

产物目录 `/Users/gz/.fuga/runs/task-8c0406ff3528`，含 `state.json`、`delivery.md` 和 `candidate.patch`。

| Agent 阶段 | 耗时 | Token | 费用 USD |
| --- | ---: | ---: | ---: |
| probe-dev | 10811 ms | unknown | unknown |
| probe-review | 4687 ms | unknown | unknown |
| dev | 53617 ms | 27583 | unknown |
| review | 111255 ms | 82601 | 0.819219 |

## 启用设计的功能

产物目录 `/Users/gz/.fuga/runs/task-db56de2bb7dd`，含 `state.json`、`delivery.md` 和 `candidate.patch`。

| Agent 阶段 | 耗时 | Token | 费用 USD |
| --- | ---: | ---: | ---: |
| probe-dev | 11094 ms | unknown | unknown |
| probe-review | 3574 ms | unknown | unknown |
| design | 33955 ms | 15812 | unknown |
| design-review | 34340 ms | 60659 | 0.210319 |
| dev | 45718 ms | 34222 | unknown |
| review | 134790 ms | 82990 | 0.897072 |
