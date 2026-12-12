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
	"fuga/internal/serve"
)

func NewDiscussionSender(client *lark.Client) serve.DiscussionSend {
	return func(ctx context.Context, o serve.DiscussionOwner, v serve.DiscussionView, uuid string) (serve.DiscussionReceipt, error) {
		card, err := marshalCard(buildDiscussionCard(v))
		if err != nil || len(card) > 28<<10 {
			return serve.DiscussionReceipt{}, errors.New("discussion card exceeded delivery limits")
		}
		id, kind := o.Chat, receiveIDTypeFor(o.Chat)
		if id == "" {
			id = o.User
			kind = receiveIDTypeOpenID
		}
		req := larkim.NewCreateMessageReqBuilder().ReceiveIdType(kind).Body(&larkim.CreateMessageReqBody{
			ReceiveId: &id, MsgType: buildStrPtr(larkim.MsgTypeInteractive), Content: &card, Uuid: &uuid,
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

func (h *CardActionHandler) handleDiscussion(act InboundCardAction) CardActionResult {
	if h.discussion == nil {
		return toastResult("warning", "需求讨论未启用")
	}
	a := serve.DiscussionAction{
		Owner: serve.DiscussionOwner{App: act.AppID, Tenant: act.Tenant, User: act.OperatorOpenID, Chat: act.OpenChatID},
		Event: act.EventID, Message: act.OpenMessageID, Action: strings.TrimPrefix(act.Value["fuga_action"], "discussion_"),
		ID: act.Value["discussion_id"], Digest: act.Value["digest"], Form: act.FormValue,
	}
	if a.Form == nil {
		a.Form = map[string]string{}
	}
	a.Form["page"] = act.Value["page"]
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
		return toastResult("success", "已受理，结果将发到当前单聊")
	}
	card := buildDiscussionCard(*v)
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
	if d == nil {
		line(fmt.Sprintf("先用一句话描述想法。记录保存在 Fuga 主机，%d 天无活动后清理。", v.RetentionDays))
		backend := v.Provider.CLI
		if v.Provider.Model != "" {
			backend += " · " + v.Provider.Model
		}
		if v.Provider.Effort != "" {
			backend += " · " + v.Provider.Effort
		}
		line("分析 Agent " + backend)
		var opts []map[string]any
		initial := ""
		for _, alias := range v.Aliases {
			opts = append(opts, cardOption(alias, alias))
			if len(v.Aliases) == 1 {
				initial = alias
			}
			paths := v.Paths[alias]
			if len(paths) > 0 {
				line(alias + " 可读取固定提交中的资料\n" + clipDiscussion(strings.Join(paths, "、"), 300))
			}
		}
		if len(opts) > 0 {
			elements = append(elements, discussionForm("discussion_start", "开始讨论", map[string]string{"fuga_action": "discussion_start"},
				cardSelect("alias", "目标仓库", initial, opts...), discussionInput("idea", "初步想法（可稍后在单聊发送）", "")))
		}
		if v.Panel == "list" {
			for _, item := range v.Drafts {
				label := clipDiscussion(item.Title, 70) + " · " + item.Alias + " · " + discussionPhase(item.Phase) +
					" · " + item.Updated.Format("01-02 15:04")
				action, text := "open", "打开"
				if item.Phase == "CREATED" {
					action, text = "copy", "复制为新讨论"
				}
				elements = append(elements, taskListRow(escapeMarkdown(label), button(text, action, item.ID, item.Revision)))
			}
		}
		row(button("继续草稿", "list", "", 0), button("快速创建并启动", "quick", "", 0))
	} else {
		if d.Current != nil {
			title = clipDiscussion(d.Current.Draft.Title, 85)
		}
		action := func(label, key string) map[string]any { return button(label, key, d.ID, d.Revision) }
		val := func(key string) map[string]string {
			return map[string]string{"fuga_action": "discussion_" + key,
				"discussion_id": d.ID, "revision": strconv.Itoa(d.Revision)}
		}
		line(d.Alias + " · " + discussionPhase(d.Phase) + "\n" + d.Status)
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
			if d.Analysis != nil && (v.Page == "" || v.Page == "0") && v.Panel != "diff" {
				a := d.Analysis
				line(a.Reply)
				for _, q := range a.Questions {
					text := q.Text
					if len(q.Options) > 0 {
						text += "\n" + strings.Join(q.Options, " / ")
					}
					if q.Recommendation != "" {
						text += "\n建议 " + q.Recommendation + "。" + q.Reason
					}
					line(clipDiscussion(text, 600))
				}
				if len(a.Blockers) > 0 {
					line(clipDiscussion("仍需决定\n"+strings.Join(a.Blockers, "\n"), 1200))
				}
				for _, e := range a.Evidence {
					line(fmt.Sprintf("%s L%d–%d · %s", e.Path, e.Start, e.End, shortSHA(d.Baseline.SHA)))
				}
			}
			if d.Current != nil {
				label, body := "完整需求", discussionDraftText(*d.Current)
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
				} else {
					row(action("比较上一版", "diff"))
				}
				if d.Phase == "READY" && v.Panel != "diff" && index+1 == len(pages) {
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
			if d.Phase == "CREATED" {
				row(cardButton("打开任务", map[string]string{"fuga_action": "task_open", "task_id": d.TaskID, "menu_page": "0"}),
					action("复制为新讨论", "copy"))
			} else if d.Phase == "CREATING" {
				line("预留任务号 " + d.TaskID)
			} else if d.Phase == "PAUSED" {
				row(action("继续讨论", "open"))
			} else {
				if v.Panel == "discard_prompt" {
					btn := action("确认放弃", "discard")
					btn["confirm"] = cardConfirm("放弃这份草稿？", "将清理本机讨论正文。")
					row(btn)
				} else {
					row(action("编辑需求", "edit"), action("调整配置", "config"), action("暂存", "pause"),
						action("放弃", "discard_prompt"))
				}
				if d.Status != "" && len(d.Inputs) > 0 {
					row(action("重试分析", "retry"))
				}
				elements = append(elements, discussionForm("discussion_input", "提交补充", val("input"),
					discussionInput("idea", "也可以直接发单聊消息", "")))
			}
		}
	}
	return map[string]any{"config": map[string]any{"wide_screen_mode": true}, "header": map[string]any{
		"template": "blue", "title": cardText(title)}, "elements": elements}
}

func discussionPhase(phase string) string {
	switch phase {
	case "READY":
		return "待确认"
	case "PAUSED":
		return "已暂存"
	case "CREATING":
		return "正在建单"
	case "CREATED":
		return "已建单"
	default:
		return "讨论中"
	}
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
	fmt.Fprintf(&out, "\n\n执行设置\n基线 %s · %s\n模板 %s\n验证 %s\n涉及路径 %s", b.Ref, b.SHA, b.Mode, b.Command, b.Targets)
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
