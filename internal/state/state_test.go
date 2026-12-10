package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveAtomicLoadAndNullableUsage(t *testing.T) {
	taskDir := t.TempDir()

	tokens := int64(1234)
	st := TaskState{
		TaskID:            "T-01",
		OrigRepo:          "/path/to/repo",
		BaseSHA:           "abc123",
		Template:          "feature",
		EnableDesignStage: true,
		TaskStatus:        TaskRunning,
		QualityStatus:     QualityPending,
		CurrentStage:      StageDesign,
		Version:           1,
		TransitionSeq:     3,
		ProcessState:      ProcessIdle,
		MaxRevisions:      2,
		MaxAgentCalls:     16,
		AgentCallsUsed:    2,
		CompletedStages:   map[string]bool{StageDesign: true},
		StageHistory: []StageRecord{
			{
				TransitionSeq: 2,
				AttemptID:     "att-1",
				Version:       1,
				Stage:         StageDesign,
				Result:        StageResultPassed,
				TokensUsed:    &tokens,
				CostUSD:       nil, // Unknown cost must serialize as null, never 0.
			},
		},
	}

	if err := SaveAtomic(taskDir, st); err != nil {
		t.Fatalf("SaveAtomic failed: %v", err)
	}

	// Ensure no leftover .tmp file exists.
	if _, err := os.Stat(StatePath(taskDir) + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("expected temp file to be removed after rename")
	}

	// Verify unknown cost_usd is serialized explicitly as null.
	raw, err := os.ReadFile(StatePath(taskDir))
	if err != nil {
		t.Fatalf("read raw state.json: %v", err)
	}
	if !strings.Contains(string(raw), `"cost_usd": null`) {
		t.Errorf("expected explicit null cost_usd in JSON, got:\n%s", string(raw))
	}

	loaded, err := Load(taskDir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if loaded.TaskID != st.TaskID || loaded.TransitionSeq != 3 || !loaded.CompletedStages[StageDesign] {
		t.Errorf("loaded state mismatch: %+v", loaded)
	}
	if len(loaded.StageHistory) != 1 || loaded.StageHistory[0].CostUSD != nil || loaded.StageHistory[0].TokensUsed == nil || *loaded.StageHistory[0].TokensUsed != 1234 {
		t.Errorf("stage history usage mismatch: %+v", loaded.StageHistory)
	}
}

func TestEventsAppendAndReconcileIdempotent(t *testing.T) {
	taskDir := t.TempDir()

	ev1 := Event{
		TS:            "2026-12-04T15:00:00+08:00",
		TaskID:        "T-01",
		TransitionSeq: 1,
		Version:       1,
		Stage:         StageDev,
		Event:         "stage_started",
		Summary:       "dev started",
		TaskStatus:    TaskRunning,
		QualityStatus: QualityPending,
	}
	if err := AppendEvent(taskDir, ev1); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// Simulate crash after committing TransitionSeq=2 to state.json before appending event.
	st := TaskState{
		TaskID:        "T-01",
		TransitionSeq: 2,
		Version:       1,
		CurrentStage:  StageReview,
		TaskStatus:    TaskWaitingUser,
		QualityStatus: QualityPending,
	}

	reconciled1, err := ReconcileEvents(taskDir, st)
	if err != nil {
		t.Fatalf("first ReconcileEvents: %v", err)
	}
	if !reconciled1 {
		t.Fatalf("expected first ReconcileEvents to append state_reconciled")
	}

	// Second recovery must NOT append a duplicate event.
	reconciled2, err := ReconcileEvents(taskDir, st)
	if err != nil {
		t.Fatalf("second ReconcileEvents: %v", err)
	}
	if reconciled2 {
		t.Fatalf("expected second ReconcileEvents to be a no-op")
	}

	events, err := LoadEvents(taskDir)
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("len(events) = %d, want 2", len(events))
	}
	if events[1].Event != "state_reconciled" || events[1].TransitionSeq != 2 {
		t.Errorf("unexpected reconciled event: %+v", events[1])
	}
	if events[0].TaskStatus != TaskRunning {
		t.Errorf("event[0].TaskStatus = %q, want %q", events[0].TaskStatus, TaskRunning)
	}
	if events[1].TaskStatus != TaskWaitingUser {
		t.Errorf("event[1].TaskStatus = %q, want %q (reconciled event must carry task_status)", events[1].TaskStatus, TaskWaitingUser)
	}

	// Verify single-line JSONL format.
	raw, _ := os.ReadFile(EventsPath(taskDir))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Errorf("expected 2 JSONL lines, got %d", len(lines))
	}
	for i, l := range lines {
		var tmp map[string]any
		if err := json.Unmarshal([]byte(l), &tmp); err != nil {
			t.Errorf("line %d invalid JSON: %v", i+1, err)
		}
	}
}

func TestReconcileEventsTruncatedTailAndCorruptMiddle(t *testing.T) {
	t.Run("truncated trailing JSON line is repaired and reconciled", func(t *testing.T) {
		taskDir := t.TempDir()
		ev1 := Event{
			TS:            "2026-12-04T15:00:00+08:00",
			TaskID:        "T-02",
			TransitionSeq: 1,
			Version:       1,
			Stage:         StageDev,
			Event:         "stage_started",
			Summary:       "dev started",
			QualityStatus: QualityPending,
		}
		if err := AppendEvent(taskDir, ev1); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}

		// Simulate crash mid-write leaving a half-written JSON trailing line (no newline).
		f, err := os.OpenFile(EventsPath(taskDir), os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open events.jsonl: %v", err)
		}
		if _, err := f.WriteString(`{"ts":"2026-12-04T15:01:00+08:00","task_id":"T-02","transition_seq":2`); err != nil {
			_ = f.Close()
			t.Fatalf("write partial tail: %v", err)
		}
		_ = f.Close()

		st := TaskState{
			TaskID:        "T-02",
			TransitionSeq: 2,
			Version:       1,
			CurrentStage:  StageReview,
			TaskStatus:    TaskRunning,
			QualityStatus: QualityPending,
		}

		reconciled, err := ReconcileEvents(taskDir, st)
		if err != nil {
			t.Fatalf("ReconcileEvents should recover from truncated tail, got error: %v", err)
		}
		if !reconciled {
			t.Fatalf("expected reconciled=true")
		}

		// Calling ReconcileEvents a second time must be a no-op.
		reconciled2, err := ReconcileEvents(taskDir, st)
		if err != nil {
			t.Fatalf("second ReconcileEvents: %v", err)
		}
		if reconciled2 {
			t.Fatalf("expected second ReconcileEvents to return false")
		}

		events, err := LoadEvents(taskDir)
		if err != nil {
			t.Fatalf("LoadEvents after reconcile: %v", err)
		}
		if len(events) != 2 {
			t.Fatalf("len(events) = %d, want 2 (original + state_reconciled)", len(events))
		}
		if events[0].TransitionSeq != 1 || events[0].Event != "stage_started" {
			t.Errorf("first event lost or altered: %+v", events[0])
		}
		if events[1].TransitionSeq != 2 || events[1].Event != "state_reconciled" {
			t.Errorf("second event mismatch: %+v", events[1])
		}
	})

	t.Run("mixed legacy and future reason codes survive reconciliation", func(t *testing.T) {
		dir := t.TempDir()
		events := []Event{
			{TS: "test-ts", TaskID: "T-02", TransitionSeq: 1, Event: "stage_failed", TaskStatus: TaskWaitingUser, Summary: "legacy <reason>"},
			{TS: "test-ts", TaskID: "T-02", TransitionSeq: 2, Event: "stage_blocked", TaskStatus: TaskWaitingUser,
				ReasonCode: "future_reason", Summary: "future detail"},
		}
		for _, ev := range events {
			if err := AppendEvent(dir, ev); err != nil {
				t.Fatal(err)
			}
		}
		wire, err := os.ReadFile(EventsPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(wire), "\"reason_code\"") != 1 {
			t.Fatalf("optional reason_code changed legacy JSON: %s", wire)
		}
		st := TaskState{TaskID: "T-02", TransitionSeq: 3, TaskStatus: TaskWaitingUser, QualityStatus: QualityPending}
		if _, err := ReconcileEvents(dir, st); err != nil {
			t.Fatal(err)
		}
		got, err := ReadEventsSince(dir, 0)
		if err != nil || len(got) != 3 || got[0] != events[0] || got[1] != events[1] ||
			got[2].TransitionSeq != 3 || got[2].ReasonCode != ReasonStateReconciled {
			t.Fatalf("unexpected mixed event history: %+v (%v)", got, err)
		}
	})

	t.Run("corrupted middle line still returns error", func(t *testing.T) {
		taskDir := t.TempDir()
		content := `{"ts":"2026-12-04T15:00:00+08:00","task_id":"T-03","transition_seq":1,"version":1,"stage":"dev","event":"stage_started","summary":"ok","quality_status":"PENDING"}` + "\n" +
			`{"ts":"corrupted-middle-line"` + "\n" +
			`{"ts":"2026-12-04T15:02:00+08:00","task_id":"T-03","transition_seq":2,"version":1,"stage":"review","event":"stage_started","summary":"ok","quality_status":"PENDING"}` + "\n"
		if err := os.WriteFile(EventsPath(taskDir), []byte(content), 0o644); err != nil {
			t.Fatalf("write corrupt middle events.jsonl: %v", err)
		}

		st := TaskState{TaskID: "T-03", TransitionSeq: 3}
		if _, err := ReconcileEvents(taskDir, st); err == nil {
			t.Fatalf("expected ReconcileEvents to fail on corrupted middle record")
		}
	})

	t.Run("terminated last line with type error is preserved and returns error", func(t *testing.T) {
		taskDir := t.TempDir()
		orig := `{"ts":"2026-12-04T15:00:00+08:00","task_id":"T-04","transition_seq":1,"version":1,"stage":"dev","event":"stage_started","summary":"ok","quality_status":"PENDING"}` + "\n" +
			`{"ts":"2026-12-04T15:01:00+08:00","task_id":"T-04","transition_seq":"wrong-type","version":1,"stage":"review","event":"stage_started","summary":"corrupt","quality_status":"PENDING"}` + "\n"
		if err := os.WriteFile(EventsPath(taskDir), []byte(orig), 0o644); err != nil {
			t.Fatalf("write events.jsonl: %v", err)
		}

		st := TaskState{TaskID: "T-04", TransitionSeq: 2}
		if _, err := ReconcileEvents(taskDir, st); err == nil {
			t.Fatalf("expected ReconcileEvents to fail on complete corrupted last record")
		}

		after, err := os.ReadFile(EventsPath(taskDir))
		if err != nil {
			t.Fatalf("read events.jsonl after failed reconcile: %v", err)
		}
		if string(after) != orig {
			t.Fatalf("corrupted audit record was modified!\ngot:\n%s\nwant:\n%s", string(after), orig)
		}
	})

	t.Run("terminated last line with syntax error is preserved and returns error", func(t *testing.T) {
		taskDir := t.TempDir()
		orig := `{"ts":"2026-12-04T15:00:00+08:00","task_id":"T-05","transition_seq":1,"version":1,"stage":"dev","event":"stage_started","summary":"ok","quality_status":"PENDING"}` + "\n" +
			`{"ts":"2026-12-04T15:01:00+08:00","broken"` + "\n"
		if err := os.WriteFile(EventsPath(taskDir), []byte(orig), 0o644); err != nil {
			t.Fatalf("write events.jsonl: %v", err)
		}

		st := TaskState{TaskID: "T-05", TransitionSeq: 2}
		if _, err := ReconcileEvents(taskDir, st); err == nil {
			t.Fatalf("expected ReconcileEvents to fail on newline-terminated broken last record")
		}

		after, err := os.ReadFile(EventsPath(taskDir))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		if string(after) != orig {
			t.Fatalf("broken terminated audit record was modified!\ngot:\n%s\nwant:\n%s", string(after), orig)
		}
	})

	t.Run("unterminated syntactically complete JSON with type error is preserved and returns error", func(t *testing.T) {
		taskDir := t.TempDir()
		orig := `{"ts":"2026-12-04T15:00:00+08:00","task_id":"T-06","transition_seq":"bad"}`
		if err := os.WriteFile(EventsPath(taskDir), []byte(orig), 0o644); err != nil {
			t.Fatalf("write events.jsonl: %v", err)
		}

		st := TaskState{TaskID: "T-06", TransitionSeq: 2}
		if _, err := ReconcileEvents(taskDir, st); err == nil {
			t.Fatalf("expected ReconcileEvents to fail on syntactically valid JSON with wrong field type")
		}

		after, err := os.ReadFile(EventsPath(taskDir))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		if string(after) != orig {
			t.Fatalf("audit record was modified!\ngot:\n%s\nwant:\n%s", string(after), orig)
		}
	})

	t.Run("unterminated closed line with illegal JSON syntax is preserved and returns error", func(t *testing.T) {
		taskDir := t.TempDir()
		orig := `{"ts":"2026-12-04T15:00:00+08:00","task_id":"T-07","transition_seq":1,"version":1,"stage":"dev","event":"stage_started","summary":"ok","quality_status":"PENDING"}` + "\n" +
			`{"ts":"2026-12-04T15:01:00+08:00","task_id":"T-07", @corrupt}`
		if err := os.WriteFile(EventsPath(taskDir), []byte(orig), 0o644); err != nil {
			t.Fatalf("write events.jsonl: %v", err)
		}

		st := TaskState{TaskID: "T-07", TransitionSeq: 2}
		if _, err := ReconcileEvents(taskDir, st); err == nil {
			t.Fatalf("expected ReconcileEvents to fail on unterminated line with illegal JSON character")
		}

		after, err := os.ReadFile(EventsPath(taskDir))
		if err != nil {
			t.Fatalf("read events.jsonl: %v", err)
		}
		if string(after) != orig {
			t.Fatalf("corrupted unterminated audit record was modified!\ngot:\n%s\nwant:\n%s", string(after), orig)
		}
	})
}

func TestHashTaskSpecAndExtractTestCmd(t *testing.T) {
	dir := t.TempDir()
	task1 := filepath.Join(dir, "task1.md")
	task2 := filepath.Join(dir, "task2.md")
	task3 := filepath.Join(dir, "task3.md")

	content1 := `# Task: T-01

## Goal
Fix race condition in cache.

## Non-Goals
- Do not change public API.

## Acceptance Criteria
- [ ] All tests pass with -race.

## Verification Command
` + "```bash\n# run tests\ngo test -race ./...\n```" + `

## Extra Notes
Keep memory footprint small.
`
	// Only the verification command changed.
	content2 := `# Task: T-01

## Goal
Fix race condition in cache.

## Non-Goals
- Do not change public API.

## Acceptance Criteria
- [ ] All tests pass with -race.

## Verification Command
` + "```bash\ngo test -v -race ./internal/cache\n```" + `

## Extra Notes
Keep memory footprint small.
`
	// Goal text changed, verification command unchanged.
	content3 := strings.Replace(content1, "Fix race condition in cache.", "Fix deadlock and race condition in cache.", 1)

	for p, c := range map[string]string{task1: content1, task2: content2, task3: content3} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	spec1, err := HashTaskSpec(task1)
	if err != nil {
		t.Fatalf("HashTaskSpec(task1): %v", err)
	}
	spec2, err := HashTaskSpec(task2)
	if err != nil {
		t.Fatalf("HashTaskSpec(task2): %v", err)
	}
	spec3, err := HashTaskSpec(task3)
	if err != nil {
		t.Fatalf("HashTaskSpec(task3): %v", err)
	}

	if spec1 != spec2 {
		t.Errorf("editing only Verification Command changed TaskSpec hash: %s != %s", spec1, spec2)
	}
	if spec1 == spec3 {
		t.Errorf("editing Goal did not change TaskSpec hash")
	}

	cmd1, err := ExtractTestCmd(task1)
	if err != nil {
		t.Fatalf("ExtractTestCmd(task1): %v", err)
	}
	if cmd1 != "# run tests\ngo test -race ./..." {
		t.Errorf("cmd1 = %q, want %q", cmd1, "# run tests\ngo test -race ./...")
	}

	cmd2, err := ExtractTestCmd(task2)
	if err != nil {
		t.Fatalf("ExtractTestCmd(task2): %v", err)
	}
	if cmd2 != "go test -v -race ./internal/cache" {
		t.Errorf("cmd2 = %q, want %q", cmd2, "go test -v -race ./internal/cache")
	}
}

func TestComputeEarliestRequiredStage(t *testing.T) {
	baseHashes := Hashes{
		TaskSpec:   "spec-1",
		TestCmd:    "cmd-1",
		TestRule:   "rule-1",
		DecisionMD: "dec-1",
		DesignMD:   "des-1",
	}

	t.Run("design-review interrupted then code edited manually must not skip design-review", func(t *testing.T) {
		st := TaskState{
			EnableDesignStage: true,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDesign: true,
			},
		}
		got := ComputeEarliestRequiredStage(st, baseHashes, true)
		if got != StageDesignReview {
			t.Errorf("got %q, want %q", got, StageDesignReview)
		}
	})

	t.Run("all stages done and only test command changed reruns test only", func(t *testing.T) {
		st := TaskState{
			EnableDesignStage: true,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDesign:       true,
				StageDesignReview: true,
				StageDev:          true,
				StageReview:       true,
				StageTest:         true,
			},
		}
		cur := baseHashes
		cur.TestCmd = "cmd-2"
		got := ComputeEarliestRequiredStage(st, cur, false)
		if got != StageTest {
			t.Errorf("got %q, want %q", got, StageTest)
		}
	})

	t.Run("only test evidence rule changed reruns test only", func(t *testing.T) {
		st := TaskState{
			EnableDesignStage: false,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDev:    true,
				StageReview: true,
				StageTest:   true,
			},
		}
		cur := baseHashes
		cur.TestRule = "rule-2"
		got := ComputeEarliestRequiredStage(st, cur, false)
		if got != StageTest {
			t.Errorf("got %q, want %q", got, StageTest)
		}
	})

	t.Run("decision.md and code both changed picks earliest design or dev", func(t *testing.T) {
		cur := baseHashes
		cur.DecisionMD = "dec-2"

		stDesign := TaskState{
			EnableDesignStage: true,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDesign:       true,
				StageDesignReview: true,
				StageDev:          true,
				StageReview:       true,
				StageTest:         true,
			},
		}
		if got := ComputeEarliestRequiredStage(stDesign, cur, true); got != StageDesign {
			t.Errorf("design enabled: got %q, want %q", got, StageDesign)
		}
		if err := ValidateResumeFrom(stDesign, StageDesign, StageTest); err == nil {
			t.Errorf("expected ValidateResumeFrom(--from test) to fail when design is required")
		}

		stNoDesign := TaskState{
			EnableDesignStage: false,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDev:    true,
				StageReview: true,
				StageTest:   true,
			},
		}
		if got := ComputeEarliestRequiredStage(stNoDesign, cur, true); got != StageDev {
			t.Errorf("design disabled: got %q, want %q", got, StageDev)
		}
		if err := ValidateResumeFrom(stNoDesign, StageDev, StageTest); err == nil {
			t.Errorf("expected ValidateResumeFrom(--from test) to fail when dev is required")
		}
	})

	t.Run("design.md changed with design stage enabled triggers design-review", func(t *testing.T) {
		st := TaskState{
			EnableDesignStage: true,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDesign:       true,
				StageDesignReview: true,
				StageDev:          true,
				StageReview:       true,
				StageTest:         true,
			},
		}
		cur := baseHashes
		cur.DesignMD = "des-2"
		if got := ComputeEarliestRequiredStage(st, cur, true); got != StageDesignReview {
			t.Errorf("got %q, want %q", got, StageDesignReview)
		}
	})

	t.Run("all stages done and nothing changed returns empty string", func(t *testing.T) {
		st := TaskState{
			EnableDesignStage: false,
			Hashes:            baseHashes,
			CompletedStages: map[string]bool{
				StageDev:    true,
				StageReview: true,
				StageTest:   true,
			},
		}
		if got := ComputeEarliestRequiredStage(st, baseHashes, false); got != "" {
			t.Errorf("got %q, want empty string", got)
		}
	})
}

func TestComputeQualityStatus(t *testing.T) {
	cases := []struct {
		name string
		ev   QualityEvidence
		want string
	}{
		{
			name: "missing code review is PENDING",
			ev: QualityEvidence{
				CodeReviewValid:        false,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityPending,
		},
		{
			name: "missing design review when required is PENDING",
			ev: QualityEvidence{
				DesignRequired:         true,
				DesignReviewValid:      false,
				CodeReviewValid:        true,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityPending,
		},
		{
			name: "tests passed but patch not yet attempted is PENDING",
			ev: QualityEvidence{
				CodeReviewValid:        true,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         false,
			},
			want: QualityPending,
		},
		{
			name: "patch attempted and failed is FAILED even without review",
			ev: QualityEvidence{
				CodeReviewValid: false,
				PatchAttempted:  true,
				PatchVerified:   false,
			},
			want: QualityFailed,
		},
		{
			name: "zero tests executed is FAILED even when exit code 0",
			ev: QualityEvidence{
				CodeReviewValid:        true,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: false,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityFailed,
		},
		{
			name: "tests failed with ignored findings stays FAILED",
			ev: QualityEvidence{
				CodeReviewValid:        true,
				IgnoredBlocking:        1,
				TestsRan:               true,
				TestsPassed:            false,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityFailed,
		},
		{
			name: "open blocking finding with passing tests and patch is FAILED",
			ev: QualityEvidence{
				CodeReviewValid:        true,
				OpenBlocking:           1,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityFailed,
		},
		{
			name: "all evidence valid with ignored blocking is ACCEPTED_WITH_RISKS",
			ev: QualityEvidence{
				DesignRequired:         true,
				DesignReviewValid:      true,
				CodeReviewValid:        true,
				IgnoredBlocking:        1,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityAcceptedWithRisks,
		},
		{
			name: "all evidence valid with zero open and zero ignored is PASSED",
			ev: QualityEvidence{
				DesignRequired:         true,
				DesignReviewValid:      true,
				CodeReviewValid:        true,
				TestsRan:               true,
				TestsPassed:            true,
				TestsExecutedConfirmed: true,
				PatchAttempted:         true,
				PatchVerified:          true,
			},
			want: QualityPassed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComputeQualityStatus(tc.ev); got != tc.want {
				t.Errorf("ComputeQualityStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func intPtr(v int) *int { return &v }

func TestTaskStateQualityEvidenceSnapshotBinding(t *testing.T) {
	st := TaskState{
		EnableDesignStage: true,
		CheckpointSHA:     "sha-v2",
		CheckpointTree:    "tree-v2",
		Hashes: Hashes{
			DesignMD: "des-hash-1",
			TestCmd:  "cmd-hash-1",
			TestRule: "rule-hash-1",
		},
		Evidence: EvidenceState{
			DesignReview: &ReviewEvidence{
				AttemptID:          "dr-1",
				TargetHash:         "des-hash-1",
				Valid:              true,
				BlockingFindingIDs: []string{"F-001"},
			},
			// Old snapshot review (sha-v1 != sha-v2) must NOT count as valid!
			CodeReview: &ReviewEvidence{
				AttemptID:  "cr-1",
				TargetHash: "sha-v1",
				Valid:      true,
			},
			Test: &TestEvidence{
				CheckpointSHA:     "sha-v2",
				TestCmdHash:       "cmd-hash-1",
				TestRuleHash:      "rule-hash-1",
				ExitCode:          0,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: true,
				ExecutedCount:     intPtr(5),
			},
			Patch: &PatchEvidence{
				CheckpointSHA:  "sha-v2",
				CheckpointTree: "tree-v2",
				Attempted:      true,
				Verified:       true,
			},
		},
		IgnoredFindings: []IgnoredFinding{
			{
				Stage:           StageDesignReview,
				TargetHash:      "des-hash-1",
				ReportAttemptID: "dr-1",
				FindingID:       "F-001",
				Status:          "IGNORED",
				Reason:          "accepted design tradeoff",
			},
		},
	}

	// CodeReview is bound to old sha-v1 -> PENDING.
	if got := ComputeQualityStatus(st.QualityEvidence()); got != QualityPending {
		t.Fatalf("stale code review: got %q, want %q", got, QualityPending)
	}

	// Bind CodeReview to current sha-v2 with an OPEN F-001 -> old design ignore must NOT close code F-001!
	st.Evidence.CodeReview = &ReviewEvidence{
		AttemptID:          "cr-2",
		TargetHash:         "sha-v2",
		Valid:              true,
		BlockingFindingIDs: []string{"F-001"},
	}
	if got := ComputeQualityStatus(st.QualityEvidence()); got != QualityFailed {
		t.Fatalf("same finding ID across stages must remain OPEN/FAILED: got %q, want %q", got, QualityFailed)
	}

	// Ignore code review F-001 on the exact attempt -> ACCEPTED_WITH_RISKS.
	st.IgnoredFindings = append(st.IgnoredFindings, IgnoredFinding{
		Stage:           StageReview,
		TargetHash:      "sha-v2",
		ReportAttemptID: "cr-2",
		FindingID:       "F-001",
		Status:          "IGNORED",
		Reason:          "accepted code risk",
	})
	if got := ComputeQualityStatus(st.QualityEvidence()); got != QualityAcceptedWithRisks {
		t.Fatalf("all valid with ignored blocking: got %q, want %q", got, QualityAcceptedWithRisks)
	}
}

func TestTaskStateTestEvidenceExitCodeAndZeroVsUnknownCount(t *testing.T) {
	baseState := func(testEv *TestEvidence) TaskState {
		return TaskState{
			EnableDesignStage: false,
			CheckpointSHA:     "sha-v1",
			CheckpointTree:    "tree-v1",
			Hashes: Hashes{
				TestCmd:  "cmd-1",
				TestRule: "rule-1",
			},
			Evidence: EvidenceState{
				CodeReview: &ReviewEvidence{
					AttemptID:  "cr-1",
					TargetHash: "sha-v1",
					Valid:      true,
				},
				Test: testEv,
				Patch: &PatchEvidence{
					CheckpointSHA:  "sha-v1",
					CheckpointTree: "tree-v1",
					Attempted:      true,
					Verified:       true,
				},
			},
		}
	}

	cases := []struct {
		name string
		test *TestEvidence
		want string
	}{
		{
			name: "non-zero exit code is FAILED even if Passed=true",
			test: &TestEvidence{
				CheckpointSHA:     "sha-v1",
				TestCmdHash:       "cmd-1",
				TestRuleHash:      "rule-1",
				ExitCode:          1,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: true,
				ExecutedCount:     intPtr(5),
			},
			want: QualityFailed,
		},
		{
			name: "explicit zero executed count is FAILED even if ExecutedConfirmed=true",
			test: &TestEvidence{
				CheckpointSHA:     "sha-v1",
				TestCmdHash:       "cmd-1",
				TestRuleHash:      "rule-1",
				ExitCode:          0,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: true,
				ExecutedCount:     intPtr(0),
			},
			want: QualityFailed,
		},
		{
			name: "unknown count (nil) with ExecutedConfirmed=true (e.g. custom regex) is PASSED",
			test: &TestEvidence{
				CheckpointSHA:     "sha-v1",
				TestCmdHash:       "cmd-1",
				TestRuleHash:      "rule-1",
				RuleUsed:          "regex:ALL CHECKS OK",
				ExitCode:          0,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: true,
				ExecutedCount:     nil,
			},
			want: QualityPassed,
		},
		{
			name: "unknown count (nil) with ExecutedConfirmed=false is FAILED",
			test: &TestEvidence{
				CheckpointSHA:     "sha-v1",
				TestCmdHash:       "cmd-1",
				TestRuleHash:      "rule-1",
				ExitCode:          0,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: false,
				ExecutedCount:     nil,
			},
			want: QualityFailed,
		},
		{
			name: "positive count with exit code 0 and consistent is PASSED",
			test: &TestEvidence{
				CheckpointSHA:     "sha-v1",
				TestCmdHash:       "cmd-1",
				TestRuleHash:      "rule-1",
				ExitCode:          0,
				Consistent:        true,
				Passed:            true,
				ExecutedConfirmed: true,
				ExecutedCount:     intPtr(3),
			},
			want: QualityPassed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := baseState(tc.test)
			if got := ComputeQualityStatus(st.QualityEvidence()); got != tc.want {
				t.Errorf("ComputeQualityStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInvalidateFromStagePreservesPatchOnTestOnly(t *testing.T) {
	st := TaskState{
		EnableDesignStage: true,
		ActiveDesignPath:  "v2/design.md",
		CheckpointSHA:     "sha-v2",
		CheckpointTree:    "tree-v2",
		CompletedStages: map[string]bool{
			StageDesign:       true,
			StageDesignReview: true,
			StageDev:          true,
			StageReview:       true,
			StageTest:         true,
		},
		Evidence: EvidenceState{
			DesignReview:   &ReviewEvidence{AttemptID: "dr-1", TargetHash: "dh-1", Valid: true},
			CodeReview:     &ReviewEvidence{AttemptID: "cr-1", TargetHash: "sha-v2", Valid: true},
			PreReviewHooks: []HookEvidence{{Name: "check", CheckpointSHA: "sha-v2"}},
			Test:           &TestEvidence{AttemptID: "t-1", CheckpointSHA: "sha-v2", Passed: true},
			Patch:          &PatchEvidence{CheckpointSHA: "sha-v2", CheckpointTree: "tree-v2", Attempted: true, Verified: true},
		},
	}

	// Re-running StageTest clears only Test evidence and keeps Review + Patch evidence.
	st.InvalidateFromStage(StageTest)
	if st.CompletedStages[StageTest] {
		t.Errorf("StageTest should be cleared")
	}
	if !st.CompletedStages[StageReview] || st.Evidence.CodeReview == nil {
		t.Errorf("StageReview completion and CodeReview evidence must be preserved")
	}
	if len(st.Evidence.PreReviewHooks) != 1 {
		t.Errorf("hook evidence must be preserved on StageTest invalidation")
	}
	if st.Evidence.Test != nil {
		t.Errorf("Test evidence must be cleared on StageTest invalidation")
	}
	if st.Evidence.Patch == nil || !st.Evidence.Patch.Verified {
		t.Errorf("Patch evidence bound to unchanged checkpoint must be preserved on StageTest invalidation")
	}

	// Re-running StageReview invalidates CodeReview, Test, and Patch.
	st.InvalidateFromStage(StageReview)
	if st.Evidence.CodeReview != nil || st.Evidence.Patch != nil {
		t.Errorf("StageReview invalidation must clear CodeReview and Patch evidence")
	}
	if st.Evidence.PreReviewHooks != nil {
		t.Errorf("StageReview invalidation must clear hook evidence")
	}
}

func TestReadEventsSince(t *testing.T) {
	write := func(t *testing.T, taskDir string, events ...Event) {
		t.Helper()
		for _, ev := range events {
			if err := AppendEvent(taskDir, ev); err != nil {
				t.Fatalf("AppendEvent: %v", err)
			}
		}
	}
	mk := func(seq int64, status string) Event {
		return Event{
			TS:            "2026-12-04T15:00:00+08:00",
			TaskID:        "T-RS",
			TransitionSeq: seq,
			Version:       1,
			Stage:         StageDev,
			Event:         "stage_started",
			Summary:       "started",
			TaskStatus:    status,
			QualityStatus: QualityPending,
		}
	}

	t.Run("missing file returns nil", func(t *testing.T) {
		got, err := ReadEventsSince(t.TempDir(), 0)
		if err != nil {
			t.Fatalf("ReadEventsSince: %v", err)
		}
		if got != nil {
			t.Fatalf("expected nil events, got %+v", got)
		}
	})

	t.Run("filters by after_seq", func(t *testing.T) {
		taskDir := t.TempDir()
		write(t, taskDir, mk(1, TaskRunning), mk(2, TaskRunning), mk(3, TaskWaitingUser))

		got, err := ReadEventsSince(taskDir, 1)
		if err != nil {
			t.Fatalf("ReadEventsSince: %v", err)
		}
		if len(got) != 2 || got[0].TransitionSeq != 2 || got[1].TransitionSeq != 3 {
			t.Fatalf("unexpected events: %+v", got)
		}
		if got[0].TaskStatus != TaskRunning || got[1].TaskStatus != TaskWaitingUser {
			t.Errorf("task_status not preserved through read: %+v", got)
		}

		all, err := ReadEventsSince(taskDir, 0)
		if err != nil {
			t.Fatalf("ReadEventsSince(0): %v", err)
		}
		if len(all) != 3 {
			t.Fatalf("expected 3 events, got %d", len(all))
		}
	})

	t.Run("dedupes by transition_seq and sorts ascending", func(t *testing.T) {
		taskDir := t.TempDir()
		// Append out of order plus a duplicate to simulate a Rewrite-then-append overlap.
		write(t, taskDir, mk(3, TaskWaitingUser), mk(1, TaskRunning), mk(2, TaskRunning), mk(2, TaskRunning))

		got, err := ReadEventsSince(taskDir, 0)
		if err != nil {
			t.Fatalf("ReadEventsSince: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("expected 3 deduped events, got %d: %+v", len(got), got)
		}
		for i, want := range []int64{1, 2, 3} {
			if got[i].TransitionSeq != want {
				t.Errorf("event[%d].TransitionSeq = %d, want %d", i, got[i].TransitionSeq, want)
			}
		}
	})

	t.Run("skips unterminated trailing half-line", func(t *testing.T) {
		taskDir := t.TempDir()
		write(t, taskDir, mk(1, TaskRunning))

		f, err := os.OpenFile(EventsPath(taskDir), os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open events.jsonl: %v", err)
		}
		if _, err := f.WriteString(`{"ts":"2026-12-04T15:01:00+08:00","task_id":"T-RS","transition_seq":2`); err != nil {
			_ = f.Close()
			t.Fatalf("write partial: %v", err)
		}
		_ = f.Close()

		got, err := ReadEventsSince(taskDir, 0)
		if err != nil {
			t.Fatalf("ReadEventsSince should tolerate half-line tail: %v", err)
		}
		if len(got) != 1 || got[0].TransitionSeq != 1 {
			t.Fatalf("expected only the complete event, got %+v", got)
		}
	})

	t.Run("corrupt middle line errors", func(t *testing.T) {
		taskDir := t.TempDir()
		content := `{"ts":"x","task_id":"T-RS","transition_seq":1,"task_status":"RUNNING","quality_status":"PENDING"}
{not-json}
{"ts":"x","task_id":"T-RS","transition_seq":3,"task_status":"RUNNING","quality_status":"PENDING"}
`
		if err := os.WriteFile(EventsPath(taskDir), []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, err := ReadEventsSince(taskDir, 0); err == nil {
			t.Fatalf("expected parse error for corrupt middle line")
		}
	})
}
