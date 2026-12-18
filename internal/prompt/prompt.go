package prompt

import (
	"errors"
	"fmt"
	"strings"
)

// DesignInput holds inputs for rendering the initial or revised technical design prompt.
type DesignInput struct {
	TaskID                  string
	TaskSpec                string
	DecisionMD              string
	RepoTreeSummary         string
	ExternalContext         string
	DesignOutputPath        string
	PreviousDesign          string
	OpenFindingsJSON        string
	NonBlockingFindingsJSON string
	RevisionRound           int
}

// DesignReviewInput holds strictly independent inputs for rendering the design review prompt.
// It intentionally excludes designer conversation history and self-evaluation conclusions.
type DesignReviewInput struct {
	TaskID                string
	TaskSpec              string
	DecisionMD            string
	ExternalContext       string
	DesignPath            string
	DesignHash            string
	DesignContent         string
	ExpectedReviewerModel string
	PriorOpenFindingIDs   []string
	PriorOpenFindingsJSON string
	RevisionRound         int
	ValidationFeedback    string
}

// DevInput holds inputs for rendering the initial implementation prompt.
type DevInput struct {
	TaskID             string
	TaskSpec           string
	DecisionMD         string
	GuidanceMD         string
	DesignMD           string
	DesignAdvisoryJSON string
	ExternalContext    string
	BaseSHA            string
	HandoffPath        string
}

// CodeReviewInput holds strictly independent inputs for rendering the code review prompt.
// HandoffMD is explicitly marked as reference-only and never as verified fact.
type CodeReviewInput struct {
	TaskID                string
	TaskSpec              string
	DecisionMD            string
	DesignMD              string
	HandoffMD             string
	CheckpointSHA         string
	DiffText              string
	DiffTruncated         bool
	ExternalEvidence      string
	ExpectedReviewerModel string
	PriorOpenFindingIDs   []string
	PriorOpenFindingsJSON string
	RevisionRound         int
	ValidationFeedback    string
}

// FixInput holds inputs for rendering a bounded targeted code revision prompt.
type FixInput struct {
	TaskID           string
	TaskSpec         string
	DecisionMD       string
	GuidanceMD       string
	DesignMD         string
	ExternalContext  string
	CheckpointSHA    string
	OpenFindingsJSON string
	HandoffPath      string
	RevisionRound    int
}

// RenderDesign renders the prompt for Agent A to author or revise design.md.
func RenderDesign(in DesignInput) (string, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return "", errors.New("prompt.RenderDesign: TaskID is required")
	}
	if strings.TrimSpace(in.TaskSpec) == "" {
		return "", errors.New("prompt.RenderDesign: TaskSpec is required")
	}
	if in.RevisionRound < 0 {
		return "", fmt.Errorf("prompt.RenderDesign: RevisionRound must be >= 0, got %d", in.RevisionRound)
	}
	if in.RevisionRound > 0 && strings.TrimSpace(in.OpenFindingsJSON) == "" {
		return "", errors.New("prompt.RenderDesign: OpenFindingsJSON is required when RevisionRound > 0")
	}

	var sb strings.Builder
	if in.RevisionRound == 0 {
		sb.WriteString("你是一名高级软件架构师与工程师，正在为任务 ")
		sb.WriteString(in.TaskID)
		sb.WriteString(" 撰写技术设计文档（design.md）。\n\n")
	} else {
		fmt.Fprintf(&sb, "你是一名高级软件架构师与工程师，正在对任务 %s 的技术设计文档执行第 %d 轮定向修订。\n\n", in.TaskID, in.RevisionRound)
	}

	sb.WriteString("## 1. 任务目标与验收约束\n\n")
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.TaskSpec)))
	sb.WriteString("\n\n")

	if strings.TrimSpace(in.DecisionMD) != "" {
		sb.WriteString("## 2. 人工架构约束与取舍（decision.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DecisionMD)))
		sb.WriteString("\n\n")
	}

	if strings.TrimSpace(in.RepoTreeSummary) != "" {
		sb.WriteString("## 3. 仓库结构摘要（只读参考）\n\n")
		sb.WriteString(fenceBlock("text", strings.TrimSpace(in.RepoTreeSummary)))
		sb.WriteString("\n\n")
	}
	if external := strings.TrimSpace(in.ExternalContext); external != "" {
		sb.WriteString("## 外部只读上下文（引擎采集，仅供参考）\n\n")
		sb.WriteString(fenceBlock("text", external))
		sb.WriteString("\n\n")
	}

	if in.RevisionRound > 0 {
		if strings.TrimSpace(in.PreviousDesign) != "" {
			sb.WriteString("## 4. 上一版技术设计（待修订）\n\n")
			sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.PreviousDesign)))
			sb.WriteString("\n\n")
		}
		sb.WriteString("## 5. 待解决的阻塞设计评审项（OPEN CRITICAL/HIGH）\n\n")
		sb.WriteString(fenceBlock("json", strings.TrimSpace(in.OpenFindingsJSON)))
		sb.WriteString("\n\n")
		if adv := strings.TrimSpace(in.NonBlockingFindingsJSON); adv != "" && adv != "[]" {
			sb.WriteString("## 6. 上一轮非阻塞改进参考（OPEN MEDIUM，酌情吸纳，勿过度扩写）\n\n")
			sb.WriteString(fenceBlock("json", adv))
			sb.WriteString("\n\n")
		}
	}

	sb.WriteString("## 输出要求（必须严格遵守）\n\n")
	sb.WriteString("1. **严禁修改仓库代码文件**：设计阶段只可只读查阅当前仓库，不得改动隔离副本 `repo/` 中的任何文件。\n")
	sb.WriteString("2. **直接输出完整 Markdown 设计稿**（引擎将写入 ")
	if strings.TrimSpace(in.DesignOutputPath) != "" {
		sb.WriteString("`" + strings.TrimSpace(in.DesignOutputPath) + "`")
	} else {
		sb.WriteString("`design.md`")
	}
	sb.WriteString("），必须包含清晰章节：\n")
	sb.WriteString("   - `## 目标与非目标`\n")
	sb.WriteString("   - `## 总体架构与数据流`\n")
	sb.WriteString("   - `## 接口契约与状态变更`\n")
	sb.WriteString("   - `## 边界条件与失败处理`\n")
	sb.WriteString("   - `## 验收映射与测试策略`\n")
	if in.RevisionRound > 0 {
		sb.WriteString("3. **逐条回应所有阻塞设计问题**：在正文中落实修改方案；不得擅自宣称 Finding 已 `FIXED`（是否解决由独立复审判定）。\n")
	}
	return sb.String(), nil
}

// RenderDesignReview renders the independent blind design review prompt for Agent B.
func RenderDesignReview(in DesignReviewInput) (string, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return "", errors.New("prompt.RenderDesignReview: TaskID is required")
	}
	if strings.TrimSpace(in.TaskSpec) == "" {
		return "", errors.New("prompt.RenderDesignReview: TaskSpec is required")
	}
	if strings.TrimSpace(in.DesignPath) == "" {
		return "", errors.New("prompt.RenderDesignReview: DesignPath is required")
	}
	if strings.TrimSpace(in.DesignHash) == "" {
		return "", errors.New("prompt.RenderDesignReview: DesignHash is required")
	}
	if strings.TrimSpace(in.DesignContent) == "" {
		return "", errors.New("prompt.RenderDesignReview: DesignContent is required")
	}
	if strings.TrimSpace(in.ExpectedReviewerModel) == "" {
		return "", errors.New("prompt.RenderDesignReview: ExpectedReviewerModel is required")
	}

	var sb strings.Builder
	sb.WriteString("你是一名独立的高级软件架构师，正在对技术设计文档进行**盲审（Independent Design Review）**。")
	sb.WriteString("你没有参与设计起草，目标是发现会导致架构缺陷、数据损坏、边界遗漏、契约冲突或不可测试的实质问题，而不是挑剔措辞风格。\n\n")

	sb.WriteString("## 评审输入\n\n")
	sb.WriteString("### 1. 任务目标与有效约束\n\n")
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.TaskSpec)))
	sb.WriteString("\n\n")

	if strings.TrimSpace(in.DecisionMD) != "" {
		sb.WriteString("### 2. 人工决策约束（decision.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DecisionMD)))
		sb.WriteString("\n\n")
	}

	sb.WriteString("### 3. 待评审设计文档\n\n")
	fmt.Fprintf(&sb, "- **设计文件路径**（仅用于报告中的 `location.file`，设计正文已完整内嵌在下方，无需在仓库中查找或读取该文件）：`%s`\n", strings.TrimSpace(in.DesignPath))
	fmt.Fprintf(&sb, "- **目标 Design Hash（SHA-256）**：`%s`\n\n", strings.TrimSpace(in.DesignHash))
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DesignContent)))
	sb.WriteString("\n\n")

	if priorJSON := strings.TrimSpace(in.PriorOpenFindingsJSON); priorJSON != "" && priorJSON != "[]" {
		if in.RevisionRound > 0 {
			fmt.Fprintf(&sb, "### 4. 第 %d 轮复审：上一轮待核查的阻塞项（来自独立评审报告）\n\n", in.RevisionRound)
		} else {
			sb.WriteString("### 4. 上一轮待核查的阻塞项（来自独立评审报告）\n\n")
		}
		if len(in.PriorOpenFindingIDs) > 0 {
			sb.WriteString("- 阻塞项 ID：" + strings.Join(in.PriorOpenFindingIDs, ", ") + "\n\n")
		}
		sb.WriteString(fenceBlock("json", priorJSON))
		sb.WriteString("\n\n")
	} else if len(in.PriorOpenFindingIDs) > 0 {
		sb.WriteString("### 4. 上一轮待核查的阻塞项 ID（仅供参考，请基于当前设计独立复审）\n\n")
		sb.WriteString("- " + strings.Join(in.PriorOpenFindingIDs, ", ") + "\n\n")
	}
	writeExternalContext(&sb, in.ExternalContext)

	sb.WriteString("## 评审规则（必须严格遵守）\n\n")
	sb.WriteString("1. **只读不可篡改**：严禁修改 `design.md` 或仓库内任何文件。\n")
	sb.WriteString("2. **证据优先**：每条问题必须给出具体章节/段落定位（`location.file` 必须填 `" + strings.TrimSpace(in.DesignPath) + "`，不可填代码文件路径，且至少提供 `section`、`paragraph` 或 `line` 之一），并引用需求约束、设计原文或仓库现有源码契约作为证据。\n")
	sb.WriteString("3. **定向核验与探索收敛**：设计正文已完整内嵌，不要在仓库目录中搜索或读取 `design.md`；核对代码时仅定向查阅与设计直接相关的关键接口、状态契约与守卫测试，避免通读全量文档或无关源码，完成关键风险核验后尽早收敛并输出 JSON。\n")
	sb.WriteString("4. **禁止凑数与过度细化**：若无真实阻塞缺陷，输出完整 JSON 对象且 `\"findings\": []`。设计评审审的是架构方向、关键契约与风险边界，不要把适合在代码实现和单元测试中收敛的局部细节拔高为阻塞项。\n")
	sb.WriteString("5. **严重度定义（设计粒度）**：\n")
	sb.WriteString("   - `CRITICAL`：违反架构/安全红线、数据损坏风险、与核心目标或强制约束根本冲突。\n")
	sb.WriteString("   - `HIGH`：导致实现无法落地、必然引发接口/状态契约破坏或遗漏核心验收路径的实质性设计缺口。\n")
	sb.WriteString("   - `MEDIUM`：实现阶段可细化的属性命名/错误文案/日志格式/非主路径优化或补充守卫建议（不阻塞设计进入开发）。\n")
	sb.WriteString("   - `LOW`：局部清晰度、表述精简或轻微建议（不阻塞设计）。\n")
	fmt.Fprintf(&sb, "6. **状态与只输出合法 JSON**：顶层 JSON 对象**必须同时包含且原样保留 4 个必填键**：`reviewer_model`（必须精确等于 `%s`）、`design_hash`（必须精确等于 `%s`）、`summary`、`findings`（数组，无问题时为 `[]`），缺任一字段或值不匹配都会被校验器自动拒收；严重度仅允许 `CRITICAL | HIGH | MEDIUM | LOW`；新发现 `status` 必须为 `\"OPEN\"`（不得自行填写 `\"IGNORED\"`）；不要在 JSON 之外输出任何寒暄、解释或总结文字；严禁包含 `checkpoint_sha` 字段。\n",
		strings.TrimSpace(in.ExpectedReviewerModel), strings.TrimSpace(in.DesignHash))
	if in.RevisionRound > 0 || len(in.PriorOpenFindingIDs) > 0 || (strings.TrimSpace(in.PriorOpenFindingsJSON) != "" && strings.TrimSpace(in.PriorOpenFindingsJSON) != "[]") {
		sb.WriteString("7. **收敛复审纪律**：本轮为设计复审，请优先逐条核验上一轮阻塞项是否已在当前设计中闭环；仅当旧阻塞项仍未解决，或本轮修订引入了新的致命架构/契约缺陷时，才输出新的 `CRITICAL`/`HIGH`。其余细节改进统一标为 `MEDIUM` 或 `LOW`，避免每轮从零发散。\n")
	}
	sb.WriteString("\n")
	if fb := strings.TrimSpace(in.ValidationFeedback); fb != "" {
		sb.WriteString("## 上次输出格式校验失败（必须修正）\n\n")
		sb.WriteString("你上一轮输出的 JSON 未通过机器校验，错误如下；请重新输出**完整且严格满足下方格式的 JSON**，务必包含所有顶层必填字段：\n\n")
		sb.WriteString(fenceBlock("text", fb))
		sb.WriteString("\n\n")
	}

	sb.WriteString("## 输出格式（与当前 design_hash 精确绑定）\n\n")
	schema := fmt.Sprintf(`{
  "reviewer_model": %q,
  "design_hash": %q,
  "summary": "一句话概括本次设计方案的整体风险评估",
  "findings": [
    {
      "id": "D-001",
      "severity": "CRITICAL | HIGH | MEDIUM | LOW",
      "location": {
        "file": %q,
        "section": "章节标题，例如 ## 接口契约与状态变更",
        "paragraph": "1"
      },
      "claim": "一句话说清具体是什么设计缺陷、在什么条件下触发",
      "evidence": "引用的需求约束、设计原文或现有源码依据",
      "suggestion": "最小可行的设计修改建议",
      "status": "OPEN"
    }
  ]
}`, strings.TrimSpace(in.ExpectedReviewerModel), strings.TrimSpace(in.DesignHash), strings.TrimSpace(in.DesignPath))
	sb.WriteString(fenceBlock("json", schema))
	sb.WriteString("\n")
	return sb.String(), nil
}

// RenderDev renders the initial implementation prompt for Agent A.
func RenderDev(in DevInput) (string, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return "", errors.New("prompt.RenderDev: TaskID is required")
	}
	if strings.TrimSpace(in.TaskSpec) == "" {
		return "", errors.New("prompt.RenderDev: TaskSpec is required")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "你是一名高级软件工程师，正在隔离副本工作目录中为任务 %s 实现代码变更。\n\n", in.TaskID)

	if strings.TrimSpace(in.BaseSHA) != "" {
		fmt.Fprintf(&sb, "- **基线提交（Base SHA）**：`%s`\n\n", strings.TrimSpace(in.BaseSHA))
	}

	sb.WriteString("## 1. 任务目标与验收清单\n\n")
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.TaskSpec)))
	sb.WriteString("\n\n")

	if strings.TrimSpace(in.DecisionMD) != "" {
		sb.WriteString("## 2. 人工约束与取舍（decision.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DecisionMD)))
		sb.WriteString("\n\n")
	}

	if strings.TrimSpace(in.DesignMD) != "" {
		sb.WriteString("## 3. 已通过评审的技术设计（design.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DesignMD)))
		sb.WriteString("\n\n")
	}
	if strings.TrimSpace(in.GuidanceMD) != "" {
		sb.WriteString("## 人工实现与修复指导（guidance.md，必须优先落实）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.GuidanceMD)))
		sb.WriteString("\n\n")
	}
	if adv := strings.TrimSpace(in.DesignAdvisoryJSON); adv != "" && adv != "[]" {
		sb.WriteString("## 设计评审非阻塞建议（MEDIUM，实现与测试时顺手留意）\n\n")
		sb.WriteString(fenceBlock("json", adv))
		sb.WriteString("\n\n")
	}
	if external := strings.TrimSpace(in.ExternalContext); external != "" {
		sb.WriteString("## 外部只读上下文（引擎采集，仅供参考）\n\n")
		sb.WriteString(fenceBlock("text", external))
		sb.WriteString("\n\n")
	}

	sb.WriteString("## 执行与交接要求（必须严格遵守）\n\n")
	sb.WriteString("1. **边界纪律**：仅修改当前工作目录（隔离仓库副本）内的文件，不得执行 `git push` 或修改仓库外部文件；无需手动 `git commit`（引擎会在你完成后自动创建 checkpoint commit）。\n")
	sb.WriteString("2. **测试克制**：新增或更新测试时聚焦契约、不变量与关键边界，优先并入已有表驱动测试并复用夹具，避免跨层重复验证、脆弱文案断言或依赖紧绷 `sleep` 的不稳定用例。\n")
	sb.WriteString("3. **最终回复作为结构化 `handoff.md`**：你的最终消息将被引擎直接落盘为 ")
	if strings.TrimSpace(in.HandoffPath) != "" {
		sb.WriteString("`" + strings.TrimSpace(in.HandoffPath) + "`")
	} else {
		sb.WriteString("`handoff.md`")
	}
	sb.WriteString("，必须严格包含以下 5 个二级标题（不要粘贴无关对话过程）：\n")
	sb.WriteString("   - `## 1. 实现目标及对应验收项`\n")
	sb.WriteString("   - `## 2. 变更文件清单与修改意图`\n")
	sb.WriteString("   - `## 3. 关键实现假设及适用约束`\n")
	sb.WriteString("   - `## 4. 待核查的边界条件`\n")
	sb.WriteString("   - `## 5. 已知问题及未解决风险`\n")
	return sb.String(), nil
}

// RenderCodeReview renders the independent blind code review prompt for Agent B (aligned with docs/PRD.md §3.1).
func RenderCodeReview(in CodeReviewInput) (string, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return "", errors.New("prompt.RenderCodeReview: TaskID is required")
	}
	if strings.TrimSpace(in.TaskSpec) == "" {
		return "", errors.New("prompt.RenderCodeReview: TaskSpec is required")
	}
	if strings.TrimSpace(in.CheckpointSHA) == "" {
		return "", errors.New("prompt.RenderCodeReview: CheckpointSHA is required")
	}
	if strings.TrimSpace(in.ExpectedReviewerModel) == "" {
		return "", errors.New("prompt.RenderCodeReview: ExpectedReviewerModel is required")
	}

	var sb strings.Builder
	sb.WriteString("你是一名独立的高级软件工程师，正在对一次代码变更进行**盲审（Independent Code Review）**。")
	sb.WriteString("你没有参与实现，目标是找出真正会导致故障、回归、数据损坏、边界错误或契约破坏的缺陷，而不是给风格提建议。\n\n")

	sb.WriteString("## 评审输入\n\n")
	sb.WriteString("### 1. 任务目标与有效约束\n\n")
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.TaskSpec)))
	sb.WriteString("\n\n")

	if strings.TrimSpace(in.DecisionMD) != "" {
		sb.WriteString("### 2. 人工约束与取舍（decision.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DecisionMD)))
		sb.WriteString("\n\n")
	}

	if strings.TrimSpace(in.DesignMD) != "" {
		sb.WriteString("### 3. 经评审的技术设计（design.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DesignMD)))
		sb.WriteString("\n\n")
	}

	handoff := strings.TrimSpace(in.HandoffMD)
	if handoff == "" {
		handoff = "（无额外 Handoff，请直接结合目标与代码快照独立评审）"
	}
	sb.WriteString("### 4. 变更摘要（Handoff，仅供参考，不作为已验证事实）\n\n")
	sb.WriteString(fenceBlock("markdown", handoff))
	sb.WriteString("\n\n")

	sb.WriteString("### 5. 目标快照与代码变更\n\n")
	fmt.Fprintf(&sb, "- **目标 Checkpoint SHA**：`%s`\n", strings.TrimSpace(in.CheckpointSHA))
	if in.DiffTruncated {
		sb.WriteString("- **注意**：完整 Diff 体积过大已截断，请直接在当前只读隔离仓库目录中查阅相关源码文件核实上下文与精确行号。\n")
	}
	sb.WriteString("\n")
	sb.WriteString(fenceBlock("diff", in.DiffText))
	sb.WriteString("\n\n")

	priorSection := 6
	if external := strings.TrimSpace(in.ExternalEvidence); external != "" {
		sb.WriteString("### 6. 只读外部检查证据（引擎采集，仅供参考与核实）\n\n")
		sb.WriteString(fenceBlock("text", external))
		sb.WriteString("\n\n")
		priorSection++
	}
	if priorJSON := strings.TrimSpace(in.PriorOpenFindingsJSON); priorJSON != "" && priorJSON != "[]" {
		if in.RevisionRound > 0 {
			fmt.Fprintf(&sb, "### %d. 第 %d 轮复审：上一轮待核查的阻塞项（来自独立评审报告）\n\n", priorSection, in.RevisionRound)
		} else {
			fmt.Fprintf(&sb, "### %d. 上一轮待核查的阻塞项（来自独立评审报告）\n\n", priorSection)
		}
		if len(in.PriorOpenFindingIDs) > 0 {
			sb.WriteString("- 阻塞项 ID：" + strings.Join(in.PriorOpenFindingIDs, ", ") + "\n\n")
		}
		sb.WriteString(fenceBlock("json", priorJSON))
		sb.WriteString("\n\n")
	} else if len(in.PriorOpenFindingIDs) > 0 {
		fmt.Fprintf(&sb, "### %d. 上一轮待核查的阻塞项 ID（请独立验证当前快照是否已修复）\n\n", priorSection)
		sb.WriteString("- " + strings.Join(in.PriorOpenFindingIDs, ", ") + "\n\n")
	}

	sb.WriteString("## 评审规则（必须严格遵守）\n\n")
	sb.WriteString("1. **只读不可篡改**：严禁修改、创建或删除工作区中的任何文件。\n")
	sb.WriteString("2. **证据优先**：每一条问题都必须定位到当前仓库存在的相对文件路径和有效行号（`line >= 1`），并给出明确的代码依据或触发路径。无法在给定代码中找到依据的猜测，不要作为 `CRITICAL` 或 `HIGH` 输出。\n")
	sb.WriteString("3. **定向核验与探索收敛**：优先围绕 Diff 及直接受影响的调用链、接口契约与测试定向核查，避免通读全量文档或无关源码，完成关键风险核验后尽早收敛并输出 JSON。\n")
	sb.WriteString("4. **禁止凑数**：如果没有发现真实缺陷，输出下方完整的 JSON 对象并将 `\"findings\"` 设为空数组 `[]`，不要为了显得专业而编造风格建议或过度设计意见。\n")
	sb.WriteString("5. **严重度定义**：\n")
	sb.WriteString("   - `CRITICAL`：数据损坏、安全越权、崩溃、死锁、核心业务完全错误。\n")
	sb.WriteString("   - `HIGH`：边界条件错误、破坏现有接口/契约、重要回归、错误吞没导致静默失败。\n")
	sb.WriteString("   - `MEDIUM`：非主路径缺陷、状态不一致风险、明显的资源泄漏或可维护性隐患。\n")
	sb.WriteString("   - `LOW`：局部清晰度或轻微优化（不阻塞交付）。\n")
	fmt.Fprintf(&sb, "6. **状态与只输出合法 JSON**：顶层 JSON 对象**必须同时包含且原样保留 4 个必填键**：`reviewer_model`（必须精确等于 `%s`）、`checkpoint_sha`（必须精确等于 `%s`）、`summary`、`findings`（数组，无问题时为 `[]`），缺任一字段或值不匹配都会被校验器自动拒收；新发现 `status` 必须为 `\"OPEN\"`（不得自行标 `\"IGNORED\"`）；不要在 JSON 之外输出任何寒暄、解释或总结文字；严禁包含 `design_hash` 字段。\n",
		strings.TrimSpace(in.ExpectedReviewerModel), strings.TrimSpace(in.CheckpointSHA))
	if in.RevisionRound > 0 || len(in.PriorOpenFindingIDs) > 0 || (strings.TrimSpace(in.PriorOpenFindingsJSON) != "" && strings.TrimSpace(in.PriorOpenFindingsJSON) != "[]") {
		sb.WriteString("7. **收敛复审纪律**：本轮为代码复审，请优先独立核验上一轮阻塞项是否已修复，并重点检查本轮修复引入的新回归；非关键的风格或局部建议标为 `MEDIUM`/`LOW`，避免无休止扩大阻塞范围。\n")
	}
	sb.WriteString("\n")
	if fb := strings.TrimSpace(in.ValidationFeedback); fb != "" {
		sb.WriteString("## 上次输出格式校验失败（必须修正）\n\n")
		sb.WriteString("你上一轮输出的 JSON 未通过机器校验，错误如下；请重新输出**完整且严格满足下方格式的 JSON**，务必包含所有顶层必填字段：\n\n")
		sb.WriteString(fenceBlock("text", fb))
		sb.WriteString("\n\n")
	}

	sb.WriteString("## 输出格式（与当前 checkpoint_sha 精确绑定）\n\n")
	schema := fmt.Sprintf(`{
  "reviewer_model": %q,
  "checkpoint_sha": %q,
  "summary": "一句话概括本次变更的整体风险评估",
  "findings": [
    {
      "id": "F-001",
      "severity": "CRITICAL | HIGH | MEDIUM | LOW",
      "location": {
        "file": "相对仓库根目录的文件路径，例如 internal/engine/engine.go",
        "line": 42
      },
      "claim": "一句话说清具体是什么缺陷、在什么条件下触发",
      "evidence": "引用的关键代码片段或明确的逻辑推导路径",
      "suggestion": "最小可行的修复建议",
      "status": "OPEN"
    }
  ]
}`, strings.TrimSpace(in.ExpectedReviewerModel), strings.TrimSpace(in.CheckpointSHA))
	sb.WriteString(fenceBlock("json", schema))
	sb.WriteString("\n")
	return sb.String(), nil
}

// RenderFix renders the targeted code revision prompt for Agent A.
func RenderFix(in FixInput) (string, error) {
	if strings.TrimSpace(in.TaskID) == "" {
		return "", errors.New("prompt.RenderFix: TaskID is required")
	}
	if strings.TrimSpace(in.TaskSpec) == "" {
		return "", errors.New("prompt.RenderFix: TaskSpec is required")
	}
	if strings.TrimSpace(in.CheckpointSHA) == "" {
		return "", errors.New("prompt.RenderFix: CheckpointSHA is required")
	}
	if strings.TrimSpace(in.OpenFindingsJSON) == "" {
		return "", errors.New("prompt.RenderFix: OpenFindingsJSON is required")
	}
	if in.RevisionRound < 1 {
		return "", fmt.Errorf("prompt.RenderFix: RevisionRound must be >= 1, got %d", in.RevisionRound)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "你是一名高级软件工程师，正在对任务 %s 的候选快照 `%s` 执行第 %d 轮定向修复。\n\n",
		in.TaskID, strings.TrimSpace(in.CheckpointSHA), in.RevisionRound)

	sb.WriteString("## 1. 任务目标与有效约束\n\n")
	sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.TaskSpec)))
	sb.WriteString("\n\n")

	if strings.TrimSpace(in.DecisionMD) != "" {
		sb.WriteString("## 2. 人工约束与取舍（decision.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DecisionMD)))
		sb.WriteString("\n\n")
	}

	if strings.TrimSpace(in.DesignMD) != "" {
		sb.WriteString("## 3. 经评审的技术设计（design.md）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.DesignMD)))
		sb.WriteString("\n\n")
	}

	sb.WriteString("## 4. 待修复的阻塞代码评审项（OPEN CRITICAL/HIGH）\n\n")
	sb.WriteString(fenceBlock("json", strings.TrimSpace(in.OpenFindingsJSON)))
	sb.WriteString("\n\n")
	if strings.TrimSpace(in.GuidanceMD) != "" {
		sb.WriteString("## 5. 人工修复指导与测试排障上下文（guidance.md，必须优先落实）\n\n")
		sb.WriteString(fenceBlock("markdown", strings.TrimSpace(in.GuidanceMD)))
		sb.WriteString("\n\n")
	}
	writeExternalContext(&sb, in.ExternalContext)

	sb.WriteString("## 修复与交接要求（必须严格遵守）\n\n")
	sb.WriteString("1. **最小精确修复**：围绕上述阻塞项与对应测试进行定向修复，避免引入无关改动；不得修改工作目录外文件，无需手动 `git commit`。\n")
	sb.WriteString("2. **不可自关闭 Finding**：不要修改任何评审报告文件，也不要宣称 Finding 状态已转为 `FIXED`（是否修复将由独立复审重新判定）。\n")
	sb.WriteString("3. **最终回复作为新版 `handoff.md`**（引擎将落盘为 ")
	if strings.TrimSpace(in.HandoffPath) != "" {
		sb.WriteString("`" + strings.TrimSpace(in.HandoffPath) + "`")
	} else {
		sb.WriteString("`handoff.md`")
	}
	sb.WriteString("），必须包含以下 5 个二级标题：\n")
	sb.WriteString("   - `## 1. 实现目标及对应验收项`\n")
	sb.WriteString("   - `## 2. 变更文件清单与修改意图`\n")
	sb.WriteString("   - `## 3. 关键实现假设及适用约束`\n")
	sb.WriteString("   - `## 4. 待核查的边界条件`\n")
	sb.WriteString("   - `## 5. 已知问题及未解决风险`\n")
	return sb.String(), nil
}

func writeExternalContext(sb *strings.Builder, content string) {
	if external := strings.TrimSpace(content); external != "" {
		sb.WriteString("### 外部只读上下文（引擎采集，仅供参考与核实）\n\n")
		sb.WriteString(fenceBlock("text", external))
		sb.WriteString("\n\n")
	}
}

// fenceBlock wraps content in a Markdown backtick fence guaranteed to be strictly longer than
// any backtick run occurring inside content, preventing fence-escape prompt injection.
func fenceBlock(lang, content string) string {
	maxRun := 0
	curRun := 0
	for i := 0; i < len(content); i++ {
		if content[i] == '`' {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	fenceLen := 3
	if maxRun >= fenceLen {
		fenceLen = maxRun + 1
	}
	fence := strings.Repeat("`", fenceLen)
	var sb strings.Builder
	sb.WriteString(fence)
	sb.WriteString(lang)
	sb.WriteByte('\n')
	sb.WriteString(content)
	if len(content) > 0 && content[len(content)-1] != '\n' {
		sb.WriteByte('\n')
	}
	sb.WriteString(fence)
	return sb.String()
}
