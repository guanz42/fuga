package engine

import (
	"errors"
	"fmt"

	"fuga/internal/state"
)

// ErrorKind categorizes engine failures for deterministic CLI exit code mapping.
type ErrorKind int

const (
	ErrKindInternal ErrorKind = iota
	ErrKindUsageOrConfig
	ErrKindSafetyIntercept
	ErrKindBlockedOrFailed
)

// Stable machine-readable error codes for safety intercepts and workflow gates.
const (
	CodeInvalidInput      = "INVALID_INPUT"
	CodeUnsafeConfig      = "UNSAFE_CONFIG"
	CodeTaskLocked        = "TASK_LOCKED"
	CodeProcessGuard      = "PROCESS_GUARD_BLOCKED"
	CodeRoleNotAdmitted   = "ROLE_NOT_ADMITTED"
	CodeModelNotDistinct  = "MODEL_NOT_HETEROGENEOUS"
	CodeModelUnknown      = "MODEL_IDENTITY_UNKNOWN"
	CodeModelDrifted      = "MODEL_IDENTITY_DRIFTED"
	CodeInvalidResumeFrom = "INVALID_RESUME_FROM"
	CodeResumeRequired    = "RESUME_REQUIRED"
	CodeStageBlocked      = "STAGE_BLOCKED"
	CodeBudgetExhausted   = "BUDGET_EXHAUSTED"
	CodeRevisionExhausted = "REVISION_EXHAUSTED"
	CodeTamperDetected    = "TAMPER_DETECTED"
	CodeValidationFailed  = "VALIDATION_FAILED"
	CodeTestsFailed       = "TESTS_FAILED"
	CodePatchVerifyFailed = "PATCH_VERIFY_FAILED"
	CodeCommitFailed      = "COMMIT_FAILED"
	CodeCommitTargetDirty = "COMMIT_WORKSPACE_DIRTY"
)

// EngineError carries a structured category and code so thin CLI/remote layers can map exit codes
// without inspecting arbitrary error strings.
type EngineError struct {
	Kind    ErrorKind
	Code    string
	Message string
	Cause   error
}

func (e *EngineError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *EngineError) Unwrap() error {
	return e.Cause
}

func newUsageErr(code, msg string, cause error) error {
	return &EngineError{Kind: ErrKindUsageOrConfig, Code: code, Message: msg, Cause: cause}
}

func newSafetyErr(code, msg string, cause error) error {
	return &EngineError{Kind: ErrKindSafetyIntercept, Code: code, Message: msg, Cause: cause}
}

func newBlockedErr(code, msg string, cause error) error {
	return &EngineError{Kind: ErrKindBlockedOrFailed, Code: code, Message: msg, Cause: cause}
}

// IsSafetyIntercept reports whether err is a security/safety or usage/config intercept (CLI exit code 2).
func IsSafetyIntercept(err error) bool {
	var ee *EngineError
	if errors.As(err, &ee) {
		return ee.Kind == ErrKindSafetyIntercept || ee.Kind == ErrKindUsageOrConfig
	}
	return false
}

// ExitCode maps the resulting TaskState and error to Fuga's canonical CLI exit code:
//   - 2: parameter/config error or safety intercept (takes priority over quality failure/pause)
//   - 1: quality failed, task waiting for user, or validation/runtime failure
//   - 0: normal completion with passing or risk-accepted quality
func ExitCode(st state.TaskState, err error) int {
	if err != nil {
		if IsSafetyIntercept(err) {
			return 2
		}
		return 1
	}
	if st.TaskStatus == state.TaskWaitingUser || st.TaskStatus == state.TaskFailed {
		return 1
	}
	if st.QualityStatus == state.QualityFailed {
		return 1
	}
	if st.TaskStatus == state.TaskCompleted && (st.QualityStatus == state.QualityPassed || st.QualityStatus == state.QualityAcceptedWithRisks) {
		return 0
	}
	return 1
}
