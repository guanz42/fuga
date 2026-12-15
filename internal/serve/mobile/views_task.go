package mobile

import (
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"

	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const TasksPerListPage = 6

// BuildProgressCardDoc builds the four-zone live-updated task progress card.
func BuildProgressCardDoc(n serve.Notification, actionNote string) CardDoc {
	title := cardTitle(n)
	doc := CardDoc{
		Kind:     CardKindProgress,
		Tone:     cardTone(n),
		Title:    title,
		Subtitle: cardSubtitle(n),
		Badges:   dualAxisBadges(n),
		Verdict:  progressVerdict(n),
		Metrics:  buildTaskMetrics(n),
		Timeline: buildTimelineSteps(n.StageTimeline),
	}

	if n.ActivityPulse != nil && n.TaskStatus == state.TaskRunning {
		p := n.ActivityPulse
		pulse := fmt.Sprintf("实时脉搏：%s · 已运行 %s", p.Activity, formatDurationSec(p.ElapsedSec))
		if p.ToolCalls > 0 {
			pulse += fmt.Sprintf(" · 工具调用 %d 次", p.ToolCalls)
		}
		doc.PulseLine = pulse
	}

	if diag := formatDiagnosticBlock(n); diag != "" {
		doc.Sections = append(doc.Sections, CardSection{Heading: "诊断与动态", Markdown: diag})
	}
	if n.DiffStat != nil {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "候选变更概览",
			Markdown: formatDiffStatLine(n),
		})
	}
	if n.DeliveryBranch != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "本地提交凭证",
			Markdown: fmt.Sprintf("分支 `%s` · 提交 `%s`（仅写本地，未执行 push）\n本机核对：`git show --stat %s`", n.DeliveryBranch, shortSHA(n.DeliveryCommitSHA, 12), shortSHA(n.DeliveryCommitSHA, 12)),
		})
	}
	if modelBlock := formatModelDetails(n); modelBlock != "" {
		doc.Collapsibles = append(doc.Collapsibles, CollapsibleBlock{
			Title:    "声部模型与事件详情",
			Markdown: modelBlock,
		})
	}

	if note := strings.TrimSpace(actionNote); note != "" {
		doc.Footer = note
	} else {
		doc.Footer = buildAuditFooter(n)
		if n.TaskID != "" && n.TaskStatus == state.TaskRunning && n.CanCancel && !n.Stale {
			doc.Actions = append(doc.Actions, ActionGroup{
				Buttons: []ButtonSpec{buildCancelButton(n)},
			})
		}
	}
	doc.FooterLinks = buildEvidenceLinks(n)
	return doc
}

// BuildTaskCardDoc builds the four-zone commercial alert, detail, or delivery sign-off card.
func BuildTaskCardDoc(n serve.Notification, actionNote string, detail *serve.TaskDetail, page int, more bool) CardDoc {
	kind := CardKindAlert
	if detail != nil {
		kind = CardKindDetail
	} else if n.TaskStatus == state.TaskCompleted || n.DeliveryBranch != "" {
		kind = CardKindDelivery
	}
	doc := CardDoc{
		Kind:     kind,
		Tone:     cardTone(n),
		Title:    cardTitle(n),
		Subtitle: cardSubtitle(n),
		Badges:   dualAxisBadges(n),
		Verdict:  taskVerdict(n),
		Metrics:  buildTaskMetrics(n),
		Timeline: buildTimelineSteps(n.StageTimeline),
	}

	if diag := formatDiagnosticBlock(n); diag != "" {
		doc.Sections = append(doc.Sections, CardSection{Heading: "状态说明", Markdown: diag})
	}

	if n.DeliveryBranch != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "本地提交凭证",
			Markdown: fmt.Sprintf("分支 `%s` · 提交 `%s`（仅写本地，未执行 push）\n本机核对：`git show --stat %s`", n.DeliveryBranch, shortSHA(n.DeliveryCommitSHA, 12), shortSHA(n.DeliveryCommitSHA, 12)),
		})
	}

	if n.DiffStat != nil {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "变更统计",
			Markdown: formatDiffStatLine(n),
		})
	}

	if strings.TrimSpace(n.DesignReviewSummary) != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "设计评审结论",
			Markdown: truncateRunes(n.DesignReviewSummary, 400),
		})
	}

	if strings.TrimSpace(n.DesignPreview) != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "设计方案要点",
			Markdown: truncateRunesPreserveNewlines(n.DesignPreview, 650),
		})
	}

	if len(n.Blocking) > 0 {
		items := make([]BulletItem, 0, len(n.Blocking))
		for _, it := range n.Blocking {
			title := fmt.Sprintf("[%s] %s", presentation.SeverityLabel(it.Severity), it.FindingID)
			if it.Location != "" {
				title += " · " + it.Location
			}
			items = append(items, BulletItem{
				Title:    title,
				Subtitle: fmt.Sprintf("%s（%s · 尝试 %s）", truncateRunes(it.Claim, 160), presentation.StageLabel(it.Stage), it.AttemptID),
				Badge:    &StatusBadge{Label: presentation.SeverityLabel(it.Severity), Tone: ToneFailed},
			})
		}
		doc.Sections = append(doc.Sections, CardSection{
			Heading: fmt.Sprintf("待处置阻塞项（%d）", len(n.Blocking)),
			Items:   items,
		})
	}

	if n.QualityStatus == state.QualityAcceptedWithRisks && len(n.IgnoredFindings) > 0 {
		var lines []string
		for _, ig := range n.IgnoredFindings {
			lines = append(lines, fmt.Sprintf("- `%s`（%s）：%s", ig.FindingID, presentation.StageLabel(ig.Stage), truncateRunes(ig.Reason, 120)))
		}
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  fmt.Sprintf("已接受的风险项（%d）", len(n.IgnoredFindings)),
			Markdown: strings.Join(lines, "\n"),
		})
	}

	if modelBlock := formatModelDetails(n); modelBlock != "" {
		doc.Collapsibles = append(doc.Collapsibles, CollapsibleBlock{
			Title:    "声部模型与审计信息",
			Markdown: modelBlock,
		})
	}

	if note := strings.TrimSpace(actionNote); note != "" {
		doc.Footer = note
		doc.FooterLinks = buildEvidenceLinks(n)
		return doc
	}

	doc.Footer = buildAuditFooter(n)
	doc.FooterLinks = buildEvidenceLinks(n)
	if !n.Stale {
		attachTaskControls(&doc, n, detail, page, more)
	}
	if detail != nil && !more {
		appendTaskMenuNavigation(&doc, n.TaskID, page)
	}
	return doc
}

// BuildTaskListCardDoc renders a paginated, triage-first mobile task list with quick status filters.
func BuildTaskListCardDoc(tasks []serve.TaskSummary, page int, filter string) CardDoc {
	filter = normalizeTaskListFilter(filter)
	if len(tasks) == 0 {
		return CardDoc{
			Kind:    CardKindList,
			Tone:    ToneNeutral,
			Title:   "任务列表",
			Verdict: "当前暂无任务。点「新建任务」或在单仓库直接发送需求即可开始。",
		}
	}

	var awaiting, running, done int
	var filtered []serve.TaskSummary
	for _, t := range tasks {
		if !t.Corrupt {
			switch t.TaskStatus {
			case state.TaskWaitingUser:
				awaiting++
			case state.TaskRunning:
				running++
			case state.TaskCompleted, state.TaskFailed:
				done++
			}
		}
		if matchesTaskListFilter(t, filter) {
			filtered = append(filtered, t)
		}
	}

	filterRow := ActionGroup{
		Buttons: []ButtonSpec{
			taskFilterButton(fmt.Sprintf("全部 (%d)", len(tasks)), "all", filter),
			taskFilterButton(fmt.Sprintf("待决策 (%d)", awaiting), "waiting", filter),
			taskFilterButton(fmt.Sprintf("运行中 (%d)", running), "running", filter),
			taskFilterButton(fmt.Sprintf("已结束 (%d)", done), "done", filter),
		},
	}

	if len(filtered) == 0 {
		return CardDoc{
			Kind:     CardKindList,
			Tone:     ToneNeutral,
			Title:    "任务列表",
			Subtitle: fmt.Sprintf("筛选：%s · 共 %d 个任务", taskListFilterLabel(filter), len(tasks)),
			Verdict:  "当前筛选下暂无任务，可切换上方分组查看。",
			Actions:  []ActionGroup{filterRow},
		}
	}

	lastPage := (len(filtered) - 1) / TasksPerListPage
	page = min(max(page, 0), lastPage)
	start := page * TasksPerListPage
	end := min(start+TasksPerListPage, len(filtered))

	items := make([]BulletItem, 0, end-start)
	for _, task := range filtered[start:end] {
		if task.Corrupt {
			items = append(items, BulletItem{
				Title:    task.TaskID,
				Subtitle: "状态文件无法读取，请在主机核对。",
				Badge:    &StatusBadge{Label: "状态异常", Tone: ToneFailed},
			})
			continue
		}
		name := task.TaskID
		if task.Title != "" {
			name = truncateRunes(task.Title, 56)
		}
		if task.Discussion != nil {
			id := strings.TrimPrefix(task.TaskID, "disc-")
			items = append(items, BulletItem{
				Title:    name,
				Subtitle: fmt.Sprintf("需求讨论 · %s · %s", presentation.DiscussionPhaseLabel(task.Discussion.Phase), task.TaskID),
				Badge:    &StatusBadge{Label: "需求讨论", Tone: ToneAwaitingDecision},
				Action: &ButtonSpec{
					Label: "查看讨论",
					Style: "default",
					Payload: ActionPayload{
						Action: "discussion_inspect",
						Params: map[string]string{
							"discussion_id": id,
							"menu_page":     strconv.Itoa(page),
							"menu_filter":   filter,
						},
					},
				},
			})
			continue
		}
		sub := fmt.Sprintf("%s · %s · 质量：%s", presentation.TaskStatusLabel(task.TaskStatus), presentation.StageLabel(task.CurrentStage), presentation.QualityStatusLabel(task.QualityStatus))
		if task.Title != "" {
			sub += " · " + task.TaskID
		}
		items = append(items, BulletItem{
			Title:    name,
			Subtitle: sub,
			Badge:    &StatusBadge{Label: presentation.TaskStatusLabel(task.TaskStatus), Tone: taskStatusTone(task.TaskStatus, task.QualityStatus)},
			Action: &ButtonSpec{
				Label: "打开",
				Style: "default",
				Payload: ActionPayload{
					Action: "task_open",
					Params: map[string]string{
						"task_id":     task.TaskID,
						"menu_page":   strconv.Itoa(page),
						"menu_filter": filter,
					},
				},
			},
		})
	}

	doc := CardDoc{
		Kind:     CardKindList,
		Tone:     ToneNeutral,
		Title:    "任务列表",
		Subtitle: fmt.Sprintf("%s · %d/%d 页（共 %d 项）", taskListFilterLabel(filter), page+1, lastPage+1, len(filtered)),
		Verdict:  fmt.Sprintf("待决策 %d 个 · 运行中 %d 个 · 已结束 %d 个", awaiting, running, done),
		Sections: []CardSection{{Items: items}},
		Actions:  []ActionGroup{filterRow},
	}
	var nav []ButtonSpec
	if page > 0 {
		nav = append(nav, taskListFilteredButton("上一页", page-1, filter))
	}
	if page < lastPage {
		nav = append(nav, taskListFilteredButton("下一页", page+1, filter))
	}
	if len(nav) > 0 {
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: nav})
	}
	return doc
}

func normalizeTaskListFilter(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "waiting", "running", "done":
		return strings.ToLower(strings.TrimSpace(f))
	default:
		return "all"
	}
}

func matchesTaskListFilter(t serve.TaskSummary, filter string) bool {
	switch filter {
	case "waiting":
		return !t.Corrupt && t.TaskStatus == state.TaskWaitingUser
	case "running":
		return !t.Corrupt && t.TaskStatus == state.TaskRunning
	case "done":
		return !t.Corrupt && (t.TaskStatus == state.TaskCompleted || t.TaskStatus == state.TaskFailed)
	default:
		return true
	}
}

func taskListFilterLabel(filter string) string {
	switch filter {
	case "waiting":
		return "待你决策"
	case "running":
		return "运行中"
	case "done":
		return "已结束"
	default:
		return "全部任务"
	}
}

func taskFilterButton(label, target, current string) ButtonSpec {
	style := "default"
	if target == current {
		style = "primary"
	}
	return ButtonSpec{
		Label: label,
		Style: style,
		Payload: ActionPayload{
			Action: "task_list",
			Params: map[string]string{"menu_page": "0", "menu_filter": target},
		},
	}
}

func taskListFilteredButton(label string, page int, filter string) ButtonSpec {
	return ButtonSpec{
		Label: label,
		Style: "default",
		Payload: ActionPayload{
			Action: "task_list",
			Params: map[string]string{"menu_page": strconv.Itoa(page), "menu_filter": normalizeTaskListFilter(filter)},
		},
	}
}

// BuildCreateTaskCardDoc builds the progressive-disclosure quick-create task form.
// By default only the 3 essential fields are shown; tapping "展开高级选项" reveals optional overrides.
func BuildCreateTaskCardDoc(aliases []string, action string, advanced bool) CardDoc {
	repoOpts := make([]SelectOption, 0, len(aliases))
	for _, a := range aliases {
		repoOpts = append(repoOpts, SelectOption{Label: a, Value: a})
	}
	initialRepo := ""
	if len(aliases) == 1 {
		initialRepo = aliases[0]
	}
	fields := []FormField{
		{
			Name: "repo_alias", Kind: "select", Label: "目标仓库", Placeholder: "选择目标仓库",
			Initial: initialRepo, Required: true, Options: repoOpts,
		},
		{
			Name: "mode", Kind: "select", Label: "流程模板", Placeholder: "选择流程模板",
			Initial: "feature", Required: true,
			Options: []SelectOption{
				{Label: "功能开发", Value: "feature"},
				{Label: "功能开发（含设计评审）", Value: "feature_design"},
				{Label: "功能开发（设计评审后暂停确认）", Value: "feature_design_pause"},
				{Label: "缺陷修复", Value: "bug"},
			},
		},
		{
			Name: "goal", Kind: "multiline", Label: "任务目标",
			Placeholder: "描述目标与验收条件（支持语音转文字）", Required: true, MaxLength: 2000,
		},
	}
	verdict := "只需 3 项即可立即启动；基线、验证命令与涉及路径自动继承仓库默认配置。"
	toggleLabel := "展开高级选项（基线 / 验证命令 / 涉及路径）"
	toggleTarget := "1"
	if advanced {
		verdict = "高级选项已展开；所有可选项留空仍将继承仓库默认值。"
		toggleLabel = "收起高级选项"
		toggleTarget = "0"
		fields = append(fields,
			FormField{Name: "title", Kind: "text", Label: "任务标题（可选）", Placeholder: "留空自动取目标首行"},
			FormField{Name: "base_ref", Kind: "text", Label: "基线引用（可选）", Placeholder: "留空默认 HEAD（分支或完整 SHA）"},
			FormField{Name: "test_cmd", Kind: "text", Label: "验证命令（可选）", Placeholder: "留空使用仓库默认验证命令"},
			FormField{Name: "target_files", Kind: "text", Label: "涉及路径（可选）", Placeholder: "如 internal/serve/**（留空走全局规则）"},
		)
	}
	return CardDoc{
		Kind:    CardKindCreate,
		Tone:    ToneAwaitingDecision,
		Title:   "快速创建任务",
		Badges:  []StatusBadge{{Label: "直接启动", Tone: ToneRunning}},
		Verdict: verdict,
		Form: &FormSpec{
			Name:         "fuga_create_form",
			SubmitLabel:  "创建并启动",
			SubmitStyle:  "primary",
			SubmitAction: ActionPayload{Action: action},
			Fields:       fields,
		},
		Actions: []ActionGroup{{
			Buttons: []ButtonSpec{{
				Label: toggleLabel,
				Style: "default",
				Payload: ActionPayload{
					Action: "create_form_toggle",
					Params: map[string]string{"submit_action": action, "advanced": toggleTarget},
				},
			}},
		}},
	}
}

// BuildResultCardDoc builds a clean single-outcome notice card.
func BuildResultCardDoc(title string, tone SemanticTone, verdict, detail, footer string) CardDoc {
	doc := CardDoc{
		Kind:    CardKindResult,
		Tone:    tone,
		Title:   title,
		Verdict: verdict,
		Footer:  footer,
	}
	if strings.TrimSpace(detail) != "" {
		doc.Sections = append(doc.Sections, CardSection{Markdown: detail})
	}
	return doc
}

// BuildPreviewCardDoc builds a read-only document preview chunk card.
func BuildPreviewCardDoc(title, markdown, footer string) CardDoc {
	return CardDoc{
		Kind:     CardKindPreview,
		Tone:     ToneNeutral,
		Title:    title,
		Sections: []CardSection{{Markdown: markdown}},
		Footer:   footer,
	}
}

func attachTaskControls(doc *CardDoc, n serve.Notification, detail *serve.TaskDetail, page int, more bool) {
	if n.TaskID == "" {
		return
	}
	baseParams := func(extra ...string) map[string]string {
		m := map[string]string{
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
			"menu_page":      strconv.Itoa(page),
		}
		for i := 0; i+1 < len(extra); i += 2 {
			m[extra[i]] = extra[i+1]
		}
		return m
	}

	idle := n.ProcessState == "" || n.ProcessState == state.ProcessIdle
	resume := n.TaskStatus == state.TaskWaitingUser || n.TaskStatus == state.TaskFailed
	if detail != nil {
		idle = idle && !detail.ActiveJob
		resume = !detail.ActiveJob && (resume || n.TaskStatus == state.TaskRunning && !n.CanCancel)
	}
	blocked := idle && n.TaskStatus != state.TaskRunning && len(n.Blocking) > 0
	deliver := idle && !blocked && n.CandidateAvailable && n.TaskStatus == state.TaskCompleted &&
		(n.QualityStatus == state.QualityPassed || n.QualityStatus == state.QualityAcceptedWithRisks)
	customCommit := deliver && n.DeliveryBranch == ""
	forceOnly := idle && n.TaskStatus != state.TaskRunning && !deliver && n.CandidateAvailable

	if more {
		if resume && detail != nil {
			stageOpts := []SelectOption{{Label: "自动选择起始阶段", Value: "auto"}}
			for _, stg := range detail.State.RequiredStages() {
				stageOpts = append(stageOpts, SelectOption{Label: presentation.StageLabel(stg), Value: stg})
			}
			doc.Form = &FormSpec{
				Name:         "fuga_task_resume",
				SubmitLabel:  "按设置恢复",
				SubmitStyle:  "primary",
				SubmitAction: ActionPayload{Action: "resume", Params: baseParams()},
				Confirm:      &ConfirmSpec{Title: "确认按设置恢复？", Text: "将按所选阶段与模型设置重新启动任务。"},
				Fields: []FormField{
					{Name: "from_stage", Kind: "select", Label: "起始阶段", Initial: "auto", Options: stageOpts},
					{
						Name: "rebind_models", Kind: "select", Label: "模型设置", Initial: "false",
						Options: []SelectOption{
							{Label: "沿用已绑定模型", Value: "false"},
							{Label: "重新准入并重绑模型", Value: "true"},
						},
					},
				},
			}
		} else if customCommit {
			doc.Form = &FormSpec{
				Name:         "fuga_task_commit",
				SubmitLabel:  "执行本地提交",
				SubmitStyle:  "primary",
				SubmitAction: ActionPayload{Action: "commit_local", Params: baseParams()},
				Confirm:      &ConfirmSpec{Title: "确认执行本地提交？", Text: "仅写入原仓库本地分支，绝不执行 git push。"},
				Fields: []FormField{
					{
						Name: "mode", Kind: "select", Label: "提交方式", Initial: "merge",
						Options: []SelectOption{
							{Label: "合入当前分支", Value: "merge"},
							{Label: "新建本地分支", Value: "branch"},
						},
					},
					{Name: "branch", Kind: "text", Label: "新分支名（可选）", Placeholder: "新建分支时填写，留空使用 fuga/<task-id>"},
					{Name: "message", Kind: "text", Label: "提交说明（可选）", Placeholder: "留空使用任务标题"},
				},
			}
		}
		if forceOnly {
			doc.Actions = append(doc.Actions, ActionGroup{
				Buttons: []ButtonSpec{{
					Label:   "强制导出候选",
					Style:   "danger",
					Payload: ActionPayload{Action: "export", Params: baseParams("force", "true")},
					Confirm: &ConfirmSpec{Title: "确认强制导出候选？", Text: "将重建并校验候选补丁，交付报告会如实记录当前质量结论。"},
				}},
			})
		}
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{
				{Label: "返回任务详情", Style: "default", Payload: ActionPayload{Action: "task_open", Params: baseParams()}},
				taskListButton("返回任务列表", page),
			},
		})
		return
	}

	switch {
	case n.CanCancel:
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{buildCancelButton(n)}})
	case blocked:
		doc.Form = buildIgnoreBlockingForm(n, baseParams())
	case resume && idle && n.IsDesignConfirm:
		row := []ButtonSpec{
			{
				Label:   "确认设计并进入开发",
				Style:   "primary",
				Payload: ActionPayload{Action: "resume", Params: baseParams()},
			},
		}
		if n.DesignChat {
			row = append(row, ButtonSpec{
				Label:   "讨论这版设计",
				Style:   "default",
				Payload: ActionPayload{Action: "design_chat_start", Params: baseParams()},
			})
		}
		if isAbsoluteURL(n.ConsoleEvidenceURL) {
			row = append(row, ButtonSpec{Label: "审阅完整设计 ↗", Style: "default", URL: n.ConsoleEvidenceURL})
		} else {
			row = append(row, ButtonSpec{
				Label:   "查看完整设计稿",
				Style:   "default",
				Payload: ActionPayload{Action: "preview", Params: baseParams("kind", "design")},
			})
		}
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: row})
		if !n.DesignChat {
			doc.Form = buildDesignFeedbackForm(n, baseParams())
		}
	case resume:
		label := "恢复任务"
		if n.TaskStatus == state.TaskRunning || !idle {
			label = "检查并恢复"
		}
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{{
				Label:   label,
				Style:   "primary",
				Payload: ActionPayload{Action: "resume", Params: baseParams()},
			}},
		})
	case deliver:
		var row []ButtonSpec
		if customCommit {
			row = append(row,
				ButtonSpec{
					Label:   "本地合并提交",
					Style:   "primary",
					Payload: ActionPayload{Action: "commit_local", Params: baseParams("mode", "merge")},
					Confirm: &ConfirmSpec{
						Title: "确认本地合并提交？",
						Text:  "将已校验补丁合入原仓库当前本地分支并执行 git commit（绝不执行 push）。",
					},
				},
				ButtonSpec{
					Label:   "新建本地分支",
					Style:   "default",
					Payload: ActionPayload{Action: "commit_local", Params: baseParams("mode", "branch")},
					Confirm: &ConfirmSpec{
						Title: "确认新建本地分支？",
						Text:  "将在原仓库创建本地分支 fuga/" + n.TaskID + " 并提交（绝不执行 push）。",
					},
				},
			)
		}
		row = append(row, ButtonSpec{
			Label:   "导出补丁",
			Style:   "default",
			Payload: ActionPayload{Action: "export", Params: baseParams("force", "false")},
		})
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: row})
	}

	var secondary []ButtonSpec
	if isAbsoluteURL(n.ConsoleDiffURL) && (n.CandidateAvailable || n.TaskStatus == state.TaskCompleted) {
		secondary = append(secondary, ButtonSpec{Label: "审阅完整 Diff ↗", Style: "default", URL: n.ConsoleDiffURL})
	}
	if n.HasDesign && !n.IsDesignConfirm {
		secondary = append(secondary, ButtonSpec{
			Label:   "设计稿",
			Style:   "default",
			Payload: ActionPayload{Action: "preview", Params: baseParams("kind", "design")},
		})
	}
	if resume || customCommit || forceOnly {
		secondary = append(secondary, ButtonSpec{
			Label:   "更多操作",
			Style:   "default",
			Payload: ActionPayload{Action: "task_more", Params: baseParams()},
		})
	}
	if len(secondary) > 0 {
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: secondary})
	}
}

func buildIgnoreBlockingForm(n serve.Notification, params map[string]string) *FormSpec {
	opts := make([]SelectOption, 0, len(n.Blocking))
	for _, it := range n.Blocking {
		label := fmt.Sprintf("[%s] %s（%s）: %s",
			presentation.SeverityLabel(it.Severity), it.FindingID, it.AttemptID, truncateRunes(it.Claim, 36))
		opts = append(opts, SelectOption{Label: label, Value: it.AttemptID + "|" + it.FindingID})
	}
	initial := ""
	if len(n.Blocking) == 1 {
		initial = n.Blocking[0].AttemptID + "|" + n.Blocking[0].FindingID
	}
	p := maps.Clone(params)
	return &FormSpec{
		Name:         "fuga_ignore_form",
		SubmitLabel:  "忽略所选阻塞项",
		SubmitStyle:  "default",
		SubmitAction: ActionPayload{Action: "ignore", Params: p},
		Confirm:      &ConfirmSpec{Title: "确认忽略所选评审项？", Text: "该操作会记录忽略理由，并使质量结论记为「带风险接受」。"},
		Fields: []FormField{
			{Name: "finding_target", Kind: "select", Label: "待处置阻塞项", Placeholder: "选择要忽略的阻塞项", Initial: initial, Required: true, Options: opts},
			{
				Name: "reason_preset", Kind: "select", Label: "快捷原因（可选）", Placeholder: "选择预设原因或在下方自定义填写",
				Options: []SelectOption{
					{Label: "自定义原因（使用下方输入）", Value: ""},
					{Label: "已人工核实为误报", Value: "已人工核实为误报"},
					{Label: "已知技术债，记录后延期处理", Value: "已知技术债，记录后延期处理"},
					{Label: "架构权衡后明确接受该风险", Value: "架构权衡后明确接受该风险"},
				},
			},
			{Name: "reason", Kind: "text", Label: "补充说明", Placeholder: "填写忽略原因（选了快捷原因时可留空或补充细节）"},
		},
	}
}

func buildDesignFeedbackForm(n serve.Notification, params map[string]string) *FormSpec {
	p := maps.Clone(params)
	return &FormSpec{
		Name:         "fuga_design_feedback_form",
		SubmitLabel:  "提交意见并重写设计",
		SubmitStyle:  "default",
		SubmitAction: ActionPayload{Action: "design_feedback", Params: p},
		Confirm:      &ConfirmSpec{Title: "确认提交设计意见？", Text: "将写入 decision.md 并重新执行设计与评审。"},
		Fields: []FormField{
			{Name: "feedback", Kind: "multiline", Label: "设计修改意见", Placeholder: "输入架构/契约调整意见", Required: true, MaxLength: 1500},
		},
	}
}

func buildCancelButton(n serve.Notification) ButtonSpec {
	return ButtonSpec{
		Label: "中止任务",
		Style: "danger",
		Payload: ActionPayload{
			Action: "cancel",
			Params: map[string]string{
				"task_id":        n.TaskID,
				"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
			},
		},
		Confirm: &ConfirmSpec{
			Title: "确认中止正在运行的任务？",
			Text:  "将安全停止当前阶段子进程组并暂停任务，后续可随时恢复。",
		},
	}
}

func appendTaskMenuNavigation(doc *CardDoc, taskID string, page int) {
	doc.Actions = append(doc.Actions, ActionGroup{
		Buttons: []ButtonSpec{
			taskListButton("返回任务列表", page),
			{
				Label: "刷新任务",
				Style: "default",
				Payload: ActionPayload{
					Action: "task_open",
					Params: map[string]string{
						"task_id":   taskID,
						"menu_page": strconv.Itoa(page),
					},
				},
			},
		},
	})
}

func taskListButton(label string, page int) ButtonSpec {
	return ButtonSpec{
		Label: label,
		Style: "default",
		Payload: ActionPayload{
			Action: "task_list",
			Params: map[string]string{"menu_page": strconv.Itoa(page)},
		},
	}
}

func cardTitle(n serve.Notification) string {
	if title := strings.TrimSpace(n.TaskTitle); title != "" {
		return truncateRunes(title, 44)
	}
	if n.TaskID != "" {
		return n.TaskID
	}
	return "Fuga 任务更新"
}

func cardSubtitle(n serve.Notification) string {
	var parts []string
	if n.RepoAlias != "" {
		parts = append(parts, n.RepoAlias)
	}
	if n.TaskID != "" {
		parts = append(parts, n.TaskID)
	}
	if n.Stage != "" {
		parts = append(parts, presentation.StageLabel(n.Stage))
	}
	return strings.Join(parts, " · ")
}

func dualAxisBadges(n serve.Notification) []StatusBadge {
	var badges []StatusBadge
	if n.TaskStatus != "" {
		badges = append(badges, StatusBadge{
			Label: presentation.TaskStatusLabel(n.TaskStatus),
			Tone:  taskAxisTone(n),
		})
	}
	if n.QualityStatus != "" {
		badges = append(badges, StatusBadge{
			Label: "质量：" + presentation.QualityStatusLabel(n.QualityStatus),
			Tone:  qualityAxisTone(n.QualityStatus),
		})
	}
	return badges
}

func cardTone(n serve.Notification) SemanticTone {
	if n.TaskStatus == state.TaskFailed || n.QualityStatus == state.QualityFailed || len(n.Blocking) > 0 {
		return ToneFailed
	}
	if n.TaskStatus == state.TaskCompleted {
		if n.QualityStatus == state.QualityAcceptedWithRisks {
			return ToneAcceptedWithRisks
		}
		if n.QualityStatus == state.QualityPassed {
			return TonePassed
		}
		return ToneNeutral
	}
	if n.TaskStatus == state.TaskWaitingUser {
		return ToneAwaitingDecision
	}
	if n.TaskStatus == state.TaskRunning {
		return ToneRunning
	}
	return ToneNeutral
}

func taskAxisTone(n serve.Notification) SemanticTone {
	switch n.TaskStatus {
	case state.TaskFailed:
		return ToneFailed
	case state.TaskCompleted:
		if n.QualityStatus == state.QualityAcceptedWithRisks {
			return ToneAcceptedWithRisks
		}
		return TonePassed
	case state.TaskWaitingUser:
		if len(n.Blocking) > 0 {
			return ToneFailed
		}
		return ToneAwaitingDecision
	case state.TaskRunning:
		return ToneRunning
	default:
		return ToneNeutral
	}
}

func qualityAxisTone(q string) SemanticTone {
	switch q {
	case state.QualityPassed:
		return TonePassed
	case state.QualityAcceptedWithRisks:
		return ToneAcceptedWithRisks
	case state.QualityFailed:
		return ToneFailed
	default:
		return ToneNeutral
	}
}

func taskStatusTone(taskStatus, qualityStatus string) SemanticTone {
	switch taskStatus {
	case state.TaskFailed:
		return ToneFailed
	case state.TaskCompleted:
		if qualityStatus == state.QualityAcceptedWithRisks {
			return ToneAcceptedWithRisks
		}
		return TonePassed
	case state.TaskWaitingUser:
		return ToneAwaitingDecision
	case state.TaskRunning:
		return ToneRunning
	default:
		return ToneNeutral
	}
}

func progressVerdict(n serve.Notification) string {
	switch n.TaskStatus {
	case state.TaskRunning:
		stage := presentation.StageLabel(n.Stage)
		if stage == "" {
			stage = "工作流"
		}
		if n.StageExecutor != "" {
			return fmt.Sprintf("正在执行「%s」（%s），进度卡将原地刷新。", stage, n.StageExecutor)
		}
		return fmt.Sprintf("正在执行「%s」，进度卡将原地刷新。", stage)
	default:
		return taskVerdict(n)
	}
}

func taskVerdict(n serve.Notification) string {
	switch {
	case n.DeliveryBranch != "":
		return fmt.Sprintf("已在本地分支 %s 完成提交（%s），未执行远端推送。", n.DeliveryBranch, shortSHA(n.DeliveryCommitSHA, 12))
	case n.IsDesignConfirm:
		return "设计评审无阻塞项，等待你审阅设计稿并拍板进入开发或提出修改意见。"
	case len(n.Blocking) > 0:
		return fmt.Sprintf("发现 %d 项阻塞评审问题，请逐项核实、忽略并说明理由，或在修改后恢复。", len(n.Blocking))
	case n.TaskStatus == state.TaskCompleted && n.QualityStatus == state.QualityPassed:
		return "当前快照已通过独立评审、本地验证与补丁重建校验。合入方式仍由你决定。"
	case n.TaskStatus == state.TaskCompleted && n.QualityStatus == state.QualityAcceptedWithRisks:
		return "当前快照已通过验证，但包含人工明确接受的风险项（非无风险通过）。合入仍由你决定。"
	case n.TaskStatus == state.TaskFailed:
		if diag := verificationOrReasonText(n); diag != "" {
			return diag
		}
		return "任务执行失败，请先查看诊断与证据再决定恢复策略。"
	case n.TaskStatus == state.TaskWaitingUser:
		if diag := verificationOrReasonText(n); diag != "" {
			return diag
		}
		return "任务已暂停，等待你的下一步指令。"
	default:
		return fmt.Sprintf("当前处于「%s」阶段（事件：%s）。", presentation.StageLabel(n.Stage), presentation.EventLabel(n.Event))
	}
}

func buildTaskMetrics(n serve.Notification) []MetricItem {
	var metrics []MetricItem
	if n.RepoAlias != "" || n.BaseSHA != "" {
		val := n.RepoAlias
		if n.BaseSHA != "" {
			if val != "" {
				val += " @ " + shortSHA(n.BaseSHA, 8)
			} else {
				val = shortSHA(n.BaseSHA, 8)
			}
		}
		metrics = append(metrics, MetricItem{Label: "仓库与基线", Value: val, Monospace: true})
	}

	verText := verificationConclusionText(n.VerificationConclusion, n.VerificationHistorical)
	metrics = append(metrics, MetricItem{Label: "工程验证", Value: verText})

	budgetVal := fmt.Sprintf("调用 %d/%d", n.AgentCallsUsed, n.MaxAgentCalls)
	if n.TokensUsed != nil {
		budgetVal += fmt.Sprintf(" · %s tok", formatCompactInt(*n.TokensUsed))
	} else {
		budgetVal += " · tok unknown"
	}
	if n.CostUSD != nil {
		budgetVal += fmt.Sprintf(" · $%.4f", *n.CostUSD)
	}
	metrics = append(metrics, MetricItem{Label: "预算与用量", Value: budgetVal, Monospace: true})

	revVal := fmt.Sprintf("设计 %d/%d · 代码 %d/%d", n.DesignRevision, n.MaxRevisions, n.CodeRevision, n.MaxRevisions)
	if n.CheckpointSHA != "" {
		revVal += " · " + shortSHA(n.CheckpointSHA, 8)
	}
	metrics = append(metrics, MetricItem{Label: "修订与快照", Value: revVal, Monospace: true})
	return metrics
}

func buildTimelineSteps(items []serve.StageTimelineItem) []TimelineStep {
	if len(items) == 0 {
		return nil
	}
	out := make([]TimelineStep, 0, len(items))
	for _, it := range items {
		dur := ""
		if it.DurationMS > 0 {
			dur = formatDurationMS(it.DurationMS)
		}
		out = append(out, TimelineStep{
			Stage:    it.Stage,
			Label:    presentation.StageLabel(it.Stage),
			Status:   it.Status,
			Executor: it.Executor,
			Duration: dur,
		})
	}
	return out
}

func formatDiffStatLine(n serve.Notification) string {
	if n.DiffStat == nil {
		return ""
	}
	line := fmt.Sprintf("共变更 **%d** 个文件（`+%d` / `-%d`）", n.DiffStat.Files, n.DiffStat.Added, n.DiffStat.Deleted)
	if n.CheckpointSHA != "" {
		line += fmt.Sprintf(" · 快照 `%s`", shortSHA(n.CheckpointSHA, 8))
	}
	return line
}

func formatModelDetails(n serve.Notification) string {
	var lines []string
	if n.DesignModel != "" {
		lines = append(lines, "- 设计声部：`"+n.DesignModel+"`")
	}
	if n.DesignReviewModel != "" {
		lines = append(lines, "- 设计评审：`"+n.DesignReviewModel+"`")
	}
	if n.DevModel != "" {
		lines = append(lines, "- 开发声部：`"+n.DevModel+"`")
	}
	if n.ReviewModel != "" {
		lines = append(lines, "- 代码评审：`"+n.ReviewModel+"`")
	}
	if n.StageExecutor != "" {
		dur := ""
		if n.StageDurationMS > 0 {
			dur = "（耗时 " + formatDurationMS(n.StageDurationMS) + "）"
		}
		lines = append(lines, "- 当前执行："+n.StageExecutor+dur)
	}
	if n.Event != "" {
		lines = append(lines, fmt.Sprintf("- 最新事件：%s · 序号 #%d", presentation.EventLabel(n.Event), n.TransitionSeq))
	}
	if n.ProcessState != "" {
		lines = append(lines, "- 进程状态："+presentation.ProcessStateLabel(n.ProcessState))
	}
	return strings.Join(lines, "\n")
}

// formatDiagnosticBlock enforces ADR-007: verification events only surface the fixed Chinese
// diagnosis and never fall back to raw Summary details.
func formatDiagnosticBlock(n serve.Notification) string {
	diagnosis := verificationOrReasonText(n)
	if n.IsVerificationEvent() {
		return diagnosis
	}
	var parts []string
	if diagnosis != "" {
		parts = append(parts, diagnosis)
	}
	if raw := strings.TrimSpace(n.Summary); raw != "" && raw != diagnosis {
		if diagnosis != "" {
			parts = append(parts, "详情："+truncateRunes(raw, 300))
		} else {
			parts = append(parts, truncateRunes(raw, 300))
		}
	}
	return strings.Join(parts, "\n")
}

func verificationOrReasonText(n serve.Notification) string {
	if n.IsVerificationEvent() {
		return verificationDiagnostic(n)
	}
	return presentation.ReasonText(n.ReasonCode)
}

func verificationDiagnostic(n serve.Notification) string {
	switch n.ReasonCode {
	case state.ReasonVerificationCommandMissing, state.ReasonVerificationWorkspaceChanged,
		state.ReasonVerificationExecutionFailed, state.ReasonVerificationExecutionUnconfirmed,
		state.ReasonVerificationPassed, state.ReasonWorkspaceCheckpointMismatch, state.ReasonTaskCancelled:
		return presentation.ReasonText(n.ReasonCode)
	}
	switch n.Event {
	case "stage_started":
		return "已开始工程验证。"
	case "stage_completed":
		return "工程验证阶段已结束。"
	case "verification_failed":
		return "工程验证未满足通过条件，请查看控制台或本地验证日志。"
	case "verification_tamper":
		return presentation.ReasonText(state.ReasonVerificationWorkspaceChanged)
	case "workspace_dirty":
		return presentation.ReasonText(state.ReasonWorkspaceCheckpointMismatch)
	case "task_cancelled":
		return presentation.ReasonText(state.ReasonTaskCancelled)
	default:
		return "工程验证状态已更新，详细原因请查阅验证证据。"
	}
}

func verificationConclusionText(conclusion serve.VerificationConclusion, historical bool) string {
	switch conclusion {
	case serve.VerificationRunning:
		return "验证进行中"
	case serve.VerificationFailed:
		return "验证未通过"
	case serve.VerificationUnconfirmed:
		return "未确认测试执行"
	case serve.VerificationPassed:
		return "验证通过"
	case serve.VerificationCancelled:
		return "验证已取消"
	default:
		if historical {
			return "暂无该事件验证结论"
		}
		return "暂无当前验证结论"
	}
}

func buildAuditFooter(n serve.Notification) string {
	parts := []string{}
	if n.TaskID != "" {
		parts = append(parts, "任务 "+n.TaskID)
	}
	if n.TransitionSeq > 0 {
		parts = append(parts, fmt.Sprintf("序号 #%d", n.TransitionSeq))
	}
	if !isAbsoluteURL(n.ConsoleURL) && (n.TaskStatus == state.TaskCompleted || (n.CandidateAvailable && n.TaskStatus != state.TaskRunning)) {
		parts = append(parts, "详细证据请在主机任务目录查看")
	}
	return strings.Join(parts, " · ")
}

func buildEvidenceLinks(n serve.Notification) []FooterLink {
	var links []FooterLink
	if isAbsoluteURL(n.ConsoleURL) {
		links = append(links, FooterLink{Label: "打开控制台", URL: n.ConsoleURL})
	}
	if isAbsoluteURL(n.ConsoleDiffURL) && (n.CandidateAvailable || n.TaskStatus == state.TaskCompleted) {
		links = append(links, FooterLink{Label: "查看 Diff", URL: n.ConsoleDiffURL})
	}
	if isAbsoluteURL(n.ConsoleEvidenceURL) {
		links = append(links, FooterLink{Label: "评审与验证日志", URL: n.ConsoleEvidenceURL})
	}
	return links
}

func formatDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	return formatDurationSec(ms / 1000)
}

func formatDurationSec(sec int64) string {
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm%ds", sec/60, sec%60)
}

func formatCompactInt(n int64) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	}
	return strconv.FormatInt(n, 10)
}

func shortSHA(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func truncateRunesPreserveNewlines(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

func isAbsoluteURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}
