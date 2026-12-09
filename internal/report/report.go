package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
	writeStatus(&out, taskDir, st)
	_, err := io.WriteString(w, out.String())
	return err
}

func writeStatus(out *strings.Builder, taskDir string, st state.TaskState) {
	fmt.Fprintf(out, "task_id = %s\ntask_status = %s\nquality_status = %s\ncurrent_stage = %s\nprocess_state = %s\n",
		st.TaskID, st.TaskStatus, st.QualityStatus, st.CurrentStage, st.ProcessState)
	fmt.Fprintf(out, "version = %d\ndesign_revisions = %d/%d\ncode_revisions = %d/%d\nagent_calls = %d/%d\n",
		st.Version, st.DesignRevisionCount, st.MaxRevisions, st.CodeRevisionCount, st.MaxRevisions,
		st.AgentCallsUsed, st.MaxAgentCalls)
	writeUsage(out, st)
	for _, review := range CurrentReviews(st) {
		fmt.Fprintf(out, "\n%s --report %s (target %s, %s)\n",
			review.Stage, review.AttemptID, review.TargetHash, review.ReportPath)
		raw, err := review.Read(taskDir)
		if err != nil {
			fmt.Fprintf(out, "- Report unavailable (%v)\n", err)
			continue
		}
		for _, finding := range raw.Findings {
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
			fmt.Fprintf(out, "- %s %s %s %q", finding.ID, finding.Severity, disposition, finding.Claim)
			if finding.Status != disposition {
				fmt.Fprintf(out, ", report status = %s", finding.Status)
			}
			if finding.Reason != "" {
				fmt.Fprintf(out, ", report reason = %q", finding.Reason)
			}
			out.WriteByte('\n')
		}
	}
	if len(st.IgnoredFindings) > 0 {
		out.WriteString("\nIgnored findings:\n")
		for _, finding := range st.IgnoredFindings {
			fmt.Fprintf(out, "- %s %s %s target %s --report %s on %s, reason %q\n",
				finding.Stage, finding.FindingID, finding.Status, finding.TargetHash,
				finding.ReportAttemptID, finding.DecidedAt, finding.Reason)
		}
	}
}

// WriteDelivery replaces delivery.md once the complete Markdown report is ready.
func WriteDelivery(taskDir string, st state.TaskState, changes string) error {
	task, err := os.ReadFile(filepath.Join(taskDir, "task.md"))
	if err != nil {
		return err
	}

	var out strings.Builder
	fmt.Fprintf(&out, "# Delivery for %s\n\n", st.TaskID)
	writeStatus(&out, taskDir, st)
	out.WriteString("\n## Task description\n\n")
	out.Write(task)
	fmt.Fprintf(&out, "\n\n## Candidate\n\n- Base %s\n- Checkpoint %s\n- Tree %s\n",
		st.BaseSHA, st.CheckpointSHA, st.CheckpointTree)
	if patch := st.Evidence.Patch; patch != nil {
		fmt.Fprintf(&out, "- Patch [%s](%s), verified = %t, %q\n",
			patch.PatchPath, patch.PatchPath, patch.Verified, patch.Detail)
	}
	if changes == "" {
		out.WriteString("\nNo file changes.\n")
	} else {
		out.WriteByte('\n')
		for _, line := range strings.Split(strings.TrimRight(changes, "\n"), "\n") {
			fmt.Fprintf(&out, "    %s\n", line)
		}
	}

	out.WriteString("\n## Verification\n\n")
	if test := st.Evidence.Test; test != nil {
		fmt.Fprintf(&out, "- Checkpoint %s, exit_code = %d, consistent = %t, passed = %t\n",
			test.CheckpointSHA, test.ExitCode, test.Consistent, test.IsPassed())
		fmt.Fprintf(&out, "- executed_confirmed = %t, executed_count = %s, rule = %q\n",
			test.IsExecutedConfirmed(), metric(test.ExecutedCount), test.RuleUsed)
		fmt.Fprintf(&out, "- [Original verification log](%s)\n", test.LogPath)
	} else {
		out.WriteString("No verification result is recorded for the candidate.\n")
	}

	writeExternalChecks(&out, st)
	out.WriteString("\n## Attempt history and usage\n\n")
	writeAttempts(&out, st)
	if st.QualityStatus != state.QualityPassed {
		fmt.Fprintf(&out, "\n## Delivery risks\n\n- quality_status = %s. See review dispositions and verification evidence above.\n",
			st.QualityStatus)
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
			out.WriteString("\n## External checks\n\n")
			headingWritten = true
		}
		fmt.Fprintf(
			out, "- `%s` · `%s`: exit_code = %d, duration_ms = %d, truncated = %t ([log](%s))",
			stage, hook.Name, hook.ExitCode, hook.DurationMS, hook.Truncated, hook.LogPath,
		)
		if hook.Tampered || hook.Warn != "" {
			fmt.Fprintf(out, ", warn = %q", hook.Warn)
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

func writeAttempts(out *strings.Builder, st state.TaskState) {
	for _, attempt := range st.StageHistory {
		fmt.Fprintf(out, "- %s %s v%d %s, duration_ms = %d, tokens_used = %s, cost_usd = %s",
			attempt.Stage, attempt.AttemptID, attempt.Version, attempt.Result, attempt.DurationMS,
			metric(attempt.TokensUsed), metric(attempt.CostUSD))
		if attempt.Provider != "" {
			fmt.Fprintf(out, ", provider = %s, model = %s", attempt.Provider, attempt.Model)
		}
		if attempt.Summary != "" {
			fmt.Fprintf(out, ", %q", attempt.Summary)
		}
		if attempt.ReportPath != "" {
			fmt.Fprintf(out, " ([original evidence](%s))", attempt.ReportPath)
		}
		out.WriteByte('\n')
	}
}

func writeUsage(out *strings.Builder, st state.TaskState) {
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
	tokenValue, costValue := "unknown", "unknown"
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
		return "unknown"
	}
	return fmt.Sprint(*value)
}
