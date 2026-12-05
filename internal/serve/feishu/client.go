// Package feishu is the edge adapter that connects the Fuga remote control plane to a Feishu
// (Lark) self-built app via an outbound message card notifier and an inbound WebSocket long
// connection. Per ADR-002 only this edge package may import the Feishu SDK; all core packages and
// internal/serve remain Go-standard-library-only.
package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/serve"
)

// CardNotifier delivers Fuga transition notifications to a Feishu chat as interactive message
// cards. It implements serve.Notifier.
type CardNotifier struct {
	client      *lark.Client
	receiveID   string // notify_chat_id (group) or open_id
	receiveType string // larkim.ReceiveIdTypeChatId / ReceiveIdTypeOpenId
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
	receiveType := larkim.ReceiveIdTypeOpenId
	if strings.HasPrefix(notifyChatID, "oc_") {
		receiveType = larkim.ReceiveIdTypeChatId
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

// BuildCardContent returns the JSON-encoded interactive card content for a notification. Exported
// for unit testing without network access.
func BuildCardContent(n serve.Notification) (string, error) {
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

	card := map[string]any{
		"config":   map[string]any{"wide_screen_mode": true},
		"header":   map[string]any{"template": headerColor(n), "title": map[string]any{"tag": "plain_text", "content": title}},
		"elements": elements,
	}
	raw, err := json.Marshal(card)
	if err != nil {
		return "", fmt.Errorf("feishu: marshal card: %w", err)
	}
	return string(raw), nil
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
