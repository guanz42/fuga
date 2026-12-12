package feishu

import (
	"fmt"
	"strconv"
	"strings"

	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const tasksPerMenuPage = 6

func buildTaskListCard(tasks []serve.TaskSummary, page int) map[string]any {
	if len(tasks) == 0 {
		return BuildCreateTaskResultCard("任务列表", "blue", "暂无任务。", "")
	}
	lastPage := (len(tasks) - 1) / tasksPerMenuPage
	page = min(max(page, 0), lastPage)
	body := fmt.Sprintf("共 %d 个任务 · 第 %d/%d 页", len(tasks), page+1, lastPage+1)
	card := BuildCreateTaskResultCard("任务列表", "blue", body, "")
	elements := card["elements"].([]map[string]any)
	start := page * tasksPerMenuPage
	for _, task := range tasks[start:min(start+tasksPerMenuPage, len(tasks))] {
		if task.Corrupt {
			elements = append(elements, taskListRow(task.TaskID+" · 状态无法读取", nil))
			continue
		}
		label := task.TaskID
		if task.Title != "" {
			label = truncateRunes(task.Title, 70) + "（" + task.TaskID + "）"
		}
		if progress := task.Discussion; progress != nil {
			label += " · 需求讨论 · " + presentation.DiscussionPhaseLabel(progress.Phase)
			elements = append(elements, taskListRow(label, discussionInspectButton(strings.TrimPrefix(task.TaskID, "disc-"), page)))
			continue
		}
		label = strings.Join([]string{
			label,
			presentation.TaskStatusLabel(task.TaskStatus),
			presentation.StageLabel(task.CurrentStage),
			presentation.QualityStatusLabel(task.QualityStatus),
		}, " · ")
		button := cardButton("打开任务", map[string]string{
			"fuga_action": "task_open", "task_id": task.TaskID, "menu_page": strconv.Itoa(page),
		})
		elements = append(elements, taskListRow(label, button))
	}
	var nav []map[string]any
	if page > 0 {
		nav = append(nav, taskListButton("上一页", page-1))
	}
	if page < lastPage {
		nav = append(nav, taskListButton("下一页", page+1))
	}
	if len(nav) > 0 {
		elements = append(elements, actionRow(nav...))
	}
	card["elements"] = elements
	return card
}

func discussionInspectButton(id string, page int) map[string]any {
	return cardButton("查看讨论", map[string]string{"fuga_action": "discussion_inspect", "discussion_id": id, "menu_page": strconv.Itoa(page)})
}

func taskListRow(label string, button map[string]any) map[string]any {
	row := map[string]any{"tag": "div", "text": cardText(label)}
	if button != nil {
		row["extra"] = button
	}
	return row
}

func (h *CardActionHandler) handleTaskMenu(act InboundCardAction, eventID, action string) CardActionResult {
	page, err := strconv.Atoi(act.Value["menu_page"])
	if err != nil || page < 0 {
		return toastResult("error", "无效的列表页码")
	}
	var card map[string]any
	switch action {
	case "task_list":
		var pending []serve.TaskSummary
		if h.discussion != nil && act.OpenChatID != "" {
			owner := act.discussionOwner()
			pending = h.discussion.PendingTasks(&owner)
		}
		tasks, err := h.svc.ListTasks()
		if err != nil {
			return toastResult("error", "读取任务列表失败。"+serve.ActionErrorText(err))
		}
		card = buildTaskListCard(serve.MergeTaskStages(tasks, pending), page)
	case "task_open", "task_more":
		detail, err := h.svc.TaskDetail(strings.TrimSpace(act.Value["task_id"]))
		if err != nil {
			return toastResult("error", "读取任务状态失败。"+serve.ActionErrorText(err))
		}
		card = buildTaskMenuCard(detail, h.notificationFromDetail(detail), page, action == "task_more")
		if src := detail.State.DiscussionSource; src != nil && h.discussion != nil && h.discussion.HasRecord(act.discussionOwner(), *src) {
			card["elements"] = append(card["elements"].([]map[string]any), actionRow(discussionInspectButton(src.ID, page)))
		}
	}
	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}
	return CardActionResult{UpdatedCard: card}
}

func buildTaskMenuCard(detail serve.TaskDetail, n serve.Notification, page int, more bool) map[string]any {
	st := detail.State
	body := taskCardMarkdown(n) + "\n进程状态：" + escapeMarkdown(presentation.ProcessStateLabel(st.ProcessState))
	if src := st.DiscussionSource; src != nil {
		body += fmt.Sprintf("\n第一阶段 · 需求讨论已确认 v%d", src.Version)
	}
	card := BuildCreateTaskResultCard(cardHeaderTitle(n), headerColor(n), body, "")
	appendTaskActions(card, n, page, &detail, more)
	if !more {
		addTaskMenuNavigation(card, n.TaskID, page)
	}
	return card
}

// Alerts, callback results and task details share the same action hierarchy.
// Only an explicit task_more reads available stages and exposes advanced forms.
func appendTaskActions(card map[string]any, n serve.Notification, page int, detail *serve.TaskDetail, more bool) {
	if n.TaskID == "" || n.Stale {
		return
	}
	elements := card["elements"].([]map[string]any)
	value := func(action string) map[string]string {
		return map[string]string{
			"fuga_action":    action,
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
			"menu_page":      strconv.Itoa(page),
		}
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
		if resume {
			stages := []map[string]any{cardOption("自动选择起始阶段", "auto")}
			for _, stage := range detail.State.RequiredStages() {
				stages = append(stages, cardOption(presentation.StageLabel(stage), stage))
			}
			elements = append(elements, actionForm("fuga_task_resume", "按设置恢复", "将按所选阶段和模型选项启动任务。", value("resume"),
				cardSelect("from_stage", "起始阶段", "auto", stages...),
				cardSelect("rebind_models", "模型设置", "false", cardOption("沿用已绑定模型", "false"), cardOption("重绑模型", "true"))))
		}
		if customCommit {
			elements = append(elements, actionForm("fuga_task_commit", "本地提交", "将按所选方式在原仓执行本地提交，不会推送远端。", value("commit_local"),
				cardSelect("mode", "提交方式", "merge", cardOption("合入当前分支", "merge"), cardOption("新建本地分支", "branch")),
				cardInput("branch", "新分支名（可选）", "只在新建分支时填写，留空使用默认分支名"),
				cardInput("message", "提交说明（可选）", "留空使用任务标题")))
		}
		if forceOnly {
			force := value("export")
			force["force"] = "true"
			btn := cardButton("强制导出", force)
			btn["type"] = "danger"
			btn["confirm"] = cardConfirm("确认强制导出候选？", "将重建并校验候选补丁，交付报告会记录实际质量结论。")
			elements = append(elements, actionRow(btn))
		}
		elements = append(elements, actionRow(cardButton("返回任务详情", value("task_open")), taskListButton("返回任务列表", page)))
	} else {
		switch {
		case n.CanCancel:
			elements = append(elements, actionRow(buildCancelButton(n)))
		case blocked:
			elements = append(elements, buildIgnoreBlockingForm(n, value("ignore")))
		case resume && idle && n.IsDesignConfirm:
			approve := cardButton("确认设计并进入开发", value("resume"))
			approve["type"] = "primary"
			preview := value("preview")
			preview["kind"] = "design"
			elements = append(elements, actionRow(approve, cardButton("查看完整设计稿", preview)), designFeedbackControl(n, value("design_feedback")))
		case resume:
			label := "恢复任务"
			if n.TaskStatus == state.TaskRunning || !idle {
				label = "检查并恢复"
			}
			btn := cardButton(label, value("resume"))
			btn["type"] = "primary"
			elements = append(elements, actionRow(btn))
		case deliver:
			var actions []map[string]any
			if customCommit {
				merge, branch := value("commit_local"), value("commit_local")
				merge["mode"], branch["mode"] = "merge", "branch"
				commit := cardButton("本地合并提交", merge)
				commit["type"] = "primary"
				commit["confirm"] = cardConfirm("确认本地合并提交？", "将已校验补丁合入原仓库当前本地分支并执行 git commit（不执行 push）。")
				create := cardButton("新建本地分支", branch)
				create["confirm"] = cardConfirm("确认新建本地分支？", "将在原仓库创建本地分支 fuga/"+n.TaskID+"（不执行 push）。")
				actions = append(actions, commit, create)
			}
			export := value("export")
			export["force"] = "false"
			elements = append(elements, actionRow(append(actions, cardButton("导出补丁", export))...))
		}
		var secondary []map[string]any
		if n.HasDesign && !n.IsDesignConfirm {
			preview := value("preview")
			preview["kind"] = "design"
			secondary = append(secondary, cardButton("设计稿", preview))
		}
		if resume || customCommit || forceOnly {
			secondary = append(secondary, cardButton("更多操作", value("task_more")))
		}
		if len(secondary) > 0 {
			elements = append(elements, actionRow(secondary...))
		}
	}
	card["elements"] = elements
}

func addTaskMenuNavigation(card map[string]any, taskID string, page int) {
	row := actionRow(
		taskListButton("返回任务列表", page),
		cardButton("刷新任务", map[string]string{
			"fuga_action": "task_open", "task_id": taskID, "menu_page": strconv.Itoa(page),
		}),
	)
	card["elements"] = append(card["elements"].([]map[string]any), row)
}

func addTaskMenuResultNavigation(card map[string]any, act InboundCardAction) {
	if page, err := strconv.Atoi(act.Value["menu_page"]); err == nil && page >= 0 {
		addTaskMenuNavigation(card, act.Value["task_id"], page)
	}
}

func resolvedTaskActionCard(act InboundCardAction, n serve.Notification, note string) (string, error) {
	card := BuildCardObject(n, note)
	addTaskMenuResultNavigation(card, act)
	return marshalCard(card)
}

func taskListButton(label string, page int) map[string]any {
	return cardButton(label, map[string]string{"fuga_action": "task_list", "menu_page": strconv.Itoa(page)})
}

func actionRow(buttons ...map[string]any) map[string]any {
	return map[string]any{"tag": "action", "actions": buttons}
}

func cardText(content string) map[string]any {
	return map[string]any{"tag": "plain_text", "content": content}
}

func cardButton(label string, value map[string]string) map[string]any {
	return map[string]any{"tag": "button", "type": "default", "text": cardText(label), "value": value}
}

func cardConfirm(title, text string) map[string]any {
	return map[string]any{"title": cardText(title), "text": cardText(text)}
}

func actionForm(name, label, confirmText string, value map[string]string, fields ...map[string]any) map[string]any {
	submit := cardButton(label, value)
	submit["name"] = name + "_submit"
	submit["action_type"] = "form_submit"
	submit["confirm"] = cardConfirm("确认"+label+"？", confirmText)
	return map[string]any{"tag": "form", "name": name, "elements": append(fields, submit)}
}

func cardOption(label, value string) map[string]any {
	return map[string]any{"text": cardText(label), "value": value}
}

func cardSelect(name, label, initial string, options ...map[string]any) map[string]any {
	return map[string]any{
		"tag": "select_static", "name": name, "placeholder": cardText(label),
		"initial_option": initial, "options": options,
	}
}

func cardInput(name, label, hint string) map[string]any {
	return map[string]any{"tag": "input", "name": name, "label": cardText(label), "placeholder": cardText(hint)}
}
