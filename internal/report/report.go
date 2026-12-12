package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fuga/internal/presentation"
	"fuga/internal/state"
	"fuga/internal/validator"
)

type Review struct {
	Stage string
	*state.ReviewEvidence
}

func CurrentReviews(st state.TaskState) []Review {
	reviews := []Review{}
	design := st.Evidence.DesignReview
	if st.EnableDesignStage && matchesTarget(design, st.Hashes.DesignMD) {
		reviews = append(reviews, Review{Stage: state.StageDesignReview, ReviewEvidence: design})
	}
	if code := st.Evidence.CodeReview; matchesTarget(code, st.CheckpointSHA) {
		reviews = append(reviews, Review{Stage: state.StageReview, ReviewEvidence: code})
	}
	return reviews
}

func matchesTarget(review *state.ReviewEvidence, target string) bool {
	return review != nil && review.Valid && target != "" && review.TargetHash == target
}

func ReadReview(taskDir, path string) (validator.ReviewReport, error) {
	var raw validator.ReviewReport
	if !filepath.IsLocal(path) {
		return raw, fmt.Errorf("invalid report path %q", path)
	}
	data, err := os.ReadFile(filepath.Join(taskDir, path))
	if err != nil {
		return raw, err
	}
	err = json.Unmarshal(data, &raw)
	return raw, err
}

func (r Review) Read(taskDir string) (validator.ReviewReport, error) {
	raw, err := ReadReview(taskDir, r.ReportPath)
	if err != nil {
		return raw, err
	}
	if raw.TargetRef() != r.TargetHash || raw.ReviewerModel != r.ReviewerModel {
		return raw, fmt.Errorf("report %s no longer matches its recorded target or model", r.AttemptID)
	}
	return raw, nil
}

// Status formats an atomic state snapshot and its attempt-specific review references.
func Status(w io.Writer, taskDir string, st state.TaskState) error {
	var out strings.Builder
	writeStatus(&out, taskDir, st, false)
	_, err := io.WriteString(w, out.String())
	return err
}

// StatusRaw preserves the original CLI stdout format for scripts.
func StatusRaw(w io.Writer, taskDir string, st state.TaskState) error {
	var out strings.Builder
	writeStatus(&out, taskDir, st, true)
	_, err := io.WriteString(w, out.String())
	return err
}

func writeStatus(out *strings.Builder, taskDir string, st state.TaskState, raw bool) {
	enum := func(value string, label func(string) string) string {
		if raw {
			return value
		}
		return presentation.WithRaw(label(value), value)
	}
	fmt.Fprintf(out, "task_id = %s\n", st.TaskID)
	if src := st.DiscussionSource; src != nil {
		if raw {
			fmt.Fprintf(out, "discussion_version = %d\n", src.Version)
		} else {
			fmt.Fprintf(out, "第一阶段 = 需求讨论 · 已确认 v%d\n", src.Version)
		}
	}
	if !raw {
		if title := strings.TrimSpace(st.Title); title != "" {
			fmt.Fprintf(out, "title = %s\n", title)
		}
	}
	fmt.Fprintf(out, "task_status = %s\nquality_status = %s\ncurrent_stage = %s\nprocess_state = %s\n",
		enum(st.TaskStatus, presentation.TaskStatusLabel),
		enum(st.QualityStatus, presentation.QualityStatusLabel),
		enum(st.CurrentStage, presentation.StageLabel),
		enum(st.ProcessState, presentation.ProcessStateLabel),
	)
	fmt.Fprintf(out, "version = %d\ndesign_revisions = %d/%d\ncode_revisions = %d/%d\nagent_calls = %d/%d\n",
		st.Version, st.DesignRevisionCount, st.MaxRevisions, st.CodeRevisionCount, st.MaxRevisions,
		st.AgentCallsUsed, st.MaxAgentCalls)
	writeUsage(out, st, raw)
	if !raw {
		if ev, ok := pendingEvent(taskDir, st); ok {
			fmt.Fprintf(out, "\n%s · %s", presentation.StageLabel(ev.Stage), presentation.EventLabel(ev.Event))
			if diagnosis := presentation.Diagnostic(ev.ReasonCode, ev.Summary); diagnosis != "" {
				fmt.Fprintf(out, "。%s", diagnosis)
			}
			out.WriteByte('\n')
		}
	}
	for _, review := range CurrentReviews(st) {
		target := "目标"
		if raw {
			target = "target"
		}
		fmt.Fprintf(out, "\n%s --report %s (%s %s, %s)\n",
			enum(review.Stage, presentation.StageLabel), review.AttemptID, target, review.TargetHash, review.ReportPath)
		archived, err := review.Read(taskDir)
		if err != nil {
			if raw {
				fmt.Fprintf(out, "- Report unavailable (%v)\n", err)
			} else {
				fmt.Fprintf(out, "- 评审报告无法读取。请查看 %s。\n", review.ReportPath)
			}
			continue
		}
		if !raw && len(archived.Findings) == 0 {
			out.WriteString("- 没有评审问题。\n")
		}
		for _, finding := range archived.Findings {
			disposition := finding.Status
			for _, id := range review.BlockingFindingIDs {
				if id != finding.ID {
					continue
				}
				disposition = validator.StatusOpen
				if st.HasIgnoredFinding(review.Stage, review.TargetHash, review.AttemptID, finding.ID) {
					disposition = validator.StatusIgnored
				}
				break
			}
			fmt.Fprintf(out, "- %s %s %s %q", finding.ID, enum(finding.Severity, presentation.SeverityLabel),
				enum(disposition, presentation.DispositionLabel), finding.Claim)
			statusText, reasonText := "报告状态", "报告理由"
			if raw {
				statusText, reasonText = "report status", "report reason"
			}
			if finding.Status != disposition {
				fmt.Fprintf(out, ", %s = %s", statusText, enum(finding.Status, presentation.DispositionLabel))
			}
			if finding.Reason != "" {
				fmt.Fprintf(out, ", %s = %q", reasonText, finding.Reason)
			}
			out.WriteByte('\n')
		}
	}
	if len(st.IgnoredFindings) > 0 {
		if raw {
			out.WriteString("\nIgnored findings:\n")
		} else {
			out.WriteString("\n已忽略的评审问题\n")
		}
		for _, finding := range st.IgnoredFindings {
			if raw {
				fmt.Fprintf(out, "- %s %s %s target %s --report %s on %s, reason %q\n",
					finding.Stage, finding.FindingID, finding.Status, finding.TargetHash,
					finding.ReportAttemptID, finding.DecidedAt, finding.Reason)
				continue
			}
			fmt.Fprintf(out, "- %s %s %s，目标 %s，--report %s，时间 %s，理由 %q\n",
				enum(finding.Stage, presentation.StageLabel), finding.FindingID,
				enum(finding.Status, presentation.DispositionLabel), finding.TargetHash,
				finding.ReportAttemptID, finding.DecidedAt, finding.Reason)
		}
	}
}

// pendingEvent reads audit context for a paused or failed snapshot. The state
// snapshot remains authoritative, and a reconciliation entry marks an unknown transition.
func pendingEvent(taskDir string, st state.TaskState) (state.Event, bool) {
	if st.TaskStatus != state.TaskWaitingUser && st.TaskStatus != state.TaskFailed {
		return state.Event{}, false
	}
	events, err := state.ReadEventsSince(taskDir, 0)
	if err != nil {
		return state.Event{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.TaskID != st.TaskID || ev.TransitionSeq > st.TransitionSeq {
			continue
		}
		if ev.TaskStatus != st.TaskStatus || ev.Version != st.Version || ev.Event == "state_reconciled" {
			break
		}
		switch ev.Event {
		case "candidate_exported", "finding_ignored", "process_exit_verified", "process_cleared_after_reboot":
			continue
		case "patch_verify_failed":
			if st.QualityEvidence().PatchVerified {
				continue
			}
		case "stage_blocked", "revision_exhausted", "stage_needs_fix":
			if st.QualityEvidence().OpenBlocking == 0 && (ev.ReasonCode == state.ReasonReviewNeedsFix ||
				ev.ReasonCode == state.ReasonReviewRevisionLimitReached ||
				ev.ReasonCode == state.ReasonRevisionExhausted) {
				continue
			}
		}
		return ev, true
	}
	return state.Event{}, false
}

// WriteDelivery replaces delivery.md once the complete Markdown report is ready.
func WriteDelivery(taskDir string, st state.TaskState, changes string) error {
	task, err := os.ReadFile(filepath.Join(taskDir, "task.md"))
	if err != nil {
		return err
	}

	var out strings.Builder
	fmt.Fprintf(&out, "# 交付报告 · %s\n\n", st.TaskID)
	writeStatus(&out, taskDir, st, false)
	out.WriteString("\n## 任务说明\n\n")
	out.Write(task)
	fmt.Fprintf(&out, "\n\n## 候选变更\n\n- 基线提交 %s\n- 检查点提交 %s\n- 树 SHA %s\n",
		st.BaseSHA, st.CheckpointSHA, st.CheckpointTree)
	if patch := st.Evidence.Patch; st.QualityEvidence().PatchAttempted {
		fmt.Fprintf(&out, "- 补丁校验通过：%s\n", presentation.YesNo(patch.Verified))
		if patch.PatchPath != "" {
			fmt.Fprintf(&out, "- 补丁 [%s](%s)\n", patch.PatchPath, patch.PatchPath)
		}
		if patch.Detail != "" && !patch.Verified {
			fmt.Fprintf(&out, "- 原始校验详情：%q\n", patch.Detail)
		}
	} else {
		out.WriteString("- 缺少当前快照的补丁证据。\n")
	}
	if del := st.Evidence.Delivery; del != nil && del.CommitSHA != "" {
		fmt.Fprintf(&out, "- 本地交付分支：%s（提交 %s，模式 %s，未 push）\n", del.Branch, del.CommitSHA, del.Mode)
	}
	if changes == "" {
		out.WriteString("\n没有文件变更。\n")
	} else {
		out.WriteByte('\n')
		for _, line := range strings.Split(strings.TrimRight(changes, "\n"), "\n") {
			fmt.Fprintf(&out, "    %s\n", line)
		}
	}

	out.WriteString("\n## 工程验证\n\n")
	if test := st.Evidence.Test; test != nil && st.QualityEvidence().TestsRan {
		fmt.Fprintf(&out, "- 检查点 %s，退出码 %d，工作区一致：%s，命令通过：%s\n",
			test.CheckpointSHA, test.ExitCode, presentation.YesNo(test.Consistent), presentation.YesNo(test.IsPassed()))
		fmt.Fprintf(&out, "- 已确认执行测试：%s，用例数 %s，证据规则 %q\n",
			presentation.YesNo(test.IsExecutedConfirmed()), metric(test.ExecutedCount), test.RuleUsed)
		if test.LogPath != "" {
			fmt.Fprintf(&out, "- [原始验证日志](%s)\n", test.LogPath)
		}
	} else {
		out.WriteString("缺少当前快照的验证证据。\n")
	}

	writeExternalChecks(&out, st)
	out.WriteString("\n## 尝试历史与用量\n\n")
	writeAttempts(&out, taskDir, st)
	if st.QualityStatus != state.QualityPassed {
		fmt.Fprintf(&out, "\n## 交付风险\n\n- %s。请查阅评审处置和验证证据。\n",
			presentation.QualityStatusLabel(st.QualityStatus))
	}

	f, err := os.CreateTemp(taskDir, ".delivery-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := io.WriteString(f, out.String())
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(taskDir, "delivery.md"))
}

func writeExternalChecks(out *strings.Builder, st state.TaskState) {
	var headingWritten bool
	write := func(stage string, hook state.HookEvidence) {
		if !headingWritten {
			out.WriteString("\n## 外部检查\n\n")
			headingWritten = true
		}
		fmt.Fprintf(
			out, "- `%s` · `%s`，退出码 %d，耗时 %d 毫秒，日志已截断：%s（[日志](%s)）",
			stage, hook.Name, hook.ExitCode, hook.DurationMS, presentation.YesNo(hook.Truncated), hook.LogPath,
		)
		if hook.Tampered || hook.Warn != "" {
			fmt.Fprintf(out, "，原始检查详情 %q", hook.Warn)
		}
		out.WriteByte('\n')
	}
	for _, hook := range st.Evidence.PreContextHooks {
		write("pre_context", hook)
	}
	for _, hook := range st.Evidence.PreReviewHooks {
		if st.CheckpointSHA != "" && hook.CheckpointSHA == st.CheckpointSHA {
			write("pre_code_review", hook)
		}
	}
}

func writeAttempts(out *strings.Builder, taskDir string, st state.TaskState) {
	for _, attempt := range st.StageHistory {
		fmt.Fprintf(out, "- %s %s v%d %s，耗时 %d 毫秒，词元 %s，费用（美元）%s",
			presentation.StageLabel(attempt.Stage), attempt.AttemptID, attempt.Version,
			presentation.StageResultLabel(attempt.Result), attempt.DurationMS,
			metric(attempt.TokensUsed), metric(attempt.CostUSD))
		if attempt.Provider != "" {
			fmt.Fprintf(out, "，后端 %s，模型 %s", attempt.Provider, attempt.Model)
		}
		reason := presentation.ReasonText(attempt.ReasonCode)
		if reason != "" {
			fmt.Fprintf(out, "。%s", reason)
		} else if attempt.Summary != "" {
			fmt.Fprintf(out, "，%q", attempt.Summary)
		}
		if attempt.ReportPath != "" {
			fmt.Fprintf(out, "（[原始证据](%s)）", attempt.ReportPath)
		}
		if attempt.AttemptID != "" && filepath.Base(attempt.AttemptID) == attempt.AttemptID {
			path := filepath.Join(fmt.Sprintf("v%d", attempt.Version), "attempts", attempt.AttemptID)
			if strings.HasPrefix(attempt.Stage, "probe-") {
				path = filepath.Join("probes", attempt.AttemptID)
			}
			if info, err := os.Stat(filepath.Join(taskDir, path)); err == nil && info.IsDir() {
				fmt.Fprintf(out, "（[尝试目录](%s/)）", filepath.ToSlash(path))
			}
		}
		out.WriteByte('\n')
		if reason != "" && attempt.Summary != "" {
			out.WriteString("\n  <details><summary>原始详情</summary>\n\n")
			for _, line := range strings.Split(attempt.Summary, "\n") {
				fmt.Fprintf(out, "      %s\n", line)
			}
			out.WriteString("\n  </details>\n\n")
		}
	}
}

func writeUsage(out *strings.Builder, st state.TaskState, raw bool) {
	var duration, tokens int64
	var cost float64
	var recordedAgentCalls int
	tokensKnown, costKnown := st.AgentCallsUsed > 0, st.AgentCallsUsed > 0
	for _, attempt := range st.StageHistory {
		duration += attempt.DurationMS
		if attempt.Provider == "" {
			continue
		}
		recordedAgentCalls++
		if attempt.TokensUsed == nil {
			tokensKnown = false
		} else {
			tokens += *attempt.TokensUsed
		}
		if attempt.CostUSD == nil {
			costKnown = false
		} else {
			cost += *attempt.CostUSD
		}
	}
	unknown := "未知"
	if raw {
		unknown = "unknown"
	}
	tokenValue, costValue := unknown, unknown
	if tokensKnown && recordedAgentCalls == st.AgentCallsUsed {
		tokenValue = strconv.FormatInt(tokens, 10)
	}
	if costKnown && recordedAgentCalls == st.AgentCallsUsed {
		costValue = strconv.FormatFloat(cost, 'g', -1, 64)
	}
	fmt.Fprintf(out, "duration_ms = %d\ntokens_used = %s\ncost_usd = %s\n", duration, tokenValue, costValue)
}

func metric[T int | int64 | float64](value *T) string {
	if value == nil {
		return "未知"
	}
	return fmt.Sprint(*value)
}
