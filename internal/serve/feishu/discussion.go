package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/engine"
	"fuga/internal/presentation"
	"fuga/internal/serve"
)

func NewDiscussionSender(client *lark.Client) serve.DiscussionSend {
	return func(ctx context.Context, o serve.DiscussionOwner, v serve.DiscussionView, uuid string) (serve.DiscussionReceipt, error) {
		msgType := larkim.MsgTypeInteractive
		var content string
		var err error
		if v.IsText() {
			msgType = larkim.MsgTypeText
			var body []byte
			body, err = json.Marshal(map[string]string{"text": discussionReply(v)})
			content = string(body)
		} else if v.Design != nil {
			content, err = marshalCard(designChatCard(*v.Design, "0"))
		} else {
			content, err = marshalCard(buildDiscussionCard(v))
		}
		if err != nil || len(content) > 28<<10 {
			return serve.DiscussionReceipt{}, errors.New("discussion message exceeded delivery limits")
		}
		if v.PatchID != "" && !v.IsText() && o.Chat != "" {
			patchCtx, cancel := context.WithTimeout(ctx, sdkReqTimeout)
			err := NewSDKPatchCardFunc(client)(patchCtx, v.PatchID, content)
			cancel()
			if err == nil {
				return serve.DiscussionReceipt{Chat: o.Chat, Message: v.PatchID}, nil
			}
			if ctx.Err() != nil {
				return serve.DiscussionReceipt{}, ctx.Err()
			}
			// The former card may have been deleted. Only the new receipt will
			// authorize further callbacks for this revision.
		}
		id, kind := o.Chat, receiveIDTypeFor(o.Chat)
		if id == "" {
			id = o.User
			kind = receiveIDTypeOpenID
		}
		req := larkim.NewCreateMessageReqBuilder().ReceiveIdType(kind).Body(&larkim.CreateMessageReqBody{
			ReceiveId: &id, MsgType: &msgType, Content: &content, Uuid: &uuid,
		}).Build()
		resp, err := client.Im.Message.Create(ctx, req)
		if err != nil {
			return serve.DiscussionReceipt{}, err
		}
		if !resp.Success() || resp.Data == nil || resp.Data.MessageId == nil || resp.Data.ChatId == nil {
			return serve.DiscussionReceipt{}, fmt.Errorf("discussion send failed with Feishu code %d", resp.Code)
		}
		return serve.DiscussionReceipt{Message: *resp.Data.MessageId, Chat: *resp.Data.ChatId}, nil
	}
}

func (act InboundCardAction) discussionOwner() serve.DiscussionOwner {
	return serve.DiscussionOwner{App: act.AppID, Tenant: act.Tenant, User: act.OperatorOpenID, Chat: act.OpenChatID}
}

func (h *CardActionHandler) handleDiscussion(act InboundCardAction) CardActionResult {
	if h.discussion == nil {
		return toastResult("warning", "需求讨论未启用")
	}
	a := serve.DiscussionAction{
		Owner: act.discussionOwner(),
		Event: act.EventID, Message: act.OpenMessageID, Action: strings.TrimPrefix(act.Value["fuga_action"], "discussion_"),
		ID: act.Value["discussion_id"], Digest: act.Value["digest"], Form: act.FormValue,
	}
	if a.Form == nil {
		a.Form = map[string]string{}
	}
	a.Form["page"] = act.Value["page"]
	if a.Action == "start" && act.Value["alias"] != "" {
		a.Form["alias"] = act.Value["alias"]
	}
	a.Revision, _ = strconv.Atoi(act.Value["revision"])
	v, err := h.discussion.Apply(a)
	if err != nil {
		// Disk and configuration diagnostics stay on the host.
		var feedback serve.DiscussionFeedback
		if errors.As(err, &feedback) {
			return toastResult("warning", feedback.Error())
		}
		return toastResult("warning", "处理失败，请从需求讨论入口重试")
	}
	if a.Action == "quick_submit" {
		return h.handleCreateTaskCallback(act, act.EventID, act.OperatorOpenID)
	}
	if v == nil {
		return toastResult("info", "正在更新当前卡片")
	}
	var card map[string]any
	if v.Panel == "inspect" {
		menuPage, _ := strconv.Atoi(act.Value["menu_page"])
		card = discussionTaskCard(*v, max(0, menuPage))
	} else {
		card = buildDiscussionCard(*v)
	}
	if raw, err := marshalCard(card); err != nil || len(raw) > 28<<10 {
		return toastResult("warning", "当前内容超出卡片容量，请分页查看")
	}
	return CardActionResult{UpdatedCard: card}
}

func receiveDiscussionMessage(ctx context.Context, svc *serve.DiscussionService, ev *larkim.P2MessageReceiveV1) error {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil ||
		ev.Event.Message == nil || ev.Event.Sender == nil || ev.Event.Sender.SenderId == nil {
		return nil
	}
	msg, sender := ev.Event.Message, ev.Event.Sender
	get := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	o := serve.DiscussionOwner{App: ev.EventV2Base.Header.AppID, Tenant: ev.EventV2Base.Header.TenantKey,
		User: get(sender.SenderId.OpenId), Chat: get(msg.ChatId)}
	if ev.EventV2Base.Header.EventType != "im.message.receive_v1" || get(sender.SenderType) != "user" ||
		get(msg.ChatType) != "p2p" || o.Chat == "" || !svc.Allows(o) ||
		get(sender.TenantKey) != "" && get(sender.TenantKey) != o.Tenant {
		return nil
	}
	if get(msg.MessageType) != "text" {
		return nil
	}
	ms, err := strconv.ParseInt(get(msg.CreateTime), 10, 64)
	if err != nil || len(get(msg.Content)) > 32<<10 {
		return nil
	}
	var content struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(get(msg.Content)), &content); err != nil {
		return nil
	}
	return svc.ReceiveText(ctx, o, ev.EventV2Base.Header.EventID, get(msg.MessageId), get(msg.ParentId), content.Text, time.UnixMilli(ms))
}

// discussionReply uses native chat text. Keep the next step outside the
// clipped model output so even a long answer has a way forward.
func discussionReply(v serve.DiscussionView) string {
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
		lines = append(lines, clipDiscussion(a.Reply, 300))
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
		lines = append(lines, fmt.Sprintf("%s L%d–%d · %s", e.Path, e.Start, e.End, shortSHA(d.Baseline.SHA)))
	}
	next := "直接回复，或发“生成草稿”先看方案。"
	if len(a.Questions) > 0 && a.Questions[0].Recommendation != "" {
		next = "直接回复，或发“按建议整理”查看草稿。"
	}
	if !v.IsText() {
		next = "请在聊天框回答，或点「编辑需求」手动填写并说明取舍。"
	}
	return clipDiscussion(strings.Join(lines, "\n\n"), 2600) + "\n\n" + next
}

func discussionInput(id, label, initial string) map[string]any {
	in := cardInput(id, label, "")
	in["default_value"] = initial
	in["input_type"] = "multiline_text"
	in["max_length"] = 1000
	return in
}

func discussionForm(name, label string, value map[string]string, fields ...map[string]any) map[string]any {
	btn := cardButton(label, value)
	btn["name"] = name + "_submit"
	btn["type"] = "primary"
	btn["action_type"] = "form_submit"
	return map[string]any{"tag": "form", "name": name, "elements": append(fields, btn)}
}

func buildDiscussionCard(v serve.DiscussionView) map[string]any {
	if v.Panel == "quick" {
		return buildCreateTaskCard(v.Aliases, "discussion_quick_submit")
	}
	var elements []map[string]any
	line := func(t string) { elements = append(elements, map[string]any{"tag": "div", "text": cardText(t)}) }
	row := func(btns ...map[string]any) { elements = append(elements, actionRow(btns...)) }
	button := func(label, action string, id string, rev int) map[string]any {
		return cardButton(label, map[string]string{"fuga_action": "discussion_" + action,
			"discussion_id": id, "revision": strconv.Itoa(rev)})
	}
	title := "需求讨论"
	d := v.Discussion
	if v.Panel == "started" {
		title = d.Alias + " · 需求讨论"
		line("第一阶段 · " + d.LifecycleID())
		if d.SourceTask != "" {
			line("已复制任务 " + d.SourceTask + " 的需求，请在聊天框说明这次要改什么。")
		} else if len(d.Inputs) > 0 {
			line("已收到，正在整理需求。可以直接发消息补充。")
		} else {
			line("在下方聊天框发一句话，说说你想做什么。")
		}
		line("发“查看草稿”可以编辑、调整配置或暂存。可从「任务列表」继续，确认后才启动研发。")
	} else if v.Panel == "pending" {
		switch d.Phase {
		case "CANCELLED":
			title = "已放弃讨论"
			line("可从「新建任务」重新开始。")
		case "CREATING":
			title = "已收到启动请求"
			line("任务号 " + d.TaskID)
		default:
			title = d.Alias + " · 已收到修改"
			line("可直接发消息补充，请以稍后收到的回复为准。")
		}
	} else if d == nil {
		title = "选择仓库，开始聊天"
		if len(v.Aliases)==1{line("可直接在聊天框发需求，也可点下方按钮开始。")}else if len(v.Aliases)>1{line("先选仓库并开始讨论，再发送需求。选择前的消息不会保存。")}
  line(fmt.Sprintf("讨论保存在 Fuga 主机，%d 天无活动后清理。", v.RetentionDays))
		backend := v.Provider.CLI
		if v.Provider.Model != "" {
			backend += " · " + v.Provider.Model
		}
		if v.Provider.Effort != "" {
			backend += " · " + v.Provider.Effort
		}
		var opts []map[string]any
		for _, alias := range v.Aliases {
			opts = append(opts, cardOption(alias, alias))
			if paths := v.Paths[alias]; len(paths) > 0 {
				line(alias + " 可读取固定提交中的资料\n" + clipDiscussion(strings.Join(paths, "、"), 300))
			}
		}
		if len(v.Paths) == 0 {
			backend += "\n仅根据对话整理需求，不读取仓库内容。"
		}
		line(backend)
		switch len(opts) {
		case 0:
			line("尚无授权仓库，请先配置 remote.allowed_repos。")
		case 1:
			alias := v.Aliases[0]
			btn := cardButton("开始讨论 · "+alias, map[string]string{"fuga_action": "discussion_start", "alias": alias})
			btn["type"] = "primary"
			row(btn)
		default:
			elements = append(elements, discussionForm("discussion_start", "开始讨论", map[string]string{"fuga_action": "discussion_start"},
				cardSelect("alias", "目标仓库", "", opts...)))
		}
		if v.Panel == "list" {
			for _, item := range v.Drafts {
				label := clipDiscussion(item.Title, 70) + " · " + item.Alias + " · " + presentation.DiscussionPhaseLabel(item.Phase) +
					" · " + item.Updated.Format("01-02 15:04")
				action, text := "open", "打开"
				if item.Phase == "CREATED" {
					action, text = "copy", "复制为新讨论"
				}
				elements = append(elements, taskListRow(escapeMarkdown(label), button(text, action, item.ID, item.Revision)))
			}
		}
		row(taskListButton("任务列表", 0), button("快速创建", "quick", "", 0))
	} else {
		if d.Current != nil {
			title = clipDiscussion(d.Current.Draft.Title, 85)
		}
		action := func(label, key string) map[string]any { return button(label, key, d.ID, d.Revision) }
		val := func(key string) map[string]string {
			return map[string]string{"fuga_action": "discussion_" + key,
				"discussion_id": d.ID, "revision": strconv.Itoa(d.Revision)}
		}
		line(strings.TrimSpace(d.Alias + " · 需求讨论 · " + presentation.DiscussionPhaseLabel(d.PhaseForDisplay()) + "\n" + d.Status))
		if d.SourceTask != "" {
			line("来源任务 " + d.SourceTask)
		}
		switch v.Panel {
		case "edit":
			draft := engine.RequirementDraft{}
			if d.Current != nil {
				draft = d.Current.Draft
			}
			fields := []map[string]any{
				discussionInput("title", "标题", draft.Title), discussionInput("goal", "目标", draft.Goal),
				discussionInput("scope", "范围（每行一项）", strings.Join(draft.Scope, "\n")),
				discussionInput("constraints", "约束（每行一项）", strings.Join(draft.Constraints, "\n")),
				discussionInput("non_goals", "非目标（每行一项）", strings.Join(draft.NonGoals, "\n")),
				discussionInput("acceptance", "验收条件（每行一项）", strings.Join(draft.Acceptance, "\n")),
			}
			save := val("save")
			var selected []map[string]any
			if d.Current == nil {
				selected = fields
			} else {
				for _, field := range fields {
					name := field["name"].(string)
					if name == v.Page {
						selected = append(selected, field)
						save["page"] = name
						break
					}
					if v.Page == "" {
						value := val("edit")
						value["page"] = name
						label := field["label"].(map[string]any)["content"].(string)
						row(cardButton(label, value))
					}
				}
			}
			if len(selected) > 0 {
				selected = append(selected, discussionInput("resolution", "如何处理仍待确认的事项（如有）", ""))
				elements = append(elements, discussionForm("discussion_edit", "保存需求", save, selected...))
			}
			row(action("返回", "page"))
		case "config":
			b := d.Baseline
			elements = append(elements, discussionForm("discussion_config", "保存执行设置", val("settings"),
				cardSelect("mode", "流程模板", b.Mode, cardOption("功能开发", "feature"),
					cardOption("先设计", "feature_design"), cardOption("设计评审后暂停", "feature_design_pause"),
					cardOption("缺陷修复", "bug")), discussionInput("ref", "基线（本地分支、HEAD 或完整 SHA）", b.Ref),
				discussionInput("command", "验证命令", b.Command), discussionInput("targets", "涉及路径（逗号分隔）", b.Targets)))
			row(action("固定已有提交", "pin"), action("返回", "page"))
		default:
			if d.Phase == "CREATED" {
				row(cardButton("打开任务", map[string]string{"fuga_action": "task_open", "task_id": d.TaskID, "menu_page": "0"}),
					action("复制为新讨论", "copy"))
				break
			}
			if d.Phase == "CREATING" {
				line("预留任务号 " + d.TaskID)
				break
			}
			if d.Phase == "PAUSED" {
				row(action("继续讨论", "open"))
				break
			}
			if v.Panel == "discard_prompt" {
				btn := action("确认放弃", "discard")
				btn["confirm"] = cardConfirm("放弃这份草稿？", "将清理本机讨论正文。")
				row(btn, action("返回", "page"))
				break
			}
			if v.Panel != "diff" && (v.Page == "" || v.Page == "0") {
				switch {
				case d.Phase == "READY":
					line("有改动直接发消息。核对无误后，在末页确认并启动。")
				case d.AnalysisFailed || d.BasisChanged || d.Baseline.SHA == "":
					// The status above explains the failure.
				case d.HasOpenQuestions():
					line(discussionReply(v))
				case d.Current != nil && d.Baseline.Command == "":
					line("还缺验证命令，请点「调整配置」填写并保存。")
				default:
					line("在聊天框描述需求，或点「编辑需求」手动填写。")
				}
				if d.Analysis != nil && d.Phase == "READY" {
					for _, e := range d.Analysis.Evidence {
						line(fmt.Sprintf("%s L%d–%d · %s", e.Path, e.Start, e.End, shortSHA(d.Baseline.SHA)))
					}
				}
			}
			if d.Current != nil {
				label, body := "需求草稿", discussionDraftText(*d.Current)
				if v.Panel == "diff" {
					label, body = "与上一版比较", discussionDiff(d)
				}
				pages := splitDiscussion(body, 2100)
				index, _ := strconv.Atoi(v.Page)
				index = max(0, min(index, len(pages)-1))
				line(fmt.Sprintf("%s · v%d · %d/%d\n%s", label, d.Current.Number, index+1, len(pages), pages[index]))
				page := func(label string, n int) map[string]any {
					key := "page"
					if v.Panel == "diff" {
						key = "diff"
					}
					value := val(key)
					value["page"] = strconv.Itoa(n)
					return cardButton(label, value)
				}
				if index+1 < len(pages) {
					row(page("下一页", index+1))
				}
				if index > 0 {
					row(page("上一页", index-1))
				}
				if v.Panel == "diff" {
					row(action("查看完整需求", "page"))
				} else if len(d.Versions) > 1 {
					row(action("比较上一版", "diff"))
				}
				if d.Phase == "READY" && !d.HasOpenQuestions() && v.Panel != "diff" && index+1 == len(pages) {
					value := val("confirm")
					value["digest"] = d.Current.Digest()
					btn := cardButton("确认需求并启动", value)
					btn["type"] = "primary"
					btn["confirm"] = cardConfirm("确认需求并启动？",
						fmt.Sprintf("%s · v%d · %s · %s\n将创建工作区、调用模型并运行验证。",
							title, d.Current.Number, d.Alias, shortSHA(d.Current.Baseline.SHA)))
					row(btn)
				}
			}
			if d.AnalysisFailed && len(d.Inputs) > 0 && d.Attempt == "" && d.Calls < v.MaxCalls && len(d.Versions) < 20 {
				row(action("重试分析", "retry"))
			}
			discard := action("放弃", "discard")
			discard["confirm"] = cardConfirm("放弃这份草稿？", "将清理本机讨论正文。")
			row(action("编辑需求", "edit"), action("调整配置", "config"), action("暂存", "pause"), discard)
		}
	}
	return map[string]any{"config": map[string]any{"wide_screen_mode": true}, "header": map[string]any{
		"template": "blue", "title": cardText(title)}, "elements": elements}
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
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

func clipDiscussion(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
func splitDiscussion(s string, n int) []string {
	r := []rune(s)
	var out []string
	for len(r) > n {
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return append(out, string(r))
}
