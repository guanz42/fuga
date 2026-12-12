// Package feishu is the edge adapter that connects the Fuga remote control plane to a Feishu
// (Lark) self-built app via an outbound message card notifier and an inbound WebSocket long
// connection. Per ADR-002 only this edge package may import the Feishu SDK; all core packages and
// internal/serve remain Go-standard-library-only.
package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const (
	receiveIDTypeOpenID = "open_id"
	receiveIDTypeChatID = "chat_id"
)

// CardNotifier delivers Fuga transition notifications to a Feishu chat as interactive message
// cards. It implements both serve.Notifier and serve.ProgressNotifier.
type CardNotifier struct {
	client      *lark.Client
	receiveID   string // default notify_chat_id (group) or open_id; may be empty if per-task routing is used
	receiveType string // receiveIDTypeChatID / receiveIDTypeOpenID
}

// NewCardNotifier builds a CardNotifier from app credentials and an optional default target chat id.
// When notifyChatID is empty, outbound cards rely on per-task originating chat routing.
// Target IDs starting with "oc_" are treated as group chat_id, else as open_id.
func NewCardNotifier(appID, appSecret, notifyChatID string) (*CardNotifier, error) {
	appID = strings.TrimSpace(appID)
	appSecret = strings.TrimSpace(appSecret)
	notifyChatID = strings.TrimSpace(notifyChatID)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("feishu: app_id and app_secret are required")
	}
	return &CardNotifier{
		client:      newLarkClient(appID, appSecret),
		receiveID:   notifyChatID,
		receiveType: receiveIDTypeFor(notifyChatID),
	}, nil
}

func receiveIDTypeFor(id string) string {
	if strings.HasPrefix(id, "oc_") {
		return receiveIDTypeChatID
	}
	return receiveIDTypeOpenID
}

// Name implements serve.Notifier.
func (c *CardNotifier) Name() string { return "feishu" }

// Notify sends an interactive card describing the notification.
func (c *CardNotifier) Notify(ctx context.Context, n serve.Notification) error {
	_, err := c.SendAndTrack(ctx, n)
	return err
}

// SendAndTrack implements serve.ProgressNotifier, sending either a progress or alert card and
// returning the created Feishu message_id for subsequent in-place patching.
func (c *CardNotifier) SendAndTrack(ctx context.Context, n serve.Notification) (string, error) {
	targetID := strings.TrimSpace(n.TargetChatID)
	if targetID == "" {
		targetID = c.receiveID
	}
	if targetID == "" {
		return "", fmt.Errorf("feishu: no target chat_id or default notify_chat_id configured")
	}
	var content string
	var err error
	if n.DeliveryMode == serve.DeliveryModeProgress {
		content, err = BuildProgressCardContent(n)
	} else {
		content, err = BuildCardContent(n)
	}
	if err != nil {
		return "", err
	}
	return sendInteractiveCard(
		ctx,
		c.client,
		receiveIDTypeFor(targetID),
		targetID,
		content,
	)
}

// NewSDKPushCardFunc sends interactive cards to the clicking user's bot conversation.
func NewSDKPushCardFunc(client *lark.Client) PushCardFunc {
	return func(ctx context.Context, openID, cardJSON string) error {
		_, err := sendInteractiveCard(
			ctx,
			client,
			receiveIDTypeOpenID,
			openID,
			cardJSON,
		)
		return err
	}
}

func sendInteractiveCard(
	ctx context.Context,
	client *lark.Client,
	receiveType string,
	receiveID string,
	content string,
) (string, error) {
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(receiveType).
		Body(&larkim.CreateMessageReqBody{
			ReceiveId: buildStrPtr(receiveID),
			MsgType:   buildStrPtr(larkim.MsgTypeInteractive),
			Content:   buildStrPtr(content),
		}).
		Build()
	resp, err := client.Im.Message.Create(ctx, req)
	if err != nil {
		return "", fmt.Errorf("feishu: send card: %w", err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("feishu: send card failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	if resp.Data != nil && resp.Data.MessageId != nil {
		return *resp.Data.MessageId, nil
	}
	return "", nil
}

// PatchProgress implements serve.ProgressNotifier by updating an existing progress card in place.
func (c *CardNotifier) PatchProgress(ctx context.Context, messageID string, n serve.Notification) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return fmt.Errorf("feishu: progress message_id is empty")
	}
	content, err := BuildProgressCardContent(n)
	if err != nil {
		return err
	}
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(content).
			Build()).
		Build()
	resp, err := c.client.Im.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu: patch progress card: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu: patch progress card failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

// BuildCardContent returns the JSON-encoded interactive alert/terminal card content (with
// state-aware action buttons per docs/TECH_DESIGN.md §8.1). Exported for unit testing.
func BuildCardContent(n serve.Notification) (string, error) {
	return marshalCard(BuildCardObject(n, ""))
}

// BuildProgressCardContent returns the JSON-encoded live-updated task progress card content.
func BuildProgressCardContent(n serve.Notification) (string, error) {
	return marshalCard(BuildProgressCardObject(n, ""))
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
	return buildCreateTaskCard(aliases, "create_task")
}

func buildCreateTaskCard(aliases []string, action string) map[string]any {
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
			{"text": map[string]any{"tag": "plain_text", "content": "功能开发（设计评审后暂停确认）"}, "value": "feature_design_pause"},
			{"text": map[string]any{"tag": "plain_text", "content": "缺陷修复"}, "value": "bug"},
		},
	}

	titleInput := map[string]any{
		"tag":         "input",
		"name":        "title",
		"required":    false,
		"label":       map[string]any{"tag": "plain_text", "content": "任务标题（可选）"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "留空自动取任务目标首行"},
	}

	goalInput := map[string]any{
		"tag":         "input",
		"name":        "goal",
		"required":    true,
		"label":       map[string]any{"tag": "plain_text", "content": "任务目标"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "描述目标与验收条件（支持语音转文字）"},
	}

	baseRefInput := map[string]any{
		"tag":         "input",
		"name":        "base_ref",
		"required":    false,
		"label":       map[string]any{"tag": "plain_text", "content": "基线引用（可选）"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "留空默认 HEAD（支持本地分支或提交 SHA）"},
	}

	testCmdInput := map[string]any{
		"tag":         "input",
		"name":        "test_cmd",
		"required":    false,
		"label":       map[string]any{"tag": "plain_text", "content": "验证命令（可选）"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "留空使用仓库默认验证命令"},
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
			"fuga_action": action,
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
					titleInput,
					goalInput,
					baseRefInput,
					testCmdInput,
					targetFilesInput,
					submitBtn,
				},
			},
		},
	}
}

// BuildCreateTaskResultCard builds a static result card replacing the create-task form after
// submission (either while initializing asynchronously or once task initialization finishes).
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

func cardHeaderTitle(n serve.Notification) string {
	status := "任务更新"
	if n.TaskStatus != "" {
		status = presentation.TaskStatusLabel(n.TaskStatus)
	}
	if title := strings.TrimSpace(n.TaskTitle); title != "" {
		return fmt.Sprintf("%s · %s", truncateRunes(title, 36), status)
	}
	return fmt.Sprintf("%s · %s", n.TaskID, status)
}

// BuildProgressCardObject renders the live-updated main task progress card (Scheme A) with stage
// timeline, executing Agent/Model bindings, usage metrics, and an optional Cancel button while running.
func BuildProgressCardObject(n serve.Notification, actionNote string) map[string]any {
	headerTitle := cardHeaderTitle(n)
	var b strings.Builder
	b.WriteString("**" + escapeMarkdown(headerTitle) + "**\n")
	if n.TaskID != "" {
		fmt.Fprintf(&b, "任务 ID：`%s`\n", escapeMarkdown(n.TaskID))
	}
	if modelLine := formatModelLine(n); modelLine != "" {
		fmt.Fprintf(&b, "Agent 模型：%s\n", escapeMarkdown(modelLine))
	}
	if n.Stage != "" {
		stageLine := presentation.StageLabel(n.Stage)
		if n.StageExecutor != "" {
			stageLine += " · " + n.StageExecutor
		}
		fmt.Fprintf(&b, "当前阶段：%s\n", escapeMarkdown(stageLine))
	}
	appendConclusions(&b, n)
	if metrics := formatMetricsLine(n); metrics != "" {
		fmt.Fprintf(&b, "%s\n", escapeMarkdown(metrics))
	}
	if len(n.StageTimeline) > 0 {
		b.WriteString("\n**阶段进度**\n")
		for _, item := range n.StageTimeline {
			icon := timelineIcon(item.Status)
			line := fmt.Sprintf("%s %s", icon, presentation.StageLabel(item.Stage))
			if item.Executor != "" {
				line += " · " + item.Executor
			}
			if item.DurationMS > 0 {
				line += "（" + formatDurationMS(item.DurationMS) + "）"
			}
			b.WriteString("- " + escapeMarkdown(line) + "\n")
		}
	}
	fmt.Fprintf(&b, "\n最新事件：%s · 序号 %d\n", escapeMarkdown(presentation.EventLabel(n.Event)), n.TransitionSeq)
	appendDiagnosticAndSummary(&b, n)
	if strings.TrimSpace(n.DesignReviewSummary) != "" {
		b.WriteString("\n**设计评审结论**\n")
		b.WriteString(escapeMarkdown(truncateRunes(n.DesignReviewSummary, 400)))
		b.WriteString("\n")
	}
	if strings.TrimSpace(n.DesignPreview) != "" {
		b.WriteString("\n**设计方案概要**\n")
		b.WriteString(escapeMarkdown(truncateRunesPreserveNewlines(n.DesignPreview, 650)))
		b.WriteString("\n")
	}
	if n.DeliveryBranch != "" {
		fmt.Fprintf(&b, "\n**本地提交**：分支 `%s`（`%s`，未 push）\n",
			escapeMarkdown(n.DeliveryBranch), escapeMarkdown(shortCommitSHA(n.DeliveryCommitSHA)))
	}
	appendEvidenceLink(&b, n)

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
	} else if n.TaskID != "" && n.TaskStatus == "RUNNING" && n.CanCancel && !n.Stale {
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": []map[string]any{buildCancelButton(n)},
		})
	}

	return map[string]any{
		"config":   map[string]any{"wide_screen_mode": true},
		"header":   map[string]any{"template": headerColor(n), "title": map[string]any{"tag": "plain_text", "content": headerTitle}},
		"elements": elements,
	}
}

// BuildCardObject builds the Card JSON 1.0 object map for alert/terminal notifications. When
// actionNote is empty, state-aware interactive action buttons (Resume / Commit / Branch / Export /
// Cancel) and inline ignore form are attached; when actionNote is non-empty, controls are removed.
func BuildCardObject(n serve.Notification, actionNote string) map[string]any {
	card := BuildCreateTaskResultCard(cardHeaderTitle(n), headerColor(n), taskCardMarkdown(n), actionNote)
	if strings.TrimSpace(actionNote) != "" || n.Stale {
		return card
	}
	elements := card["elements"].([]map[string]any)
	if actions := buildCardActions(n); len(actions) > 0 {
		elements = append(elements, actionRow(actions...))
	}
	if n.TaskID != "" && len(n.Blocking) > 0 && n.TaskStatus != "RUNNING" {
		elements = append(elements, map[string]any{"tag": "hr"}, buildIgnoreBlockingForm(n, nil))
	} else if n.TaskID != "" && n.IsDesignConfirm && n.TaskStatus == "WAITING_USER" && len(n.Blocking) == 0 {
		elements = append(elements, map[string]any{"tag": "hr"}, buildDesignFeedbackForm(n, nil))
	}
	card["elements"] = elements
	return card
}

func taskCardMarkdown(n serve.Notification) string {
	var b strings.Builder
	title := cardHeaderTitle(n)
	b.WriteString("**" + escapeMarkdown(title) + "**\n")
	if n.TaskID != "" {
		fmt.Fprintf(&b, "任务 ID：`%s`\n", escapeMarkdown(n.TaskID))
	}
	if n.Stage != "" {
		stageText := presentation.StageLabel(n.Stage)
		if n.StageDurationMS > 0 {
			stageText += "（耗时 " + formatDurationMS(n.StageDurationMS) + "）"
		}
		fmt.Fprintf(&b, "阶段：%s\n", escapeMarkdown(stageText))
	}
	if n.StageExecutor != "" {
		fmt.Fprintf(&b, "执行者：%s\n", escapeMarkdown(n.StageExecutor))
	}
	if modelLine := formatModelLine(n); modelLine != "" {
		fmt.Fprintf(&b, "Agent 模型：%s\n", escapeMarkdown(modelLine))
	}
	fmt.Fprintf(&b, "事件：%s · 序号 %d\n", escapeMarkdown(presentation.EventLabel(n.Event)), n.TransitionSeq)
	appendConclusions(&b, n)
	if metrics := formatMetricsLine(n); metrics != "" {
		fmt.Fprintf(&b, "%s\n", escapeMarkdown(metrics))
	}
	appendDiagnosticAndSummary(&b, n)
	if strings.TrimSpace(n.DesignReviewSummary) != "" {
		b.WriteString("\n**设计评审结论**\n")
		b.WriteString(escapeMarkdown(truncateRunes(n.DesignReviewSummary, 400)))
		b.WriteString("\n")
	}
	if strings.TrimSpace(n.DesignPreview) != "" {
		b.WriteString("\n**设计方案概要**\n")
		b.WriteString(escapeMarkdown(truncateRunesPreserveNewlines(n.DesignPreview, 650)))
		b.WriteString("\n")
	}
	if n.DeliveryBranch != "" {
		fmt.Fprintf(&b, "\n**本地提交**：分支 `%s`（`%s`，未 push）\n",
			escapeMarkdown(n.DeliveryBranch), escapeMarkdown(shortCommitSHA(n.DeliveryCommitSHA)))
	}
	if len(n.Blocking) > 0 {
		b.WriteString("\n**阻塞项**\n")
		for _, it := range n.Blocking {
			fmt.Fprintf(&b, "- %s · %s · %s · %s（报告尝试 %s）\n",
				escapeMarkdown(presentation.StageLabel(it.Stage)),
				escapeMarkdown(presentation.SeverityLabel(it.Severity)),
				escapeMarkdown(it.FindingID), escapeMarkdown(blockingClaim(it.Claim)), escapeMarkdown(it.AttemptID),
			)
		}
	}
	appendEvidenceLink(&b, n)

	return b.String()
}

func appendConclusions(b *strings.Builder, n serve.Notification) {
	fmt.Fprintf(b, "质量结论：%s\n", escapeMarkdown(presentation.QualityStatusLabel(n.QualityStatus)))
	fmt.Fprintf(b, "工程验证：%s\n", verificationConclusionText(n.VerificationConclusion, n.VerificationHistorical))
}

func verificationConclusionText(conclusion serve.VerificationConclusion, historical bool) string {
	switch conclusion {
	case serve.VerificationRunning:
		return "验证进行中"
	case serve.VerificationFailed:
		return "验证未通过"
	case serve.VerificationUnconfirmed:
		return "未确认测试执行"
	case serve.VerificationPassed:
		return "验证通过"
	case serve.VerificationCancelled:
		return "验证已取消"
	default:
		if historical {
			return "暂无该事件的验证结论"
		}
		return "暂无当前验证结论"
	}
}

func appendEvidenceLink(b *strings.Builder, n serve.Notification) {
	if isAbsoluteURL(n.ConsoleURL) {
		b.WriteString("\n[打开控制台](" + n.ConsoleURL + ")")
		return
	}
	if n.TaskStatus == state.TaskCompleted || (n.CandidateAvailable && n.TaskStatus != state.TaskRunning) {
		b.WriteString("\n详细证据请在运行 Fuga 的主机上查看此任务的产物。")
	}
}

func appendDiagnosticAndSummary(b *strings.Builder, n serve.Notification) {
	diagnosis := presentation.ReasonText(n.ReasonCode)
	if n.IsVerificationEvent() {
		diagnosis = verificationDiagnostic(n)
	}
	if diagnosis != "" {
		b.WriteString("\n" + escapeMarkdown(diagnosis) + "\n")
	}

	// ADR-006 requires a bounded excerpt until the Q-010 exception is approved.
	if raw := strings.TrimSpace(n.Summary); raw != "" && raw != diagnosis {
		prefix := ""
		if diagnosis != "" {
			prefix = "详情："
		}
		b.WriteString(prefix + escapeMarkdown(truncateRunes(raw, 300)) + "\n")
	}
}

func verificationDiagnostic(n serve.Notification) string {
	switch n.ReasonCode {
	case state.ReasonVerificationCommandMissing, state.ReasonVerificationWorkspaceChanged,
		state.ReasonVerificationExecutionFailed, state.ReasonVerificationExecutionUnconfirmed,
		state.ReasonVerificationPassed, state.ReasonWorkspaceCheckpointMismatch, state.ReasonTaskCancelled:
		return presentation.ReasonText(n.ReasonCode)
	}
	switch n.Event {
	case "stage_started":
		return "已开始工程验证。"
	case "stage_completed":
		return "工程验证阶段已结束。"
	case "verification_failed":
		return "工程验证未满足通过条件，请查看控制台或本地验证日志。"
	case "verification_tamper":
		return presentation.ReasonText(state.ReasonVerificationWorkspaceChanged)
	case "workspace_dirty":
		return presentation.ReasonText(state.ReasonWorkspaceCheckpointMismatch)
	case "task_cancelled":
		return presentation.ReasonText(state.ReasonTaskCancelled)
	default:
		return "工程验证状态已更新，详细原因请查阅验证证据。"
	}
}

func blockingClaim(claim string) string {
	return truncateRunes(strings.Join(strings.Fields(claim), " "), 160)
}

func formatModelLine(n serve.Notification) string {
	var parts []string
	if n.DevModel != "" {
		parts = append(parts, "开发 "+n.DevModel)
	}
	if n.ReviewModel != "" {
		parts = append(parts, "评审 "+n.ReviewModel)
	}
	return strings.Join(parts, " · ")
}

func formatMetricsLine(n serve.Notification) string {
	var parts []string
	if n.MaxRevisions > 0 || n.DesignRevision > 0 || n.CodeRevision > 0 {
		parts = append(parts, fmt.Sprintf("修订：设计 %d/%d · 代码 %d/%d", n.DesignRevision, n.MaxRevisions, n.CodeRevision, n.MaxRevisions))
	}
	if n.MaxAgentCalls > 0 || n.AgentCallsUsed > 0 {
		parts = append(parts, fmt.Sprintf("模型调用：%d/%d", n.AgentCallsUsed, n.MaxAgentCalls))
	}
	if n.TokensUsed != nil {
		parts = append(parts, fmt.Sprintf("词元：%d", *n.TokensUsed))
	}
	if n.CostUSD != nil {
		parts = append(parts, fmt.Sprintf("费用：$%.4f", *n.CostUSD))
	}
	return strings.Join(parts, " | ")
}

func timelineIcon(status string) string {
	switch status {
	case "done":
		return "✅"
	case "running":
		return "🔄"
	case "needs_fix":
		return "🔁"
	case "blocked":
		return "⚠️"
	default:
		return "⏳"
	}
}

func formatDurationMS(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	sec := ms / 1000
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm%ds", sec/60, sec%60)
}

func shortCommitSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if len(sha) <= 12 {
		return sha
	}
	return sha[:12]
}

func buildIgnoreBlockingForm(n serve.Notification, extra map[string]string) map[string]any {
	options := make([]map[string]any, 0, len(n.Blocking))
	for _, it := range n.Blocking {
		label := fmt.Sprintf(
			"[%s] %s（%s）: %s",
			presentation.SeverityLabel(it.Severity),
			it.FindingID,
			it.AttemptID,
			truncateRunes(blockingClaim(it.Claim), 40),
		)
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
		"confirm": cardConfirm("确认忽略所选评审项？", "该操作会记录忽略原因并影响任务质量结论。"),
	}
	maps.Copy(submitBtn["value"].(map[string]string), extra)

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

func buildDesignFeedbackForm(n serve.Notification, extra map[string]string) map[string]any {
	feedbackInput := map[string]any{
		"tag":         "input",
		"name":        "feedback",
		"required":    true,
		"label":       map[string]any{"tag": "plain_text", "content": "设计修改意见"},
		"placeholder": map[string]any{"tag": "plain_text", "content": "输入需要调整的架构/契约意见，提交后写入 decision.md 并自动重写设计"},
	}
	submitBtn := map[string]any{
		"tag":         "button",
		"name":        "submit_design_feedback",
		"action_type": "form_submit",
		"type":        "default",
		"text":        map[string]any{"tag": "plain_text", "content": "提交意见并重写设计"},
		"value": map[string]string{
			"fuga_action":    "design_feedback",
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
		},
		"confirm": cardConfirm("确认提交设计意见？", "将写入设计意见并触发任务重新执行。"),
	}
	maps.Copy(submitBtn["value"].(map[string]string), extra)
	return map[string]any{
		"tag":  "form",
		"name": "fuga_design_feedback_form",
		"elements": []map[string]any{
			feedbackInput,
			submitBtn,
		},
	}
}

// BuildDocumentPreviewCard renders a read-only Feishu card carrying a chunk of the current design.
func BuildDocumentPreviewCard(title, contentMarkdown, note string) (string, error) {
	return marshalCard(BuildCreateTaskResultCard(title, "blue", contentMarkdown, note))
}

func buildCancelButton(n serve.Notification) map[string]any {
	return map[string]any{
		"tag":  "button",
		"type": "danger",
		"text": map[string]any{"tag": "plain_text", "content": "中止任务"},
		"value": map[string]string{
			"fuga_action":    "cancel",
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
		},
		"confirm": map[string]any{
			"title": map[string]any{"tag": "plain_text", "content": "确认中止正在运行的任务？"},
			"text":  map[string]any{"tag": "plain_text", "content": "将安全停止当前阶段子进程组并暂停任务，后续可随时恢复继续。"},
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

func truncateRunesPreserveNewlines(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// buildCardActions builds interactive buttons matching docs/TECH_DESIGN.md §8.1, Q-009, and ADR-006.
func buildCardActions(n serve.Notification) []map[string]any {
	if n.TaskID == "" {
		return nil
	}
	if n.TaskStatus == "RUNNING" {
		if n.CanCancel {
			return []map[string]any{buildCancelButton(n)}
		}
		return nil
	}
	seqStr := strconv.FormatInt(n.TransitionSeq, 10)
	var actions []map[string]any

	if n.TaskStatus == "WAITING_USER" || n.TaskStatus == "FAILED" {
		resumeLabel := "恢复任务"
		if n.IsDesignConfirm && n.TaskStatus == "WAITING_USER" {
			resumeLabel = "确认设计并进入开发"
		}
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "primary",
			"text": map[string]any{"tag": "plain_text", "content": resumeLabel},
			"value": map[string]string{
				"fuga_action":    "resume",
				"task_id":        n.TaskID,
				"transition_seq": seqStr,
				"force":          "false",
			},
		})
		if n.IsDesignConfirm && n.TaskStatus == "WAITING_USER" {
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": "default",
				"text": map[string]any{"tag": "plain_text", "content": "查看完整设计稿"},
				"value": map[string]string{
					"fuga_action":    "preview",
					"kind":           "design",
					"task_id":        n.TaskID,
					"transition_seq": seqStr,
				},
			})
		}
	}

	if n.CandidateAvailable {
		cleanPass := n.TaskStatus == "COMPLETED" &&
			(n.QualityStatus == "PASSED" || n.QualityStatus == "ACCEPTED_WITH_RISKS")
		if cleanPass {
			if n.DeliveryBranch == "" {
				actions = append(actions, map[string]any{
					"tag":  "button",
					"type": "primary",
					"text": map[string]any{"tag": "plain_text", "content": "本地合并提交"},
					"value": map[string]string{
						"fuga_action":    "commit_local",
						"task_id":        n.TaskID,
						"transition_seq": seqStr,
						"mode":           "merge",
					},
					"confirm": map[string]any{
						"title": map[string]any{"tag": "plain_text", "content": "确认本地合并提交？"},
						"text":  map[string]any{"tag": "plain_text", "content": "将已校验补丁合入原仓库当前本地分支并执行 git commit（仅本地提交，不执行 push）。"},
					},
				})
				actions = append(actions, map[string]any{
					"tag":  "button",
					"type": "default",
					"text": map[string]any{"tag": "plain_text", "content": "新建本地分支"},
					"value": map[string]string{
						"fuga_action":    "commit_local",
						"task_id":        n.TaskID,
						"transition_seq": seqStr,
						"mode":           "branch",
					},
					"confirm": map[string]any{
						"title": map[string]any{"tag": "plain_text", "content": "确认新建本地分支？"},
						"text":  map[string]any{"tag": "plain_text", "content": "将在原仓库零工作区触碰创建本地分支 fuga/" + n.TaskID + "（不执行 push）。"},
					},
				})
			}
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
	u, err := url.Parse(s)
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}

func buildStrPtr(s string) *string { return &s }
