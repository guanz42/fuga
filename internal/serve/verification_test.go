package serve

import (
	"testing"

	"fuga/internal/state"
)

func setPassingVerification(st *state.TaskState) {
	st.CheckpointSHA = "checkpoint"
	st.Hashes.TestCmd = "command"
	st.Hashes.TestRule = "rule"
	st.Evidence.Test = &state.TestEvidence{
		CheckpointSHA: st.CheckpointSHA, TestCmdHash: st.Hashes.TestCmd, TestRuleHash: st.Hashes.TestRule,
		Passed: true, Consistent: true, ExecutedConfirmed: true,
	}
}

func TestVerificationConclusionForState(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*state.TaskState)
		want   VerificationConclusion
	}{
		{name: "passed", mutate: func(*state.TaskState) {}, want: VerificationPassed},
		{name: "launching takes precedence", mutate: func(st *state.TaskState) {
			st.TaskStatus, st.ActiveStage, st.ProcessState = state.TaskRunning, state.StageTest, state.ProcessLaunching
		}, want: VerificationRunning},
		{name: "running", mutate: func(st *state.TaskState) {
			st.TaskStatus, st.ActiveStage, st.ProcessState = state.TaskRunning, state.StageTest, state.ProcessRunning
		}, want: VerificationRunning},
		{name: "command failed", mutate: func(st *state.TaskState) {
			st.Evidence.Test.ExitCode = 1
		}, want: VerificationFailed},
		{name: "workspace inconsistent", mutate: func(st *state.TaskState) {
			st.Evidence.Test.Consistent = false
		}, want: VerificationFailed},
		{name: "execution unconfirmed", mutate: func(st *state.TaskState) {
			st.Evidence.Test.ExecutedConfirmed = false
		}, want: VerificationUnconfirmed},
		{name: "missing evidence", mutate: func(st *state.TaskState) {
			st.Evidence.Test = nil
		}, want: VerificationUnknown},
		{name: "changed checkpoint", mutate: func(st *state.TaskState) {
			st.CheckpointSHA = "new-checkpoint"
		}, want: VerificationUnknown},
		{name: "changed command", mutate: func(st *state.TaskState) {
			st.Hashes.TestCmd = "new-command"
		}, want: VerificationUnknown},
		{name: "changed rules", mutate: func(st *state.TaskState) {
			st.Hashes.TestRule = "new-rule"
		}, want: VerificationUnknown},
		{name: "current cancellation", mutate: func(st *state.TaskState) {
			st.StageHistory = []state.StageRecord{{
				Stage: state.StageTest, TransitionSeq: st.TransitionSeq, ReasonCode: state.ReasonTaskCancelled,
			}}
		}, want: VerificationCancelled},
		{name: "older cancellation", mutate: func(st *state.TaskState) {
			st.StageHistory = []state.StageRecord{{
				Stage: state.StageTest, TransitionSeq: st.TransitionSeq - 1, ReasonCode: state.ReasonTaskCancelled,
			}}
			st.Evidence.Test = nil
		}, want: VerificationUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := state.TaskState{TaskStatus: state.TaskWaitingUser, TransitionSeq: 7}
			setPassingVerification(&st)
			tt.mutate(&st)
			if got := VerificationConclusionForState(st); got != tt.want {
				t.Fatalf("verification = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWatcherVerificationUsesMatchingSnapshotOrEventFacts(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-verification", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 10
	setPassingVerification(&st)
	st.Evidence.Test.ExecutedConfirmed = false
	taskDir := writeTask(t, runsRoot, st)
	w := NewWatcher(runsRoot, "", 0, nil, nil)

	tests := []struct {
		name       string
		ev         state.Event
		want       VerificationConclusion
		historical bool
	}{
		{
			name: "known result overrides matching snapshot",
			ev: state.Event{Stage: state.StageTest, Event: "verification_failed", TransitionSeq: 10,
				ReasonCode: state.ReasonVerificationExecutionFailed},
			want: VerificationFailed,
		},
		{
			name: "legacy ambiguous failure uses matching snapshot",
			ev:   state.Event{Stage: state.StageTest, Event: "verification_failed", TransitionSeq: 10},
			want: VerificationUnconfirmed,
		},
		{
			name: "legacy ambiguous failure cannot borrow from rerun",
			ev:   state.Event{Stage: state.StageTest, Event: "verification_failed", TransitionSeq: 9},
			want: VerificationUnknown, historical: true,
		},
		{
			name: "missing sequence cannot borrow evidence",
			ev:   state.Event{Stage: state.StageReview, Event: "finding_ignored"},
			want: VerificationUnknown, historical: true,
		},
		{
			name: "mismatched task cannot borrow evidence",
			ev:   state.Event{TaskID: "other", Stage: state.StageReview, Event: "finding_ignored", TransitionSeq: 10},
			want: VerificationUnknown, historical: true,
		},
		{
			name: "historical cancellation",
			ev:   state.Event{Stage: state.StageTest, Event: "task_cancelled", TransitionSeq: 8},
			want: VerificationCancelled, historical: true,
		},
		{
			name: "historical preflight mismatch",
			ev:   state.Event{Stage: state.StageTest, Event: "workspace_dirty", TransitionSeq: 8},
			want: VerificationFailed, historical: true,
		},
		{
			name: "missing command",
			ev: state.Event{Stage: state.StageTest, Event: "stage_blocked", TransitionSeq: 10,
				ReasonCode: state.ReasonVerificationCommandMissing},
			want: VerificationUnknown,
		},
		{
			name: "historical test completed without reason",
			ev:   state.Event{Stage: state.StageTest, Event: "stage_completed", TransitionSeq: 8},
			want: VerificationPassed, historical: true,
		},
		{
			name: "historical completed delivery with accepted risks",
			ev: state.Event{Stage: "delivery", Event: "task_completed", TransitionSeq: 8,
				TaskStatus: state.TaskCompleted, QualityStatus: state.QualityAcceptedWithRisks},
			want: VerificationPassed, historical: true,
		},
		{
			name: "historical completion without quality cannot borrow evidence",
			ev: state.Event{Stage: "delivery", Event: "task_completed", TransitionSeq: 8,
				TaskStatus: state.TaskCompleted},
			want: VerificationUnknown, historical: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.ev.TaskID == "" {
				tt.ev.TaskID = st.TaskID
			}
			n := w.buildNotification(taskDir, tt.ev, DeliveryModeAlert)
			if n.VerificationConclusion != tt.want || n.VerificationHistorical != tt.historical {
				t.Fatalf("verification = %q, historical = %t, want %q, %t",
					n.VerificationConclusion, n.VerificationHistorical, tt.want, tt.historical)
			}
		})
	}
}
