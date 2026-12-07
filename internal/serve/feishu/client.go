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
		client:      lark.NewClient(appID, appSecret, lark.WithReqTimeout(sdkReqTimeout)),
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
// buttons per TECH_DESIGN_v0.3.md §2.2). Exported for unit testing without network access.
func BuildCardContent(n serve.Notification) (string, error) {
	return marshalCard(BuildCardObject(n, ""))
}

// BuildResolvedCardContent returns a JSON-encoded card with action buttons removed and an outcome
// or expiration note appended (used when updating cards after button execution or expiration).
func BuildResolvedCardContent(n serve.Notification, actionNote string) (string, error) {
	return marshalCard(BuildCardObject(n, actionNote))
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
	title := fmt.Sprintf("%s · %s", n.TaskID, firstNonEmpty(n.TaskStatus, "UPDATE"))
	b.WriteString("**" + escapeMarkdown(title) + "**\n")
	if n.Stage != "" {
		b.WriteString(fmt.Sprintf("stage: %s\n", n.Stage))
	}
	line := fmt.Sprintf("event: %s · seq %d", n.Event, n.TransitionSeq)
	b.WriteString(escapeMarkdown(line) + "\n")
	if n.QualityStatus != "" {
		b.WriteString(fmt.Sprintf("quality: %s\n", n.QualityStatus))
	}
	if n.Summary != "" {
		b.WriteString("\n" + escapeMarkdown(n.Summary) + "\n")
	}
	if len(n.Blocking) > 0 {
		b.WriteString("\n**Blocking findings**\n")
		for _, it := range n.Blocking {
			b.WriteString(fmt.Sprintf("- [%s] %s %s — %s (`%s`)\n",
				escapeMarkdown(it.Severity), escapeMarkdown(it.FindingID), escapeMarkdown(it.Claim),
				"report", it.AttemptID))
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
		if len(n.Blocking) > 0 {
			elements = append(elements, map[string]any{
				"tag": "note",
				"elements": []map[string]any{
					{"tag": "plain_text", "content": "如需忽略阻塞项，请回复：ignore " + n.TaskID + " <finding-id> --reason \"原因\" --report <attempt-id>"},
				},
			})
		}
	}

	return map[string]any{
		"config":   map[string]any{"wide_screen_mode": true},
		"header":   map[string]any{"template": headerColor(n), "title": map[string]any{"tag": "plain_text", "content": title}},
		"elements": elements,
	}
}

// buildCardActions builds interactive buttons matching TECH_DESIGN_v0.3.md §2.2 and Q-009.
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
			"text": map[string]any{"tag": "plain_text", "content": "恢复任务 (Resume)"},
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
				"text": map[string]any{"tag": "plain_text", "content": "导出补丁 (Export)"},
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
				"text": map[string]any{"tag": "plain_text", "content": "强制导出 (--force)"},
				"value": map[string]string{
					"fuga_action":    "export",
					"task_id":        n.TaskID,
					"transition_seq": seqStr,
					"force":          "true",
				},
				"confirm": map[string]any{
					"title": map[string]any{"tag": "plain_text", "content": "确认强制导出未通过候选？"},
					"text":  map[string]any{"tag": "plain_text", "content": "当前候选尚未通过全部质量门禁。强制导出将重建并校验 candidate.patch，按 Q-005 保留原任务状态与质量失败记录。"},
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func buildStrPtr(s string) *string { return &s }
