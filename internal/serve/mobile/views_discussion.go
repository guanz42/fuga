package mobile

import (
	"fmt"
	"strconv"
	"strings"

	"fuga/internal/engine"
	"fuga/internal/presentation"
	"fuga/internal/serve"
)

// BuildDiscussionText renders a native chat reply for requirement discussion turns.
func BuildDiscussionText(v serve.DiscussionView) string {
	if v.Text != "" {
		return v.Text
	}
	d := v.Discussion
	a := d.Analysis
	if v.Panel == "guide" {
		switch {
		case d.AnalysisFailed || d.BasisChanged || d.Baseline.SHA == "":
			return "还不能启动。发“查看草稿”检查问题或手动编辑需求。"
		case d.Current != nil && d.Baseline.Command == "" && a != nil && a.Kind == "draft":
			return "还缺验证命令。发“查看草稿”，在「调整配置」中填写后再确认。"
		case a == nil:
			return "请先在这里描述需求，整理好草稿后再点卡片确认启动。"
		}
	}
	if a == nil {
		return "直接发消息描述需求，或发“查看草稿”管理讨论。"
	}
	var lines []string
	if v.Panel == "guide" {
		lines = append(lines, "还有待确认的内容，请直接回复。")
	} else {
		lines = append(lines, clipText(a.Reply, 300))
	}
	for i, q := range a.Questions {
		question := q.Text
		if len(a.Questions) > 1 {
			question = fmt.Sprintf("%d. %s", i+1, question)
		}
		if len(q.Options) > 0 {
			question += "\n" + strings.Join(q.Options, " / ")
		}
		if q.Recommendation != "" {
			question += "\n建议选“" + q.Recommendation + "”"
			if q.Reason != "" {
				question += "，" + q.Reason
			}
		}
		lines = append(lines, question)
	}
	if len(a.Blockers) > 0 {
		lines = append(lines, "待确认："+strings.Join(a.Blockers, "、"))
	}
	for _, e := range a.Evidence {
		lines = append(lines, fmt.Sprintf("%s L%d–%d · %s", e.Path, e.Start, e.End, shortSHA(d.Baseline.SHA, 8)))
	}
	next := "直接回复，或发“生成草稿”先看方案。"
	if len(a.Questions) > 0 && a.Questions[0].Recommendation != "" {
		next = "直接回复，或发“按建议整理”查看草稿。"
	}
	if !v.IsText() {
		next = "请在聊天框回答，或点「编辑需求」手动填写并说明取舍。"
	}
	return clipText(strings.Join(lines, "\n\n"), 2600) + "\n\n" + next
}

// BuildDiscussionCardDoc renders the channel-agnostic semantic card for all requirement discussion panels.
func BuildDiscussionCardDoc(v serve.DiscussionView) CardDoc {
	if v.Panel == "quick" {
		return BuildCreateTaskCardDoc(v.Aliases, "discussion_quick_submit", false)
	}

	d := v.Discussion
	makeBtn := func(label, style, action, id string, rev int, extra ...string) ButtonSpec {
		p := map[string]string{
			"discussion_id": id,
			"revision":      strconv.Itoa(rev),
		}
		for i := 0; i+1 < len(extra); i += 2 {
			p[extra[i]] = extra[i+1]
		}
		return ButtonSpec{
			Label:   label,
			Style:   style,
			Payload: ActionPayload{Action: "discussion_" + action, Params: p},
		}
	}

	if v.Panel == "started" && d != nil {
		verdict := "在聊天框发一句话，说说你想做什么。"
		if d.SourceTask != "" {
			verdict = "已复制任务 " + d.SourceTask + " 的需求，请在聊天框说明这次要改什么。"
		} else if len(d.Inputs) > 0 {
			verdict = "已收到你的需求，正在整理草稿。可直接发消息继续补充。"
		}
		return CardDoc{
			Kind:     CardKindDiscussion,
			Tone:     ToneRunning,
			Title:    d.Alias + " · 需求讨论",
			Subtitle: "第一阶段 · " + d.LifecycleID(),
			Badges:   []StatusBadge{{Label: "讨论已开启", Tone: ToneRunning}},
			Verdict:  verdict,
			Footer:   "发“查看草稿”可编辑、调整配置或暂存；可随时从「任务列表」继续，确认后才启动研发。",
		}
	}

	if v.Panel == "pending" && d != nil {
		switch d.Phase {
		case "CANCELLED":
			return CardDoc{
				Kind:    CardKindDiscussion,
				Tone:    ToneNeutral,
				Title:   "已放弃讨论",
				Verdict: "本机讨论正文已清理，可从「新建任务」重新开始。",
			}
		case "CREATING":
			return CardDoc{
				Kind:     CardKindDiscussion,
				Tone:     ToneRunning,
				Title:    "已收到启动请求",
				Subtitle: "任务号 " + d.TaskID,
				Badges:   []StatusBadge{{Label: "初始化中", Tone: ToneRunning}},
				Verdict:  "正在核对基线并初始化独立工作区，进度将同步到任务卡。",
			}
		default:
			return CardDoc{
				Kind:    CardKindDiscussion,
				Tone:    ToneRunning,
				Title:   d.Alias + " · 已收到修改",
				Verdict: "正在更新讨论状态，可直接发消息补充，请以稍后收到的回复为准。",
			}
		}
	}

	if d == nil {
		return buildDiscussionEntryCard(v, makeBtn)
	}

	title := d.Alias + " · 需求讨论"
	if d.Current != nil {
		title = clipText(d.Current.Draft.Title, 64)
	}
	phase := d.PhaseForDisplay()
	tone := ToneAwaitingDecision
	if phase == "BLOCKED" || phase == "UNCERTAIN" {
		tone = ToneFailed
	} else if phase == "ANALYZING" || phase == "CREATING" {
		tone = ToneRunning
	} else if phase == "CREATED" {
		tone = TonePassed
	}

	doc := CardDoc{
		Kind:     CardKindDiscussion,
		Tone:     tone,
		Title:    title,
		Subtitle: d.Alias + " · " + d.LifecycleID(),
		Badges: []StatusBadge{
			{Label: presentation.DiscussionPhaseLabel(phase), Tone: tone},
			{Label: fmt.Sprintf("讨论调用 %d/%d", d.Calls, v.MaxCalls), Tone: ToneNeutral},
		},
		Verdict: d.Status,
	}
	if d.SourceTask != "" {
		doc.Sections = append(doc.Sections, CardSection{PlainText: "来源任务：" + d.SourceTask})
	}

	actionBtn := func(label, style, key string) ButtonSpec {
		return makeBtn(label, style, key, d.ID, d.Revision)
	}

	switch v.Panel {
	case "edit":
		draft := engine.RequirementDraft{}
		if d.Current != nil {
			draft = d.Current.Draft
		}
		allFields := []FormField{
			{Name: "title", Kind: "multiline", Label: "标题", Initial: draft.Title, MaxLength: 1000},
			{Name: "goal", Kind: "multiline", Label: "目标", Initial: draft.Goal, MaxLength: 1000},
			{Name: "scope", Kind: "multiline", Label: "范围（每行一项）", Initial: strings.Join(draft.Scope, "\n"), MaxLength: 1000},
			{Name: "constraints", Kind: "multiline", Label: "约束（每行一项）", Initial: strings.Join(draft.Constraints, "\n"), MaxLength: 1000},
			{Name: "non_goals", Kind: "multiline", Label: "非目标（每行一项）", Initial: strings.Join(draft.NonGoals, "\n"), MaxLength: 1000},
			{Name: "acceptance", Kind: "multiline", Label: "验收条件（每行一项）", Initial: strings.Join(draft.Acceptance, "\n"), MaxLength: 1000},
		}
		var selected []FormField
		saveParams := map[string]string{"discussion_id": d.ID, "revision": strconv.Itoa(d.Revision)}
		if d.Current == nil {
			selected = allFields
		} else {
			for _, f := range allFields {
				if f.Name == v.Page {
					selected = append(selected, f)
					saveParams["page"] = f.Name
					break
				}
				if v.Page == "" {
					doc.Actions = append(doc.Actions, ActionGroup{
						Buttons: []ButtonSpec{makeBtn(f.Label, "default", "edit", d.ID, d.Revision, "page", f.Name)},
					})
				}
			}
		}
		if len(selected) > 0 {
			selected = append(selected, FormField{
				Name: "resolution", Kind: "multiline", Label: "如何处理仍待确认的事项（如有）", MaxLength: 400,
			})
			doc.Form = &FormSpec{
				Name:         "discussion_edit",
				SubmitLabel:  "保存需求",
				SubmitStyle:  "primary",
				SubmitAction: ActionPayload{Action: "discussion_save", Params: saveParams},
				Fields:       selected,
			}
		}
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{actionBtn("返回", "default", "page")}})
		return doc

	case "config":
		b := d.Baseline
		doc.Form = &FormSpec{
			Name:        "discussion_config",
			SubmitLabel: "保存执行设置",
			SubmitStyle: "primary",
			SubmitAction: ActionPayload{
				Action: "discussion_settings",
				Params: map[string]string{"discussion_id": d.ID, "revision": strconv.Itoa(d.Revision)},
			},
			Fields: []FormField{
				{
					Name: "mode", Kind: "select", Label: "流程模板", Initial: b.Mode,
					Options: []SelectOption{
						{Label: "功能开发", Value: "feature"},
						{Label: "先设计", Value: "feature_design"},
						{Label: "设计评审后暂停", Value: "feature_design_pause"},
						{Label: "缺陷修复", Value: "bug"},
					},
				},
				{Name: "ref", Kind: "text", Label: "基线（本地分支、HEAD 或完整 SHA）", Initial: b.Ref},
				{Name: "command", Kind: "text", Label: "验证命令", Initial: b.Command},
				{Name: "targets", Kind: "text", Label: "涉及路径（逗号分隔）", Initial: b.Targets},
			},
		}
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{
				actionBtn("固定已有提交", "default", "pin"),
				actionBtn("返回", "default", "page"),
			},
		})
		return doc
	}

	if d.Phase == "CREATED" {
		doc.Verdict = "需求已确认并进入研发执行阶段。"
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{
				{
					Label:   "打开任务",
					Style:   "primary",
					Payload: ActionPayload{Action: "task_open", Params: map[string]string{"task_id": d.TaskID, "menu_page": "0"}},
				},
				actionBtn("复制为新讨论", "default", "copy"),
			},
		})
		return doc
	}
	if d.Phase == "CREATING" {
		doc.Verdict = "预留任务号 " + d.TaskID + "，正在交接至研发引擎。"
		return doc
	}
	if d.Phase == "PAUSED" {
		doc.Verdict = "该讨论已暂存，点击下方按钮即可恢复聊天上下文。"
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{actionBtn("继续讨论", "primary", "open")}})
		return doc
	}
	if v.Panel == "discard_prompt" {
		discard := actionBtn("确认放弃", "danger", "discard")
		discard.Confirm = &ConfirmSpec{Title: "放弃这份草稿？", Text: "将清理本机讨论正文。"}
		doc.Verdict = "放弃后将清理该草稿的本机讨论记录。"
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{discard, actionBtn("返回", "default", "page")}})
		return doc
	}

	if v.Panel != "diff" && (v.Page == "" || v.Page == "0") {
		switch {
		case d.Phase == "READY":
			doc.Verdict = "需求草稿已就绪。若有修改请直接发消息；核对无误后在末页确认并启动。"
		case d.AnalysisFailed || d.BasisChanged || d.Baseline.SHA == "":
			if doc.Verdict == "" {
				doc.Verdict = "当前讨论存在待修复状态，请检查配置或重试分析。"
			}
		case d.HasOpenQuestions():
			doc.Sections = append(doc.Sections, CardSection{Heading: "待确认问题", PlainText: BuildDiscussionText(v)})
		case d.Current != nil && d.Baseline.Command == "":
			doc.Verdict = "还缺验证命令，请点「调整配置」填写并保存后再启动。"
		default:
			doc.Verdict = "在聊天框继续描述需求，或点「编辑需求」手动整理。"
		}
		if d.Analysis != nil && d.Phase == "READY" && len(d.Analysis.Evidence) > 0 {
			var cites []string
			for _, e := range d.Analysis.Evidence {
				cites = append(cites, fmt.Sprintf("- `%s` L%d–%d · `%s`", e.Path, e.Start, e.End, shortSHA(d.Baseline.SHA, 8)))
			}
			doc.Collapsibles = append(doc.Collapsibles, CollapsibleBlock{
				Title:    fmt.Sprintf("已核对仓库资料（%d 处）", len(cites)),
				Markdown: strings.Join(cites, "\n"),
			})
		}
	}

	if d.Current != nil {
		heading, body := "需求草稿", discussionDraftText(*d.Current)
		if v.Panel == "diff" {
			heading, body = "与上一版比较", discussionDiff(d)
		}
		pages := splitText(body, 2100)
		idx, _ := strconv.Atoi(v.Page)
		idx = max(0, min(idx, len(pages)-1))
		doc.Sections = append(doc.Sections, CardSection{
			Heading:   fmt.Sprintf("%s · v%d（%d/%d）", heading, d.Current.Number, idx+1, len(pages)),
			PlainText: pages[idx],
		})

		pageKey := "page"
		if v.Panel == "diff" {
			pageKey = "diff"
		}
		var pageNav []ButtonSpec
		if idx > 0 {
			pageNav = append(pageNav, makeBtn("上一页", "default", pageKey, d.ID, d.Revision, "page", strconv.Itoa(idx-1)))
		}
		if idx+1 < len(pages) {
			pageNav = append(pageNav, makeBtn("下一页", "default", pageKey, d.ID, d.Revision, "page", strconv.Itoa(idx+1)))
		}
		if v.Panel == "diff" {
			pageNav = append(pageNav, actionBtn("查看完整需求", "default", "page"))
		} else if len(d.Versions) > 1 {
			pageNav = append(pageNav, actionBtn("比较上一版", "default", "diff"))
		}
		if len(pageNav) > 0 {
			doc.Actions = append(doc.Actions, ActionGroup{Buttons: pageNav})
		}

		if d.Phase == "READY" && !d.HasOpenQuestions() && v.Panel != "diff" && idx+1 == len(pages) {
			confirm := makeBtn("确认需求并启动", "primary", "confirm", d.ID, d.Revision, "digest", d.Current.Digest())
			confirm.Confirm = &ConfirmSpec{
				Title: "确认需求并启动？",
				Text: fmt.Sprintf("%s · v%d · %s · %s\n将创建工作区、调用模型并运行验证。",
					title, d.Current.Number, d.Alias, shortSHA(d.Current.Baseline.SHA, 8)),
			}
			doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{confirm}})
		}
	}

	if d.AnalysisFailed && len(d.Inputs) > 0 && d.Attempt == "" && d.Calls < v.MaxCalls && len(d.Versions) < 20 {
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{actionBtn("重试分析", "primary", "retry")}})
	}

	discard := actionBtn("放弃", "danger", "discard")
	discard.Confirm = &ConfirmSpec{Title: "放弃这份草稿？", Text: "将清理本机讨论正文。"}
	doc.Actions = append(doc.Actions, ActionGroup{
		Buttons: []ButtonSpec{
			actionBtn("编辑需求", "default", "edit"),
			actionBtn("调整配置", "default", "config"),
			actionBtn("暂存", "default", "pause"),
			discard,
		},
	})
	return doc
}

func buildDiscussionEntryCard(v serve.DiscussionView, makeBtn func(string, string, string, string, int, ...string) ButtonSpec) CardDoc {
	verdict := "先选仓库并开始讨论，再发送需求。选择前的消息不会保存。"
	if len(v.Aliases) == 1 {
		verdict = "只有一个授权仓库，可直接发需求开启讨论，或点下方按钮开始。"
	} else if len(v.Aliases) == 0 {
		verdict = "尚无授权仓库，请先在全局 ~/.fuga/config.json 配置 remote.allowed_repos。"
	}
	backend := v.Provider.CLI
	if v.Provider.Model != "" {
		backend += " · " + v.Provider.Model
	}
	if v.Provider.Effort != "" {
		backend += " · " + v.Provider.Effort
	}

	doc := CardDoc{
		Kind:    CardKindDiscussion,
		Tone:    ToneAwaitingDecision,
		Title:   "选择仓库，开启需求讨论",
		Badges:  []StatusBadge{{Label: "第一阶段", Tone: ToneAwaitingDecision}},
		Verdict: verdict,
		Metrics: []MetricItem{
			{Label: "讨论模型", Value: backend, Monospace: true},
			{Label: "数据保留", Value: fmt.Sprintf("%d 天无活动清理", v.RetentionDays)},
		},
	}

	var scopeLines []string
	for _, alias := range v.Aliases {
		if paths := v.Paths[alias]; len(paths) > 0 {
			scopeLines = append(scopeLines, fmt.Sprintf("- **%s**：%s", alias, clipText(strings.Join(paths, "、"), 240)))
		}
	}
	if len(scopeLines) > 0 {
		doc.Collapsibles = append(doc.Collapsibles, CollapsibleBlock{
			Title:    "只读参考资料范围（固定提交）",
			Markdown: strings.Join(scopeLines, "\n"),
		})
	} else {
		doc.Footer = "仅根据对话整理需求，不读取仓库文件内容。"
	}

	switch len(v.Aliases) {
	case 0:
	case 1:
		alias := v.Aliases[0]
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{{
				Label:   "开始讨论 · " + alias,
				Style:   "primary",
				Payload: ActionPayload{Action: "discussion_start", Params: map[string]string{"alias": alias}},
			}},
		})
	default:
		opts := make([]SelectOption, 0, len(v.Aliases))
		for _, a := range v.Aliases {
			opts = append(opts, SelectOption{Label: a, Value: a})
		}
		doc.Form = &FormSpec{
			Name:         "discussion_start",
			SubmitLabel:  "开始讨论",
			SubmitStyle:  "primary",
			SubmitAction: ActionPayload{Action: "discussion_start"},
			Fields: []FormField{
				{Name: "alias", Kind: "select", Label: "目标仓库", Placeholder: "选择目标仓库", Required: true, Options: opts},
			},
		}
	}

	if v.Panel == "list" && len(v.Drafts) > 0 {
		items := make([]BulletItem, 0, len(v.Drafts))
		for _, item := range v.Drafts {
			act, txt := "open", "打开"
			if item.Phase == "CREATED" {
				act, txt = "copy", "复制为新讨论"
			}
			btn := makeBtn(txt, "default", act, item.ID, item.Revision)
			items = append(items, BulletItem{
				Title:    clipText(item.Title, 56),
				Subtitle: fmt.Sprintf("%s · %s · %s", item.Alias, presentation.DiscussionPhaseLabel(item.Phase), item.Updated.Format("01-02 15:04")),
				Action:   &btn,
			})
		}
		doc.Sections = append(doc.Sections, CardSection{Heading: "最近讨论", Items: items})
	}

	doc.Actions = append(doc.Actions, ActionGroup{
		Buttons: []ButtonSpec{
			taskListButton("任务列表", 0),
			makeBtn("快速创建", "default", "quick", "", 0),
		},
	})
	return doc
}

// BuildDiscussionInspectCardDoc renders the read-only paged view of a discussion from the task list.
func BuildDiscussionInspectCardDoc(v serve.DiscussionView, menuPage int) CardDoc {
	d := v.Discussion
	title := d.Alias + " · 需求讨论"
	if d.Current != nil {
		title = clipText(d.Current.Draft.Title, 64)
	}
	phase := d.PhaseForDisplay()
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
	}
	pages := splitText(body.String(), 2200)
	idx, _ := strconv.Atoi(v.Page)
	idx = min(max(idx, 0), len(pages)-1)

	btn := func(label, style, action string, n int) ButtonSpec {
		return ButtonSpec{
			Label: label,
			Style: style,
			Payload: ActionPayload{
				Action: "discussion_" + action,
				Params: map[string]string{
					"discussion_id": d.ID,
					"revision":      strconv.Itoa(d.Revision),
					"page":          strconv.Itoa(n),
					"menu_page":     strconv.Itoa(menuPage),
				},
			},
		}
	}

	doc := CardDoc{
		Kind:     CardKindDiscussion,
		Tone:     ToneAwaitingDecision,
		Title:    title,
		Subtitle: fmt.Sprintf("%s · %s", d.Alias, d.LifecycleID()),
		Badges: []StatusBadge{
			{Label: presentation.DiscussionPhaseLabel(phase), Tone: ToneAwaitingDecision},
			{Label: fmt.Sprintf("调用 %d/%d · 输入 %d 条", d.Calls, v.MaxCalls, len(d.Inputs)), Tone: ToneNeutral},
		},
		Verdict: d.Status,
	}

	var nav []ButtonSpec
	if idx > 0 {
		nav = append(nav, btn("上一页", "default", "inspect", idx-1))
	}
	if idx+1 < len(pages) {
		nav = append(nav, btn("下一页", "default", "inspect", idx+1))
	}
	switch phase {
	case "CREATED":
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{btn("复制为新讨论", "default", "copy", 0)}})
		nav = append(nav, ButtonSpec{
			Label: "返回任务", Style: "default",
			Payload: ActionPayload{Action: "task_open", Params: map[string]string{"task_id": d.LifecycleID(), "menu_page": strconv.Itoa(menuPage)}},
		})
	case "UNCERTAIN":
		doc.Tone = ToneFailed
		doc.Verdict = "建单或进程状态待核对，请在 Fuga 主机检查，切勿重复启动。"
	case "CREATING", "ANALYZING":
		doc.Tone = ToneRunning
		nav = append(nav, btn("刷新", "default", "inspect", idx))
	default:
		label := "继续讨论"
		if phase == "READY" {
			label = "核对并确认需求"
		}
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: []ButtonSpec{btn(label, "primary", "open", 0)}})
	}
	if pages[idx] != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:   fmt.Sprintf("记录详情（%d/%d）", idx+1, len(pages)),
			PlainText: pages[idx],
		})
	}
	nav = append(nav, taskListButton("返回任务列表", menuPage))
	doc.Actions = append(doc.Actions, ActionGroup{Buttons: nav})
	return doc
}

func discussionDraftText(v serve.DiscussionVersion) string {
	d, b := v.Draft, v.Baseline
	var out strings.Builder
	out.WriteString(d.Title + "\n\n目标\n" + d.Goal)
	for _, g := range []struct {
		name string
		list []string
	}{
		{"范围", d.Scope}, {"约束", d.Constraints}, {"非目标", d.NonGoals}, {"验收", d.Acceptance},
	} {
		if len(g.list) > 0 {
			out.WriteString("\n\n" + g.name + "\n• " + strings.Join(g.list, "\n• "))
		}
	}
	mode := map[string]string{
		"feature": "功能开发", "feature_design": "先设计", "feature_design_pause": "设计评审后暂停", "bug": "缺陷修复",
	}[b.Mode]
	fmt.Fprintf(&out, "\n\n执行设置 · %s\n基线 %s · %s", mode, b.Ref, b.SHA)
	if b.Command != "" {
		out.WriteString("\n验证命令 " + b.Command)
	}
	if b.Targets != "" {
		out.WriteString("\n涉及路径 " + b.Targets)
	}
	return out.String()
}

func discussionDiff(d *serve.Discussion) string {
	if len(d.Versions) < 2 {
		return "当前为首版"
	}
	old := d.Versions[len(d.Versions)-2]
	newer := *d.Current
	var diff []string
	compare := func(label, before, after string) {
		if before == after {
			return
		}
		diff = append(diff, label)
		if before != "" {
			diff = append(diff, "− "+strings.ReplaceAll(before, "\n", "\n− "))
		}
		if after != "" {
			diff = append(diff, "＋ "+strings.ReplaceAll(after, "\n", "\n＋ "))
		}
	}
	join := func(items []string) string { return strings.Join(items, "\n") }
	a, b := old.Draft, newer.Draft
	compare("标题", a.Title, b.Title)
	compare("目标", a.Goal, b.Goal)
	compare("范围", join(a.Scope), join(b.Scope))
	compare("约束", join(a.Constraints), join(b.Constraints))
	compare("非目标", join(a.NonGoals), join(b.NonGoals))
	compare("验收", join(a.Acceptance), join(b.Acceptance))
	x, y := old.Baseline, newer.Baseline
	compare("基线", x.Ref+" · "+x.SHA, y.Ref+" · "+y.SHA)
	compare("模板", x.Mode, y.Mode)
	compare("验证", x.Command, y.Command)
	compare("涉及路径", x.Targets, y.Targets)
	if x.ConfigHash != y.ConfigHash {
		diff = append(diff, "仓库执行配置已变化")
	}
	if len(diff) == 0 {
		return "可见文字无变化，请核对当前版本与执行设置"
	}
	return strings.Join(diff, "\n")
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func splitText(s string, n int) []string {
	r := []rune(s)
	var out []string
	for len(r) > n {
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return append(out, string(r))
}
