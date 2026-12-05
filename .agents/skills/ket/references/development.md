---
name: ket-development
description: 使用 KET 任务上下文、快速 Q-ID 缺口登记、先行假设与答复核对，以简体中文记录并推进需求研发与交接。
---

# Development Skill（任务研发与缺口跟踪）

任务工作区文档（`00-index.md`、`00-knowledge-changes.md`、阶段笔记）与待决问题（`Q-NNN.md`、`answer.summary`、`interim_assumption`）**默认使用简体中文**撰写，同时保留协议字段名、枚举值、命令、文件路径与代码标识符原样。

> **协作分工与 SSOT：** 遵循「Agent 执行、人类拍板」模式。结构化关联与状态以 `iteration.json` / `.meta.json` 为唯一真相源；`00-index.md` 与 `00-knowledge-changes.md` 仅记录增量背景、权衡理由与阶段链接，随时运行 `ket task status <slug>` 查看实时任务进度汇总，避免重复抄写元数据。

## 启动任务与加载上下文

1. 从明确的用户需求或授权 Issue 启动。运行 `ket doctor` 检查环境与知识就绪度，优先复用同一需求的已有迭代。需要新建时，在实施前执行 `ket task init <slug> [--capability ID] [--contract ID] [--question Q-NNN] [--repo ID]` 创建任务工作区（单仓自动填充 `repositories`，优先复用知识根目录 `templates/task/` 模板）。项目在 `ket.json` 中配置阶段后，可以用 `--stages` 选择阶段。
   - 迭代统一使用 `NNN-<主题>`，如 `010-iteration-directory-order`。序号从 `001` 到 `999`，表示登记顺序。在配置的任务目录中检查已提交和工作树中的 `iteration.json`，取已用最大序号加一。空仓从 `001` 开始。并行工作树之间先协调编号再创建。
   - 将完整 slug 传给 `ket task init` 并用于后续命令和引用。已有无编号迭代须同时迁移目录、`task_slug` 和相关引用（如 `source_task`）。
   - 填写新建迭代的 `00-index.md` 和 `00-knowledge-changes.md` 时，先读生成稿，在原有小节内替换占位提示并补充正文，保留模板的标题、说明、小节和导航链接。较长的验收或实测记录可放在当前迭代的阶段笔记中，从 `00-index.md` 链接。
2. 如后续有新增关联，继续在 `<task_directory>/<slug>/iteration.json`（默认 `.ket/iterations/<slug>/iteration.json`）中维护 `related_capabilities`、`related_contracts`、`related_questions` 与 `knowledge_refs`，并用 `ket task status <slug>` 随时核对实时汇总。
3. 运行 `ket context --task <slug> --format markdown`，阅读权威的 `recorded` 规则（`written` 与 `oral_recorded`）、已采纳 ADR、已声明数据契约、关联的未决/待回写问题及当前任务本地笔记：
   - 任务草案严格隔离在各自任务目录内，不跨任务互引。
   - 仅在排查 `draft`、`code_derived` 或 `ai_draft` 候选材料时使用 `--include-candidates`，且绝不可将候选内容当作已确认规则。
   - 历史回放时显式传入完整 `--knowledge-rev`；仅当需要把当前任务工作树草案叠加到固定提交上查看时再追加 `--include-worktree`。

## 快速检索与新建 Q-ID（目标 ≤ 2 分钟）

1. 当评审、设计或编码过程中暴露规则缺口、语义歧义或边界问题时，先检查 `<questions_directory>/` 已有问题与当前 `ket context` 输出，优先复用既有 `Q-ID`，避免重复建单。
2. 若尚无对应 `Q-ID`，运行 `ket question init --capability <id> --title "<问题标题>" [--task <slug>] [--due YYYY-MM-DD]` 自动分配下一个未占用编号并独占创建 `Q-NNN.md` + `Q-NNN.meta.json` 配对文件。
3. 核对并补充元数据字段，并将该 `Q-ID` 加入 `iteration.json` 的 `related_questions`（`ket question init` 严格只增不改，不原地修改已有 `iteration.json`）。

## 先行假设与 PR 引用

1. 若研发必须在产品确认前先行编码，在 `Q-NNN.meta.json` 的 `interim_assumption` 中简明记录临时策略，并在 `Q-NNN.md` 中写明所选方案与权衡。
2. 在 PR 描述、必要的代码注释与评审记录中显式引用该 `Q-NNN` 编号，便于代码评审人和后续跟进直接定位同一缺口。

## 记录答复与核对实现

1. 产品与干系人继续在原沟通渠道答疑，不要求他们直接编辑 KET 文件。
2. 收到答复（渠道为 `oral`、`meeting`、`chat` 或 `other`）后，在可行时先于原沟通渠道回贴简短摘要供回读确认，随后更新 `Q-NNN.meta.json`：
   - 将 `status` 设为 `"answered"`，填写 `answer` 对象：`summary`、`answered_by`、`answered_on`（`YYYY-MM-DD`）、`channel`（`oral` | `meeting` | `chat` | `other`）、`recorded_by` 与 `trace_ref`（省略 `trace_ref` 会触发 `WARNING`）。
   - 若问题已不再适用，将 `status` 设为 `"dropped"` 并填写非空 `dropped_reason`。
3. 立即将确认后的答复与当前实现及 `interim_assumption` 逐项核对。若实现存在偏差，先更新代码与测试，或在关闭前登记明确的后续修正任务。
4. 在结论写入长期规则或 ADR 之前，保持 `status: "answered"` 且留空 `written_back_to`，使待回写项保持可见。

## 交接与任务收尾

1. 使用 [Knowledge 工作流](knowledge.md) 回写可复用规则或 ADR、更新 `written_back_to`，并完成 `iteration.json` 的 `closure`（`updated`、`no_update_needed` 或 `deferred`）。
2. 运行 `ket validate --task <slug>`（并用 `ket validate --as-of YYYY-MM-DD` 确认无超期未决问题），随后走项目正常 Git 评审流程。

## 最小示例与交接

以 `001-billing-v2` 任务为例：在 `related_capabilities` 中加入 `"billing"`，运行 `ket context --task 001-billing-v2 --format markdown`，针对短月续费起算日新建 `Q-001` 并登记 `interim_assumption` 且在 PR 中引用 `Q-001`；收到 `meeting` 渠道确认答复后及时记录并核对代码实现；交接时列出改动文件、测试结果、`Q-ID`/回写状态及剩余待评审项。
