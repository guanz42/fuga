// Package feishu is the edge adapter that connects the Fuga remote control plane to a Feishu
// (Lark) self-built app via an outbound message card notifier and an inbound WebSocket long
// connection. Per ADR-002 only this edge package may import the Feishu SDK; all core packages and
// internal/serve remain Go-standard-library-only.
package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/presentation"
	"fuga/internal/serve"
)

const (
	receiveIDTypeOpenID = "open_id"
	receiveIDTypeChatID = "chat_id"
)

// CardNotifier delivers Fuga transition notifications to a Feishu chat as interactive message
// cards. It implements serve.Notifier.
type CardNotifier struct {
	client      *lark.Client
	receiveID   string // notify_chat_id (group) or open_id
	receiveType string // receiveIDTypeChatID / receiveIDTypeOpenID
}

// NewCardNotifier builds a CardNotifier from app credentials and a target chat id. The target is
// treated as a chat_id when it starts with "oc_" (Feishu group convention), else as an open_id.
func NewCardNotifier(appID, appSecret, notifyChatID string) (*CardNotifier, error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	notifyChatID = strings.TrimSpace(notifyChatID)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("feishu: app_id and app_secret are required")
	}
	if notifyChatID == "" {
		return nil, fmt.Errorf("feishu: notify_chat_id is required")
	}
	receiveType := receiveIDTypeOpenID
	if strings.HasPrefix(notifyChatID, "oc_") {
		receiveType = receiveIDTypeChatID
	}
	return &CardNotifier{
		client:      newLarkClient(appID, appSecret),
		receiveID:   notifyChatID,
		receiveType: receiveType,
	}, nil
}

// Name implements serve.Notifier.
func (c *CardNotifier) Name() string { return "feishu" }

// Notify sends an interactive card describing the notification.
func (c *CardNotifier) Notify(ctx context.Context, n serve.Notification) error {
	content, err := BuildCardContent(n)
	if err != nil {
		return err
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(c.receiveType).
		Body(&larkim.CreateMessageReqBody{
			ReceiveId: buildStrPtr(c.receiveID),
			MsgType:   buildStrPtr(larkim.MsgTypeInteractive),
			Content:   buildStrPtr(content),
		}).
		Build()
	resp, err := c.client.Im.Message.Create(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu: send card: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu: send card failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

// BuildCardContent returns the JSON-encoded interactive card content (with state-aware action
// buttons per docs/TECH_DESIGN.md §8.1). Exported for unit testing without network access.
func BuildCardContent(n serve.Notification) (string, error) {
	return marshalCard(BuildCardObject(n, ""))
}

// BuildResolvedCardContent returns a JSON-encoded card with action buttons removed and an outcome
// or expiration note appended (used when updating cards after button execution or expiration).
func BuildResolvedCardContent(n serve.Notification, actionNote string) (string, error) {
	return marshalCard(BuildCardObject(n, actionNote))
}

// BuildCreateTaskCard returns the JSON-encoded interactive form card for creating and starting a
// task from mobile Feishu without typing CLI arguments.
func BuildCreateTaskCard(aliases []string) (string, error) {
	return marshalCard(BuildCreateTaskCardObject(aliases))
}

// BuildCreateTaskCardObject builds the Card JSON 1.0 object containing the "fuga_create_form"
// container for whitelisted repository aliases.
func BuildCreateTaskCardObject(aliases []string) map[string]any {
	repoOptions := make([]map[string]any, 0, len(aliases))
	for _, alias := range aliases {
		repoOptions = append(repoOptions, map[string]any{
			"text":  map[string]any{"tag": "plain_text", "content": alias},
			"value": alias,
		})
	}
	repoSelect := map[string]any{
		"tag":         "select_static",
		"name":        "repo_alias",
		"required":    true,
		"placeholder": map[string]any{"tag": "plain_text", "content": "选择目标仓库"},
		"options":     repoOptions,
	}
	if len(aliases) == 1 {
		repoSelect["initial_option"] = aliases[0]
	}

	modeSelect := map[string]any{
		"tag":            "select_static",
		"name":           "mode",
		"initial_option": "feature",
		"placeholder":    map[string]any{"tag": "plain_text", "content": "选择流程模板"},
		"options": []map[string]any{
			{"text": map[string]any{"tag": "plain_text", "content": "功能开发"}, "value": "feature"},
			{"text": map[string]any{"tag": "plain_text", "content": "功能开发（含设计评审）"}, "value": "feature_design"},
			{"text": map[string]any{"tag": "plain_text", "content": "缺陷修复"}, "value": "bug"},
		},
	}

	goalInput := map[string]any{
		"tag":         "input",
		"name":        "goal",
		"required":    true,
		"label":       map[string]any{"tag": "plain_text", "content": "任务目标"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "描述目标与验收条件（支持语音转文字）"},
	}

	targetFilesInput := map[string]any{
		"tag":         "input",
		"name":        "target_files",
		"required":    false,
		"label":       map[string]any{"tag": "plain_text", "content": "涉及路径（可选）"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "可选，如 internal/serve/**（留空走全局规则）"},
	}

	submitBtn := map[string]any{
		"tag":         "button",
		"name":        "submit_create",
		"action_type": "form_submit",
		"type":        "primary",
		"text":        map[string]any{"tag": "plain_text", "content": "创建并启动"},
		"value": map[string]string{
			"fuga_action": "create_task",
		},
	}

	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "blue",
			"title":    map[string]any{"tag": "plain_text", "content": "新建 Fuga 任务"},
		},
		"elements": []map[string]any{
			{
				"tag":  "form",
				"name": "fuga_create_form",
				"elements": []map[string]any{
					repoSelect,
					modeSelect,
					goalInput,
					targetFilesInput,
					submitBtn,
				},
			},
		},
	}
}

// BuildCreateTaskResultCard builds a static result card replacing the create-task form after
// submission (either while cloning asynchronously or once task initialization finishes).
func BuildCreateTaskResultCard(title, template, bodyMarkdown, note string) map[string]any {
	if strings.TrimSpace(template) == "" {
		template = "blue"
	}
	elements := []map[string]any{
		{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": bodyMarkdown}},
	}
	if trimmed := strings.TrimSpace(note); trimmed != "" {
		elements = append(elements, map[string]any{
			"tag": "note",
			"elements": []map[string]any{
				{"tag": "plain_text", "content": trimmed},
			},
		})
	}
	return map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": template,
			"title":    map[string]any{"tag": "plain_text", "content": title},
		},
		"elements": elements,
	}
}

func marshalCard(card map[string]any) (string, error) {
	raw, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("feishu: marshal card: %w", err)
	}
	return string(raw), nil
}

// BuildCardObject builds the Card JSON 1.0 object map. When actionNote is empty, state-aware
// interactive action buttons (Resume / Export / Export --force with confirm modal) are attached;
// when actionNote is non-empty, action buttons are omitted and a status note is rendered instead.
func BuildCardObject(n serve.Notification, actionNote string) map[string]any {
	var b strings.Builder
	status := "任务更新"
	if n.TaskStatus != "" {
		status = presentation.TaskStatusLabel(n.TaskStatus)
	}
	title := fmt.Sprintf("%s · %s", n.TaskID, status)
	b.WriteString("**" + escapeMarkdown(title) + "**\n")
	if n.Stage != "" {
		fmt.Fprintf(&b, "阶段：%s\n", escapeMarkdown(presentation.StageLabel(n.Stage)))
	}
	fmt.Fprintf(&b, "事件：%s · 序号 %d\n", escapeMarkdown(presentation.EventLabel(n.Event)), n.TransitionSeq)
	if n.QualityStatus != "" {
		fmt.Fprintf(&b, "质量结论：%s\n", escapeMarkdown(presentation.QualityStatusLabel(n.QualityStatus)))
	}
	if diagnosis := presentation.Diagnostic(n.ReasonCode, n.Summary); diagnosis != "" {
		b.WriteString("\n" + escapeMarkdown(diagnosis) + "\n")
	}
	if len(n.Blocking) > 0 {
		b.WriteString("\n**阻塞项**\n")
		for _, it := range n.Blocking {
			fmt.Fprintf(&b, "- %s · %s · %s · %s（报告尝试 %s）\n",
				escapeMarkdown(presentation.StageLabel(it.Stage)),
				escapeMarkdown(presentation.SeverityLabel(it.Severity)),
				escapeMarkdown(it.FindingID), escapeMarkdown(it.Claim), escapeMarkdown(it.AttemptID),
			)
		}
	}
	if isAbsoluteURL(n.ConsoleURL) {
		b.WriteString("\n[" + "打开控制台" + "](" + n.ConsoleURL + ")")
	}

	elements := []map[string]any{
		{"tag": "div", "text": map[string]any{"tag": "lark_md", "content": b.String()}},
	}

	if note := strings.TrimSpace(actionNote); note != "" {
		elements = append(elements, map[string]any{
			"tag": "note",
			"elements": []map[string]any{
				{"tag": "plain_text", "content": note},
			},
		})
	} else {
		if actions := buildCardActions(n); len(actions) > 0 {
			elements = append(elements, map[string]any{
				"tag":     "action",
				"actions": actions,
			})
		}
		if n.TaskID != "" && len(n.Blocking) > 0 && n.TaskStatus != "RUNNING" {
			elements = append(elements,
				map[string]any{"tag": "hr"},
				buildIgnoreBlockingForm(n),
			)
		}
	}

	return map[string]any{
		"config":   map[string]any{"wide_screen_mode": true},
		"header":   map[string]any{"template": headerColor(n), "title": map[string]any{"tag": "plain_text", "content": title}},
		"elements": elements,
	}
}

func buildIgnoreBlockingForm(n serve.Notification) map[string]any {
	options := make([]map[string]any, 0, len(n.Blocking))
	for _, it := range n.Blocking {
		label := fmt.Sprintf("[%s] %s: %s", presentation.SeverityLabel(it.Severity), it.FindingID, truncateRunes(it.Claim, 40))
		options = append(options, map[string]any{
			"text":  map[string]any{"tag": "plain_text", "content": label},
			"value": it.AttemptID + "|" + it.FindingID,
		})
	}
	findingSelect := map[string]any{
		"tag":         "select_static",
		"name":        "finding_target",
		"required":    true,
		"placeholder": map[string]any{"tag": "plain_text", "content": "选择要忽略的阻塞项"},
		"options":     options,
	}
	if len(n.Blocking) == 1 {
		findingSelect["initial_option"] = n.Blocking[0].AttemptID + "|" + n.Blocking[0].FindingID
	}

	reasonInput := map[string]any{
		"tag":         "input",
		"name":        "reason",
		"required":    true,
		"label":       map[string]any{"tag": "plain_text", "content": "忽略原因"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "填写忽略原因（如：已人工核实为误报）"},
	}

	submitBtn := map[string]any{
		"tag":         "button",
		"name":        "submit_ignore",
		"action_type": "form_submit",
		"type":        "default",
		"text":        map[string]any{"tag": "plain_text", "content": "忽略所选阻塞项"},
		"value": map[string]string{
			"fuga_action":    "ignore",
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
		},
	}

	return map[string]any{
		"tag":  "form",
		"name": "fuga_ignore_form",
		"elements": []map[string]any{
			findingSelect,
			reasonInput,
			submitBtn,
		},
	}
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

// buildCardActions builds interactive buttons matching docs/TECH_DESIGN.md §8.1 and Q-009.
func buildCardActions(n serve.Notification) []map[string]any {
	if n.TaskID == "" || n.TaskStatus == "RUNNING" {
		return nil
	}
	seqStr := strconv.FormatInt(n.TransitionSeq, 10)
	var actions []map[string]any

	if n.TaskStatus == "WAITING_USER" || n.TaskStatus == "FAILED" {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "primary",
			"text": map[string]any{"tag": "plain_text", "content": "恢复任务"},
			"value": map[string]string{
				"fuga_action":    "resume",
				"task_id":        n.TaskID,
				"transition_seq": seqStr,
				"force":          "false",
			},
		})
	}

	if n.CandidateAvailable {
		cleanPass := n.TaskStatus == "COMPLETED" &&
			(n.QualityStatus == "PASSED" || n.QualityStatus == "ACCEPTED_WITH_RISKS")
		if cleanPass {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": "default",
				"text": map[string]any{"tag": "plain_text", "content": "导出补丁"},
				"value": map[string]string{
					"fuga_action":    "export",
					"task_id":        n.TaskID,
					"transition_seq": seqStr,
					"force":          "false",
				},
			})
		} else {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": "danger",
				"text": map[string]any{"tag": "plain_text", "content": "强制导出"},
				"value": map[string]string{
					"fuga_action":    "export",
					"task_id":        n.TaskID,
					"transition_seq": seqStr,
					"force":          "true",
				},
				"confirm": map[string]any{
					"title": map[string]any{"tag": "plain_text", "content": "确认强制导出候选？"},
					"text":  map[string]any{"tag": "plain_text", "content": "强制导出将重建并校验 candidate.patch，交付报告会记录实际的任务状态与质量结论。"},
				},
			})
		}
	}

	return actions
}

// headerColor picks a card header color reflecting task status severity.
func headerColor(n serve.Notification) string {
	switch n.TaskStatus {
	case "FAILED":
		return "red"
	case "COMPLETED":
		return "green"
	case "WAITING_USER":
		return "orange"
	default:
		if len(n.Blocking) > 0 {
			return "red"
		}
		return "blue"
	}
}

// escapeMarkdown neutralizes characters that could break lark_md rendering of untrusted task text.
// Claims frequently contain Go snippets (chan<-, map<K,V>, *ptr); unescaped angle brackets/brackets
// would be parsed as rich-text tags, so they are escaped along with emphasis markers.
func escapeMarkdown(s string) string {
	replacer := strings.NewReplacer(
		"[", "\\[", "]", "\\]",
		"<", "\\<", ">", "\\>",
		"*", "\\*", "_", "\\_",
		"`", "\\`",
	)
	return replacer.Replace(s)
}

// isAbsoluteURL reports whether s is an http(s) URL suitable for a lark_md link. Relative paths are
// rejected because Feishu requires absolute URLs and an external notification has no request context.
func isAbsoluteURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

func buildStrPtr(s string) *string { return &s }
