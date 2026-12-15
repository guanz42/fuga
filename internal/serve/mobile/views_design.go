package mobile

import (
	"fmt"
	"strconv"
	"strings"

	"fuga/internal/serve"
)

// BuildDesignChatCardDoc builds the channel-agnostic semantic card for direct-chat design feedback.
func BuildDesignChatCardDoc(d serve.DesignChat, page string) CardDoc {
	btn := func(label, style, action string) ButtonSpec {
		return ButtonSpec{
			Label: label,
			Style: style,
			Payload: ActionPayload{
				Action: "design_chat_" + action,
				Params: map[string]string{
					"task_id":        d.Target.TaskID,
					"transition_seq": strconv.FormatInt(d.Target.Seq, 10),
					"session":        d.Session,
					"review":         d.Review,
					"menu_page":      page,
				},
			},
		}
	}

	notesChars := len([]rune(d.Feedback()))
	doc := CardDoc{
		Kind:     CardKindDesignChat,
		Tone:     ToneAwaitingDecision,
		Title:    fmt.Sprintf("设计讨论 · %s · v%d", d.Target.TaskID, d.Target.Version),
		Badges:   []StatusBadge{{Label: fmt.Sprintf("意见 %d/50 · %d/3000 字", len(d.Notes), notesChars), Tone: ToneAwaitingDecision}},
		Verdict:  "直接发修改意见，发“撤回上一条”可修改。以“问：”开头或问号结尾会触发只读问答（不写入意见）。发“核对意见”查看待提交全文。",
		Footer:   "切换讨论、退出、服务重启或 30 分钟无操作会清空未提交意见。",
	}

	var buttons []ButtonSpec
	if d.Review == "" {
		buttons = append(buttons, ButtonSpec{
			Label: "查看设计稿", Style: "default",
			Payload: ActionPayload{Action: "preview", Params: map[string]string{"kind": "design", "task_id": d.Target.TaskID}},
		})
	} else {
		var numbered []string
		for i, note := range d.Notes {
			numbered = append(numbered, fmt.Sprintf("%d. %s", i+1, note))
		}
		doc.Sections = append(doc.Sections, CardSection{
			Heading:   "待提交修改意见（核对无误后点击提交）",
			PlainText: strings.Join(numbered, "\n\n"),
		})
		submit := btn("提交意见并重写设计", "primary", "submit")
		submit.Confirm = &ConfirmSpec{
			Title: "确认重写当前设计？",
			Text:  "将以上意见写入 decision.md 并重新运行设计与评审。",
		}
		buttons = append(buttons, submit)
	}
	buttons = append(buttons, btn("核对意见", "default", "review"), btn("退出讨论", "default", "exit"))
	doc.Actions = append(doc.Actions, ActionGroup{Buttons: buttons})
	return doc
}
