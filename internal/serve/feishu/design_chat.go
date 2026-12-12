package feishu

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"fuga/internal/serve"
)

func (h *CardActionHandler) handleDesignChat(act InboundCardAction) CardActionResult {
	if h.discussion == nil {
		return toastResult("warning", "单聊讨论未启用，请刷新任务")
	}
	v := act.Value
	seq, _ := strconv.ParseInt(v["transition_seq"], 10, 64)
	a := serve.DiscussionAction{Owner: act.discussionOwner(), Event: act.EventID, Message: act.OpenMessageID,
		Action: strings.TrimPrefix(v["fuga_action"], "design_chat_"), ID: v["task_id"], Digest: v["review"]}
	d, err := h.discussion.ApplyDesignChat(a, seq, v["session"])
	if err != nil {
		var feedback serve.DiscussionFeedback
		if errors.As(err, &feedback) {
			return toastResult("warning", feedback.Error())
		}
		return toastResult("error", "无法保存设计意见，请从任务列表重试")
	}
	if d != nil {
		return CardActionResult{UpdatedCard: designChatCard(*d, v["menu_page"])}
	}
	body := "已退出讨论，未提交意见。"
	if a.Action == "submit" {
		body = "已写入意见并受理设计重写，进度将在任务卡更新。"
	}
	card := BuildCreateTaskResultCard("设计讨论 · "+a.ID, "blue", body, "")
	page, _ := strconv.Atoi(v["menu_page"])
	addTaskMenuNavigation(card, a.ID, max(0, page))
	return CardActionResult{UpdatedCard: card}
}

func designChatCard(d serve.DesignChat, page string) map[string]any {
	title := fmt.Sprintf("设计讨论 · %s · v%d", d.Target.TaskID, d.Target.Version)
	card := BuildCreateTaskResultCard(title, "blue", "直接发修改意见，发“撤回上一条”可修改。用“问：”或以问号结尾，Agent 会结合当前设计回答，问答不计入意见。发“核对意见”查看待提交内容。", "切换讨论、退出、服务重启或 30 分钟无操作会清空未提交意见。")
	elements := card["elements"].([]map[string]any)
	button := func(label, action string) map[string]any {
		return cardButton(label, map[string]string{"fuga_action": "design_chat_" + action, "task_id": d.Target.TaskID, "transition_seq": strconv.FormatInt(d.Target.Seq, 10), "session": d.Session, "review": d.Review, "menu_page": page})
	}
	var buttons []map[string]any
	if d.Review == "" {
		buttons = append(buttons, cardButton("查看设计稿", map[string]string{"fuga_action": "preview", "kind": "design", "task_id": d.Target.TaskID}))
	} else {
		elements = append(elements, map[string]any{"tag": "div", "text": cardText(d.Feedback())})
		submit := button("提交意见并重写设计", "submit")
		submit["type"] = "primary"
		submit["confirm"] = cardConfirm("确认重写当前设计？", "将以上意见写入 decision.md 并重新运行设计与评审。")
		buttons = append(buttons, submit)
	}
	buttons = append(buttons, button("核对意见", "review"), button("退出讨论", "exit"))
	card["elements"] = append(elements, actionRow(buttons...))
	return card
}
