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
		label += " · " + presentation.TaskStatusLabel(task.TaskStatus)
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
		tasks, err := h.svc.ListTasks()
		if err != nil {
			return toastResult("error", "读取任务列表失败。"+serve.ActionErrorText(err))
		}
		card = buildTaskListCard(tasks, page)
	case "task_open":
		detail, err := h.svc.TaskDetail(strings.TrimSpace(act.Value["task_id"]))
		if err != nil {
			return toastResult("error", "读取任务状态失败。"+serve.ActionErrorText(err))
		}
		card = buildTaskMenuCard(detail, h.notificationFromDetail(detail), page)
	}
	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}
	return CardActionResult{UpdatedCard: card}
}

func buildTaskMenuCard(detail serve.TaskDetail, n serve.Notification, page int) map[string]any {
	st := detail.State
	body := taskCardMarkdown(n) + "\n进程状态：" + escapeMarkdown(presentation.ProcessStateLabel(st.ProcessState))
	card := BuildCreateTaskResultCard(cardHeaderTitle(n), headerColor(n), body, "")
	addTaskMenuNavigation(card, n.TaskID, page)
	elements := card["elements"].([]map[string]any)
	value := func(action string) map[string]string {
		return map[string]string{
			"fuga_action":    action,
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
			"menu_page":      strconv.Itoa(page),
		}
	}
	var previews []map[string]any
	for _, item := range []struct{ kind, label string }{
		{"design", "设计稿"}, {"diff", "代码 Diff"}, {"delivery", "交付报告"}, {"logs", "日志"},
	} {
		payload := value("preview")
		payload["kind"] = item.kind
		previews = append(previews, cardButton(item.label, payload))
	}
	elements = append(elements, actionRow(previews...))

	if n.CanCancel {
		cancel := buildCancelButton(n)
		cancel["value"] = value("cancel")
		elements = append(elements, actionRow(cancel))
	}
	if !detail.ActiveJob {
		resumeLabel := "恢复任务"
		if n.IsDesignConfirm {
			resumeLabel = "确认设计并恢复"
		}
		stages := []map[string]any{cardOption("自动选择起始阶段", "auto")}
		for _, stage := range st.RequiredStages() {
			stages = append(stages, cardOption(presentation.StageLabel(stage), stage))
		}
		elements = append(elements, actionForm(
			"fuga_task_resume", resumeLabel, "将按所选阶段和模型选项启动任务。", value("resume"),
			cardSelect("from_stage", "起始阶段", "auto", stages...),
			cardSelect("rebind_models", "模型设置", "false", cardOption("沿用已绑定模型", "false"), cardOption("重绑模型", "true")),
		))
	}
	if st.ProcessState == state.ProcessIdle && !detail.ActiveJob {
		if len(n.Blocking) > 0 {
			elements = append(elements, buildIgnoreBlockingForm(n, value("ignore")))
		}
		elements = append(elements, buildDesignFeedbackForm(n, value("design_feedback")))
	}
	if st.CheckpointSHA != "" && st.ProcessState == state.ProcessIdle && !detail.ActiveJob {
		elements = append(elements, taskDeliveryControls(n, value)...)
	}
	card["elements"] = elements
	return card
}

func taskDeliveryControls(n serve.Notification, value func(string) map[string]string) []map[string]any {
	forcePayload := value("export")
	forcePayload["force"] = "true"
	force := cardButton("强制导出", forcePayload)
	force["type"] = "danger"
	force["confirm"] = cardConfirm("确认强制导出？", "将重建并校验候选补丁，交付报告会记录实际质量结论。")

	passed := n.TaskStatus == state.TaskCompleted &&
		(n.QualityStatus == state.QualityPassed || n.QualityStatus == state.QualityAcceptedWithRisks)
	if !passed {
		return []map[string]any{actionRow(force)}
	}
	export := cardButton("导出补丁", value("export"))
	export["confirm"] = cardConfirm("确认导出补丁？", "将重建并校验候选补丁与交付报告。")
	commit := actionForm(
		"fuga_task_commit", "本地提交", "将按所选方式在原仓执行本地提交，不会推送远端。", value("commit_local"),
		cardSelect("mode", "提交方式", "merge", cardOption("合入当前分支", "merge"), cardOption("新建本地分支", "branch")),
		cardInput("branch", "新分支名（可选）", "只在新建分支时填写，留空使用默认分支名"),
		cardInput("message", "提交说明（可选）", "留空使用任务标题"),
	)
	return []map[string]any{actionRow(export, force), commit}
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
