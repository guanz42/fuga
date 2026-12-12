package feishu

import (
	"fmt"
	"strconv"
	"strings"

	"fuga/internal/presentation"
	"fuga/internal/serve"
)

// Only the owning direct chat can page through the private record. Inspection
// leaves the active draft and existing confirmation card untouched.
func discussionTaskCard(v serve.DiscussionView, menuPage int) map[string]any {
	d := v.Discussion
	title := d.Alias + " · 需求讨论"
	if d.Current != nil {
		title = clipDiscussion(d.Current.Draft.Title, 80)
	}
	phase := d.PhaseForDisplay()
	text := fmt.Sprintf("第一阶段 · 需求讨论 · %s\n%s · %s\n讨论调用 %d/%d · 输入 %d 条",
		presentation.DiscussionPhaseLabel(phase), d.Alias, d.LifecycleID(), d.Calls, v.MaxCalls, len(d.Inputs))
	if d.Status != "" {
		text += "\n" + d.Status
	}
	var body strings.Builder
	if d.Current != nil {
		fmt.Fprintf(&body, "需求 v%d\n%s\n\n", d.Current.Number, discussionDraftText(*d.Current))
	}
	if len(d.Inputs) > 0 {
		body.WriteString("讨论记录\n")
		for i, input := range d.Inputs {
			fmt.Fprintf(&body, "\n你\n%s\n", input)
			if answer := d.Replies[i+1]; answer != "" {
				fmt.Fprintf(&body, "\nFuga\n%s\n", answer)
			}
		}
		if d.Analysis != nil && d.Replies[d.Processed] == "" {
			// Legacy snapshots retained only the latest analysis.
			fmt.Fprintf(&body, "\n最近一次分析\n%s\n", d.Analysis.Reply)
			for _, q := range d.Analysis.Questions {
				fmt.Fprintln(&body, q.Text)
			}
		}
	}
	pages := splitDiscussion(body.String(), 2200)
	index, _ := strconv.Atoi(v.Page)
	index = min(max(index, 0), len(pages)-1)
	line := func(t string) map[string]any { return map[string]any{"tag": "div", "text": cardText(t)} }
	elements := []map[string]any{line(text)}
	button := func(label, action string, n int) map[string]any {
		return cardButton(label, map[string]string{"fuga_action": "discussion_" + action, "discussion_id": d.ID,
			"revision": strconv.Itoa(d.Revision), "page": strconv.Itoa(n), "menu_page": strconv.Itoa(menuPage)})
	}
	var nav []map[string]any
	if index > 0 {
		nav = append(nav, button("上一页", "inspect", index-1))
	}
	if index+1 < len(pages) {
		nav = append(nav, button("下一页", "inspect", index+1))
	}
	switch phase {
	case "CREATED":
		elements = append(elements, actionRow(button("复制为新讨论", "copy", 0)))
		nav = append(nav, cardButton("返回任务", map[string]string{"fuga_action": "task_open", "task_id": d.LifecycleID(), "menu_page": strconv.Itoa(menuPage)}))
	case "UNCERTAIN":
		elements = append(elements, line("请在 Fuga 主机核对状态，不要重复启动。"))
	case "CREATING", "ANALYZING":
		nav = append(nav, button("刷新", "inspect", index))
	default:
		label := "继续讨论"
		if phase == "READY" {
			label = "核对并确认需求"
		}
		btn := button(label, "open", 0)
		btn["type"] = "primary"
		elements = append(elements, actionRow(btn))
	}
	if pages[index] != "" {
		elements = append(elements, line(fmt.Sprintf("%d/%d\n%s", index+1, len(pages), pages[index])))
	}
	nav = append(nav, taskListButton("返回任务列表", menuPage))
	elements = append(elements, actionRow(nav...))
	return map[string]any{"config": map[string]any{"wide_screen_mode": true}, "header": map[string]any{
		"template": "blue", "title": cardText(title)}, "elements": elements}
}
