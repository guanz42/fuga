package mobile

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

// BuildPortalCardDoc builds a single-screen magic portal card when an authorized user sends text
// or clicks a bot menu item in IM, taking them directly into the Mobile PWA Workbench.
func BuildPortalCardDoc(portalURL string) CardDoc {
	verdict := "请在 Fuga 移动工作台发起需求、审阅设计稿、对照代码 Diff 拍板或处置测试失败。"
	var actions []ActionGroup
	if isAbsoluteURL(portalURL) {
		actions = append(actions, ActionGroup{
			Buttons: []ButtonSpec{{
				Label: "打开 Fuga 移动工作台 ↗",
				Style: "primary",
				URL:   portalURL,
			}},
		})
	} else {
		verdict += "\n（请在全局配置设置 remote.console_base_url 或通过 Tailscale 访问工作台）"
	}
	return CardDoc{
		Kind:    CardKindPortal,
		Tone:    ToneAwaitingDecision,
		Title:   "Fuga · 移动研发工作台",
		Badges:  []StatusBadge{{Label: "独立工作台", Tone: ToneAwaitingDecision}},
		Verdict: verdict,
		Actions: actions,
		Footer:  "IM 仅作为关键卡点传呼门铃，不在聊天内维护复杂表单或会话状态。",
	}
}

// BuildTwoStepConfirmCard builds a stateless inline confirmation card for IM platforms without
// native button confirmation popups.
func BuildTwoStepConfirmCard(confirm ConfirmSpec, onConfirm, onCancel ActionPayload) CardDoc {
	confirmedParams := make(map[string]string, len(onConfirm.Params)+1)
	for k, v := range onConfirm.Params {
		confirmedParams[k] = v
	}
	confirmedParams["confirmed"] = "1"
	return CardDoc{
		Kind:    CardKindConfirm,
		Tone:    ToneAwaitingDecision,
		Title:   confirm.Title,
		Verdict: confirm.Text,
		Actions: []ActionGroup{{
			Buttons: []ButtonSpec{
				{
					Label:   "确认执行",
					Style:   "primary",
					Payload: ActionPayload{Action: onConfirm.Action, Params: confirmedParams},
				},
				{
					Label:   "取消",
					Style:   "default",
					Payload: onCancel,
				},
			},
		}},
	}
}

// BuildTaskCardDoc builds a compact 1-screen stateless IM doorbell card for a task checkpoint,
// failure, or delivery sign-off.
func BuildTaskCardDoc(n serve.Notification, actionNote string) CardDoc {
	kind := CardKindAlert
	if n.TaskStatus == state.TaskCompleted || n.DeliveryBranch != "" {
		kind = CardKindDelivery
	}
	doc := CardDoc{
		Kind:     kind,
		Tone:     cardTone(n),
		Title:    cardTitle(n),
		Subtitle: cardSubtitle(n),
		Badges:   dualAxisBadges(n),
		Verdict:  taskVerdict(n),
		Metrics:  buildTaskMetrics(n),
	}

	if diag := formatDiagnosticBlock(n); diag != "" && !n.IsDesignConfirm && n.DeliveryBranch == "" {
		doc.Sections = append(doc.Sections, CardSection{Heading: "状态说明", Markdown: diag})
	}

	if n.DeliveryBranch != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "本地提交凭证",
			Markdown: fmt.Sprintf("分支 `%s` · 提交 `%s`（仅写本地，未执行 push）", n.DeliveryBranch, shortSHA(n.DeliveryCommitSHA, 12)),
		})
	}

	if n.DiffStat != nil {
		md := formatDiffStatLine(n)
		if n.DeliveryBranch == "" && n.DeliveryReadiness != nil && !n.DeliveryReadiness.CanMergeCleanly {
			md += "\n提示：原仓当前存在未提交改动或分支状态不满足直接合并，请进入工作台一键新建本地分支落盘。"
		}
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "变更概览",
			Markdown: md,
		})
	}

	if n.IsDesignConfirm && strings.TrimSpace(n.DesignReviewSummary) != "" {
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  "设计评审结论",
			Markdown: truncateRunes(n.DesignReviewSummary, 280),
		})
	}

	if len(n.Blocking) > 0 {
		limit := min(len(n.Blocking), 3)
		items := make([]BulletItem, 0, limit)
		for _, it := range n.Blocking[:limit] {
			title := fmt.Sprintf("[%s] %s", presentation.SeverityLabel(it.Severity), it.FindingID)
			if it.Location != "" {
				title += " · " + it.Location
			}
			items = append(items, BulletItem{
				Title:    title,
				Subtitle: truncateRunes(it.Claim, 140),
				Badge:    &StatusBadge{Label: presentation.SeverityLabel(it.Severity), Tone: ToneFailed},
			})
		}
		heading := fmt.Sprintf("待拍板阻塞项（%d）", len(n.Blocking))
		if len(n.Blocking) > limit {
			heading = fmt.Sprintf("待拍板阻塞项（展示前 %d/%d 项）", limit, len(n.Blocking))
		}
		doc.Sections = append(doc.Sections, CardSection{Heading: heading, Items: items})
	}

	if n.QualityStatus == state.QualityAcceptedWithRisks && len(n.IgnoredFindings) > 0 {
		var lines []string
		for _, ig := range n.IgnoredFindings {
			lines = append(lines, fmt.Sprintf("- `%s`（%s）：%s", ig.FindingID, presentation.StageLabel(ig.Stage), truncateRunes(ig.Reason, 100)))
		}
		doc.Sections = append(doc.Sections, CardSection{
			Heading:  fmt.Sprintf("已接受的风险项（%d）", len(n.IgnoredFindings)),
			Markdown: strings.Join(lines, "\n"),
		})
	}

	if note := strings.TrimSpace(actionNote); note != "" {
		doc.Footer = note
		attachWorkbenchPrimaryLink(&doc, n)
		return doc
	}

	doc.Footer = buildAuditFooter(n)
	if !n.Stale {
		attachDoorbellControls(&doc, n)
	}
	return doc
}

func attachWorkbenchPrimaryLink(doc *CardDoc, n serve.Notification) {
	url := primaryWorkbenchURL(n)
	if isAbsoluteURL(url) {
		doc.Actions = append(doc.Actions, ActionGroup{
			Buttons: []ButtonSpec{{
				Label: "打开 Fuga 工作台查看 ↗",
				Style: "primary",
				URL:   url,
			}},
		})
	}
}

func primaryWorkbenchURL(n serve.Notification) string {
	switch {
	case n.IsDesignConfirm && isAbsoluteURL(n.ConsoleEvidenceURL):
		return n.ConsoleEvidenceURL
	case (n.TaskStatus == state.TaskCompleted || n.CandidateAvailable) && len(n.Blocking) == 0 && isAbsoluteURL(n.ConsoleDiffURL):
		return n.ConsoleDiffURL
	case isAbsoluteURL(n.ConsoleURL):
		return n.ConsoleURL
	default:
		return ""
	}
}

func attachDoorbellControls(doc *CardDoc, n serve.Notification) {
	if n.TaskID == "" {
		return
	}
	params := func(extra ...string) map[string]string {
		m := map[string]string{
			"task_id":        n.TaskID,
			"transition_seq": strconv.FormatInt(n.TransitionSeq, 10),
		}
		for i := 0; i+1 < len(extra); i += 2 {
			m[extra[i]] = extra[i+1]
		}
		return m
	}

	idle := n.ProcessState == "" || n.ProcessState == state.ProcessIdle
	deliver := idle && len(n.Blocking) == 0 && n.CandidateAvailable && n.TaskStatus == state.TaskCompleted &&
		(n.QualityStatus == state.QualityPassed || n.QualityStatus == state.QualityAcceptedWithRisks) &&
		n.DeliveryBranch == ""
	canCleanMerge := deliver && (n.DeliveryReadiness == nil || n.DeliveryReadiness.CanMergeCleanly)

	var buttons []ButtonSpec
	wbURL := primaryWorkbenchURL(n)
	if isAbsoluteURL(wbURL) {
		label := "打开工作台处理 ↗"
		switch {
		case n.IsDesignConfirm:
			label = "打开工作台审阅设计 ↗"
		case deliver:
			label = "打开工作台审阅 Diff ↗"
		case n.DeliveryBranch != "":
			label = "打开工作台继续迭代 ↗"
		}
		buttons = append(buttons, ButtonSpec{
			Label: label,
			Style: "primary",
			URL:   wbURL,
		})
	}

	secondaryStyle := "default"
	if len(buttons) == 0 {
		secondaryStyle = "primary"
	}

	switch {
	case n.CanCancel:
		buttons = append(buttons, ButtonSpec{
			Label:   "中止任务",
			Style:   "danger",
			Payload: ActionPayload{Action: "cancel", Params: params()},
			Confirm: &ConfirmSpec{
				Title: "确认中止正在运行的任务？",
				Text:  "将安全停止当前阶段子进程组并暂停任务。",
			},
		})
	case idle && n.IsDesignConfirm && len(n.Blocking) == 0:
		buttons = append(buttons, ButtonSpec{
			Label:   "直接确认设计进入开发",
			Style:   secondaryStyle,
			Payload: ActionPayload{Action: "approve_design", Params: params()},
			Confirm: &ConfirmSpec{
				Title: "确认设计并进入开发？",
				Text:  "将按当前通过评审的设计稿启动代码实现与独立评审。",
			},
		})
	case canCleanMerge:
		branchLabel := "当前本地分支"
		if n.DeliveryReadiness != nil && n.DeliveryReadiness.Branch != "" {
			branchLabel = n.DeliveryReadiness.Branch
		}
		buttons = append(buttons, ButtonSpec{
			Label:   "合入本地 " + branchLabel,
			Style:   secondaryStyle,
			Payload: ActionPayload{Action: "commit_merge", Params: params()},
			Confirm: &ConfirmSpec{
				Title: "确认本地合并提交？",
				Text:  "将已校验补丁合入原仓本地分支 " + branchLabel + " 并执行 git commit（绝不 push）。",
			},
		})
	}

	if len(buttons) > 0 {
		doc.Actions = append(doc.Actions, ActionGroup{Buttons: buttons})
	}
}

func cardTitle(n serve.Notification) string {
	if title := strings.TrimSpace(n.TaskTitle); title != "" {
		return truncateRunes(title, 44)
	}
	if n.TaskID != "" {
		return n.TaskID
	}
	return "Fuga 任务通知"
}

func cardSubtitle(n serve.Notification) string {
	var parts []string
	if n.RepoAlias != "" {
		parts = append(parts, n.RepoAlias)
	}
	if n.TaskID != "" {
		parts = append(parts, n.TaskID)
	}
	if n.Stage != "" {
		parts = append(parts, presentation.StageLabel(n.Stage))
	}
	return strings.Join(parts, " · ")
}

func dualAxisBadges(n serve.Notification) []StatusBadge {
	var badges []StatusBadge
	if n.TaskStatus != "" {
		badges = append(badges, StatusBadge{
			Label: presentation.TaskStatusLabel(n.TaskStatus),
			Tone:  taskAxisTone(n),
		})
	}
	if n.QualityStatus != "" {
		badges = append(badges, StatusBadge{
			Label: "质量：" + presentation.QualityStatusLabel(n.QualityStatus),
			Tone:  qualityAxisTone(n.QualityStatus),
		})
	}
	return badges
}

func cardTone(n serve.Notification) SemanticTone {
	if n.TaskStatus == state.TaskFailed || n.QualityStatus == state.QualityFailed || len(n.Blocking) > 0 {
		return ToneFailed
	}
	if n.TaskStatus == state.TaskCompleted {
		if n.QualityStatus == state.QualityAcceptedWithRisks {
			return ToneAcceptedWithRisks
		}
		if n.QualityStatus == state.QualityPassed {
			return TonePassed
		}
		return ToneNeutral
	}
	if n.TaskStatus == state.TaskWaitingUser {
		return ToneAwaitingDecision
	}
	if n.TaskStatus == state.TaskRunning {
		return ToneRunning
	}
	return ToneNeutral
}

func taskAxisTone(n serve.Notification) SemanticTone {
	switch n.TaskStatus {
	case state.TaskFailed:
		return ToneFailed
	case state.TaskCompleted:
		if n.QualityStatus == state.QualityAcceptedWithRisks {
			return ToneAcceptedWithRisks
		}
		return TonePassed
	case state.TaskWaitingUser:
		if len(n.Blocking) > 0 {
			return ToneFailed
		}
		return ToneAwaitingDecision
	case state.TaskRunning:
		return ToneRunning
	default:
		return ToneNeutral
	}
}

func qualityAxisTone(q string) SemanticTone {
	switch q {
	case state.QualityPassed:
		return TonePassed
	case state.QualityAcceptedWithRisks:
		return ToneAcceptedWithRisks
	case state.QualityFailed:
		return ToneFailed
	default:
		return ToneNeutral
	}
}

func taskVerdict(n serve.Notification) string {
	switch {
	case n.DeliveryBranch != "":
		return fmt.Sprintf("已在本地分支 %s 完成提交（%s），未执行远端推送。", n.DeliveryBranch, shortSHA(n.DeliveryCommitSHA, 12))
	case n.IsDesignConfirm:
		return "独立设计评审已通过（0 阻塞项），请打开移动工作台审阅设计稿或直接拍板进入开发。"
	case len(n.Blocking) > 0:
		return fmt.Sprintf("代码评审余留 %d 项阻塞问题，请打开移动工作台对照代码 Diff 补充修复指导或处置风险。", len(n.Blocking))
	case n.TaskStatus == state.TaskCompleted && n.QualityStatus == state.QualityPassed:
		return "当前快照已通过独立评审、本地验证与补丁重建校验。请在工作台审阅 Diff 或确认本地合入。"
	case n.TaskStatus == state.TaskCompleted && n.QualityStatus == state.QualityAcceptedWithRisks:
		return "当前快照已通过验证，但包含人工明确接受的风险项（非无风险通过）。合入仍由你决定。"
	case n.TaskStatus == state.TaskFailed:
		if diag := verificationOrReasonText(n); diag != "" {
			return diag + " 请打开移动工作台查看日志或一键交回开发修复。"
		}
		return "任务执行中断，请打开移动工作台查看证据并恢复。"
	case n.TaskStatus == state.TaskWaitingUser:
		if diag := verificationOrReasonText(n); diag != "" {
			return diag
		}
		return "任务正在等待你的拍板，请打开移动工作台处理。"
	default:
		return fmt.Sprintf("当前处于「%s」阶段。", presentation.StageLabel(n.Stage))
	}
}

func buildTaskMetrics(n serve.Notification) []MetricItem {
	var metrics []MetricItem
	if n.RepoAlias != "" || n.BaseSHA != "" {
		val := n.RepoAlias
		if n.BaseSHA != "" {
			if val != "" {
				val += " @ " + shortSHA(n.BaseSHA, 8)
			} else {
				val = shortSHA(n.BaseSHA, 8)
			}
		}
		metrics = append(metrics, MetricItem{Label: "仓库与基线", Value: val, Monospace: true})
	}
	metrics = append(metrics, MetricItem{
		Label: "工程验证",
		Value: verificationConclusionText(n.VerificationConclusion, n.VerificationHistorical),
	})
	metrics = append(metrics, MetricItem{
		Label:     "调用与修订",
		Value:     fmt.Sprintf("调用 %d/%d · 代码修订 %d/%d", n.AgentCallsUsed, n.MaxAgentCalls, n.CodeRevision, n.MaxRevisions),
		Monospace: true,
	})
	if n.ReviewModel != "" || n.DevModel != "" {
		voice := n.DevModel
		if n.ReviewModel != "" {
			voice += " | " + n.ReviewModel
		}
		metrics = append(metrics, MetricItem{Label: "开发 | 评审声部", Value: strings.Trim(voice, " |"), Monospace: true})
	}
	return metrics
}

func formatDiffStatLine(n serve.Notification) string {
	if n.DiffStat == nil {
		return ""
	}
	line := fmt.Sprintf("共变更 **%d** 个文件（`+%d` / `-%d`）", n.DiffStat.Files, n.DiffStat.Added, n.DiffStat.Deleted)
	if n.CheckpointSHA != "" {
		line += fmt.Sprintf(" · 快照 `%s`", shortSHA(n.CheckpointSHA, 8))
	}
	return line
}

// formatDiagnosticBlock enforces ADR-007: verification events only surface the fixed Chinese
// diagnosis and never fall back to raw Summary details.
func formatDiagnosticBlock(n serve.Notification) string {
	diagnosis := verificationOrReasonText(n)
	if n.IsVerificationEvent() {
		return diagnosis
	}
	var parts []string
	if diagnosis != "" {
		parts = append(parts, diagnosis)
	}
	if raw := strings.TrimSpace(n.Summary); raw != "" && raw != diagnosis {
		parts = append(parts, truncateRunes(raw, 240))
	}
	return strings.Join(parts, "\n")
}

func verificationOrReasonText(n serve.Notification) string {
	if n.IsVerificationEvent() {
		return verificationDiagnostic(n)
	}
	return presentation.ReasonText(n.ReasonCode)
}

func verificationDiagnostic(n serve.Notification) string {
	switch n.ReasonCode {
	case state.ReasonVerificationCommandMissing, state.ReasonVerificationWorkspaceChanged,
		state.ReasonVerificationExecutionFailed, state.ReasonVerificationExecutionUnconfirmed,
		state.ReasonVerificationPassed, state.ReasonWorkspaceCheckpointMismatch, state.ReasonTaskCancelled:
		return presentation.ReasonText(n.ReasonCode)
	}
	switch n.Event {
	case "verification_failed":
		return "工程验证未满足通过条件。"
	case "verification_tamper":
		return presentation.ReasonText(state.ReasonVerificationWorkspaceChanged)
	case "workspace_dirty":
		return presentation.ReasonText(state.ReasonWorkspaceCheckpointMismatch)
	case "task_cancelled":
		return presentation.ReasonText(state.ReasonTaskCancelled)
	default:
		return "工程验证状态已更新。"
	}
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
			return "暂无该事件验证结论"
		}
		return "待验证"
	}
}

func buildAuditFooter(n serve.Notification) string {
	var parts []string
	if n.TaskID != "" {
		parts = append(parts, "任务 "+n.TaskID)
	}
	if n.TransitionSeq > 0 {
		parts = append(parts, fmt.Sprintf("#%d", n.TransitionSeq))
	}
	return strings.Join(parts, " · ")
}

func shortSHA(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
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

func isAbsoluteURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	return err == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https")
}
