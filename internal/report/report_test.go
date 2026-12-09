package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fuga/internal/state"
	"fuga/internal/validator"
)

func ptr[T any](v T) *T { return &v }

func writeJSONReport(t *testing.T, taskDir, name string, rep validator.ReviewReport) {
	t.Helper()
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, name), data, 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

// baseState builds a PASSED code-review task state bound to a checkpoint.
func baseState() state.TaskState {
	st := state.TaskState{
		TaskID:         "task-1",
		BaseSHA:        "base",
		CheckpointSHA:  "chk1",
		TaskStatus:     state.TaskCompleted,
		QualityStatus:  state.QualityPassed,
		CurrentStage:   state.StageTest,
		ProcessState:   state.ProcessIdle,
		Version:        1,
		MaxRevisions:   2,
		MaxAgentCalls:  16,
		AgentCallsUsed: 2,
	}
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID:          "att-r1",
		Version:            1,
		ReportPath:         "review-1.json",
		TargetHash:         "chk1",
		ReviewerModel:      "claude-x",
		Valid:              true,
		BlockingFindingIDs: []string{"F-001"},
	}
	return st
}

func TestStatusRendersBlockingFinding(t *testing.T) {
	dir := t.TempDir()
	st := baseState()
	writeJSONReport(t, dir, "review-1.json", validator.ReviewReport{
		ReviewerModel: "claude-x",
		CheckpointSHA: "chk1",
		Findings: []validator.Finding{{
			ID: "F-001", Severity: validator.SeverityHigh, Status: validator.StatusOpen, Claim: "nil deref",
		}},
	})

	var out strings.Builder
	if err := Status(&out, dir, st); err != nil {
		t.Fatalf("Status: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"task_status = COMPLETED",
		"quality_status = PASSED",
		"agent_calls = 2/16",
		"F-001 HIGH OPEN \"nil deref\"",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status missing %q\n---\n%s", want, got)
		}
	}
}

func TestStatusShowsIgnoredDisposition(t *testing.T) {
	dir := t.TempDir()
	st := baseState()
	writeJSONReport(t, dir, "review-1.json", validator.ReviewReport{
		ReviewerModel: "claude-x",
		CheckpointSHA: "chk1",
		Findings: []validator.Finding{{
			ID: "F-001", Severity: validator.SeverityHigh, Status: validator.StatusOpen, Claim: "x",
		}},
	})
	st.IgnoredFindings = []state.IgnoredFinding{{
		Stage: state.StageReview, TargetHash: "chk1", ReportAttemptID: "att-r1",
		FindingID: "F-001", Status: validator.StatusIgnored, Reason: "accepted risk", DecidedAt: "2026-12-05T00:00:00Z",
	}}

	var out strings.Builder
	if err := Status(&out, dir, st); err != nil {
		t.Fatalf("Status: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "F-001 HIGH IGNORED") {
		t.Errorf("expected IGNORED disposition, got:\n%s", got)
	}
	if !strings.Contains(got, "reason \"accepted risk\"") {
		t.Errorf("ignored findings section missing reason, got:\n%s", got)
	}
}

func TestStatusStaleReviewNotShown(t *testing.T) {
	dir := t.TempDir()
	st := baseState()
	// recorded evidence targets a different hash than the current checkpoint -> stale
	st.CheckpointSHA = "chk2"

	var out strings.Builder
	if err := Status(&out, dir, st); err != nil {
		t.Fatalf("Status: %v", err)
	}
	if strings.Contains(out.String(), "att-r1") {
		t.Errorf("stale review should not appear, got:\n%s", out.String())
	}
}

func TestWriteDeliveryNullUsageIsUnknown(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# Task\n\n## Goal\nfix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := baseState()
	// dev attempt has unknown tokens/cost (nil pointers)
	st.StageHistory = []state.StageRecord{
		{Stage: state.StageDev, AttemptID: "a-dev", Version: 1, Result: state.StageResultPassed, DurationMS: 100, Provider: "codex", Model: "gpt-x", TokensUsed: nil, CostUSD: nil},
		{Stage: state.StageReview, AttemptID: "a-rev", Version: 1, Result: state.StageResultPassed, DurationMS: 50, Provider: "claude", Model: "claude-x", TokensUsed: ptr[int64](800), CostUSD: ptr[float64](0.5)},
	}
	st.AgentCallsUsed = 2
	st.Evidence.Test = &state.TestEvidence{
		CheckpointSHA: "chk1", ExitCode: 0, Consistent: true, Passed: true,
		ExecutedConfirmed: true, ExecutedCount: ptr[int](1), LogPath: "test.log", RuleUsed: "go-v",
	}
	st.Evidence.Patch = &state.PatchEvidence{
		CheckpointSHA: "chk1", CheckpointTree: "tree1", PatchPath: "candidate.patch", Attempted: true, Verified: true,
	}

	if err := WriteDelivery(dir, st, "M  a.go"); err != nil {
		t.Fatalf("WriteDelivery: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "delivery.md"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, want := range []string{
		"# Delivery for task-1",
		"## Verification",
		"executed_confirmed = true",
		"executed_count = 1",
		"Patch [candidate.patch](candidate.patch), verified = true",
		"    M  a.go",
		"tokens_used = unknown", // one attempt nil -> aggregate unknown, never fabricated
		"cost_usd = 0.5",        // cost known for all attempts
	} {
		if !strings.Contains(got, want) {
			t.Errorf("delivery missing %q\n---\n%s", want, got)
		}
	}
	if strings.Contains(got, "Delivery risks") {
		t.Errorf("PASSED delivery should not include risks section:\n%s", got)
	}
}

func TestWriteDeliveryFailedIncludesRisk(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# Task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := baseState()
	st.QualityStatus = state.QualityFailed
	st.Evidence.Test = &state.TestEvidence{
		CheckpointSHA: "chk1", ExitCode: 1, Consistent: true, Passed: false,
		ExecutedConfirmed: true, ExecutedCount: ptr[int](1), LogPath: "test.log", RuleUsed: "go-v",
	}
	if err := WriteDelivery(dir, st, ""); err != nil {
		t.Fatalf("WriteDelivery: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "delivery.md"))
	if !strings.Contains(string(got), "## Delivery risks") {
		t.Errorf("FAILED delivery must include risks section:\n%s", got)
	}
	if !strings.Contains(string(got), "No file changes.") {
		t.Errorf("empty changes should render placeholder:\n%s", got)
	}
}

func TestReadReviewRejectsNonLocalPath(t *testing.T) {
	if _, err := ReadReview(t.TempDir(), "../escape.json"); err == nil {
		t.Fatal("expected error for non-local report path")
	}
}

func TestWriteDeliveryExternalChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("## Goal\nfix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := baseState()
	render := func() string {
		t.Helper()
		if err := WriteDelivery(dir, st, ""); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "delivery.md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	legacy := render()
	if strings.Contains(legacy, "## External checks") {
		t.Fatal("unexpected external checks section")
	}
	st.Evidence.PreReviewHooks = []state.HookEvidence{{Name: "old-check", CheckpointSHA: "old"}}
	if got := render(); got != legacy {
		t.Fatal("stale hook evidence changed delivery report")
	}
	st.Evidence.PreReviewHooks = append(st.Evidence.PreReviewHooks, state.HookEvidence{
		Name: "current-check", CheckpointSHA: st.CheckpointSHA, ExitCode: 3, DurationMS: 19,
		Truncated: true, LogPath: "v1/hooks/pre_code_review/2-current-check.log", Warn: "hook failed",
	})
	st.Evidence.PreContextHooks = []state.HookEvidence{{
		Name: "initial-context", CheckpointSHA: st.BaseSHA, LogPath: "v1/hooks/pre_context/1-initial-context.log",
	}}
	got := render()
	want := "- `pre_code_review` · `current-check`: exit_code = 3, duration_ms = 19, truncated = true " +
		"([log](v1/hooks/pre_code_review/2-current-check.log)), warn = \"hook failed\""
	pos := strings.Index(got, "## External checks")
	if !strings.Contains(got, want) || !strings.Contains(got, "`pre_context` · `initial-context`") ||
		strings.Contains(got, "old-check") ||
		pos <= strings.Index(got, "## Verification") || pos >= strings.Index(got, "## Attempt history and usage") {
		t.Fatalf("unexpected external checks section:\n%s", got)
	}
}
