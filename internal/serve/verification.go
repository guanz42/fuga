package serve

import (
	"strings"

	"fuga/internal/state"
)

// VerificationConclusion is a display value. Its zero value means unknown.
type VerificationConclusion string

const (
	VerificationUnknown     VerificationConclusion = "unknown"
	VerificationRunning     VerificationConclusion = "running"
	VerificationFailed      VerificationConclusion = "failed"
	VerificationUnconfirmed VerificationConclusion = "unconfirmed"
	VerificationPassed      VerificationConclusion = "passed"
	VerificationCancelled   VerificationConclusion = "cancelled"
)

// VerificationConclusionForState uses the persisted snapshot and its bound verification evidence.
func VerificationConclusionForState(st state.TaskState) VerificationConclusion {
	activeTest := st.TaskStatus == state.TaskRunning && st.ActiveStage == state.StageTest
	activeProcess := st.ProcessState == state.ProcessLaunching || st.ProcessState == state.ProcessRunning
	if activeTest && activeProcess {
		return VerificationRunning
	}

	// A cancellation has no TestEvidence. The matching transition proves it belongs to this
	// snapshot, even if a previous attempt left evidence behind.
	if last := len(st.StageHistory) - 1; last >= 0 && st.TransitionSeq > 0 && st.TaskStatus == state.TaskWaitingUser {
		rec := st.StageHistory[last]
		if rec.Stage == state.StageTest && rec.TransitionSeq == st.TransitionSeq && rec.ReasonCode == state.ReasonTaskCancelled {
			return VerificationCancelled
		}
	}

	ev := st.QualityEvidence()
	switch {
	case !ev.TestsRan:
		return VerificationUnknown
	case !ev.TestsPassed:
		return VerificationFailed
	case !ev.TestsExecutedConfirmed:
		return VerificationUnconfirmed
	default:
		return VerificationPassed
	}
}

// IsVerificationEvent reports whether Feishu should use a fixed verification diagnosis.
func (n Notification) IsVerificationEvent() bool {
	testEvent := n.Stage == state.StageTest && n.Event != "card_action"
	return testEvent || n.Event == "verification_failed" || n.Event == "verification_tamper" ||
		strings.HasPrefix(n.ReasonCode, "verification_")
}

func (n Notification) verificationForEvent(st state.TaskState) VerificationConclusion {
	if n.IsVerificationEvent() {
		switch n.ReasonCode {
		case state.ReasonVerificationPassed:
			return VerificationPassed
		case state.ReasonVerificationExecutionFailed, state.ReasonVerificationWorkspaceChanged,
			state.ReasonWorkspaceCheckpointMismatch:
			return VerificationFailed
		case state.ReasonVerificationExecutionUnconfirmed:
			return VerificationUnconfirmed
		case state.ReasonVerificationCommandMissing:
			return VerificationUnknown
		case state.ReasonTaskCancelled:
			return VerificationCancelled
		}
		switch n.Event {
		case "stage_started":
			return VerificationRunning
		case "verification_tamper", "workspace_dirty":
			return VerificationFailed
		case "task_cancelled":
			return VerificationCancelled
		}
	}

	if !n.VerificationHistorical {
		return VerificationConclusionForState(st)
	}

	testCompleted := n.Stage == state.StageTest && n.Event == "stage_completed"
	qualityPassed := n.QualityStatus == state.QualityPassed || n.QualityStatus == state.QualityAcceptedWithRisks
	deliveryCompleted := n.Stage == "delivery" && n.Event == "task_completed" && n.TaskStatus == state.TaskCompleted
	if testCompleted || (deliveryCompleted && qualityPassed) {
		return VerificationPassed
	}
	return VerificationUnknown
}
