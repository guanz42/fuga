package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

// ResumeOptions configures safe recovery behavior for ResumeWithOptions.
type ResumeOptions struct {
	FromStage    string
	RebindModels bool
}

// Resume safely recovers a paused or interrupted task using default options (fail-closed on provider change).
func (e *Engine) Resume(ctx context.Context, taskID, fromStage string) (state.TaskState, error) {
	return e.ResumeWithOptions(ctx, taskID, ResumeOptions{FromStage: fromStage})
}

// ResumeWithOptions safely recovers a paused or interrupted task after:
//  1. acquiring the exclusive non-blocking task.lock (Q-001),
//  2. verifying prior subprocess group exit or proven OS reboot without signaling unverified PGIDs (AC-09),
//  3. idempotently reconciling events.jsonl against state.json,
//  4. computing earliest required stage = min(first_unfinished, earliest_invalidated) and rejecting skip-ahead --from (AC-10),
//  5. verifying frozen model bindings (or re-probing and rebinding heterogeneous models when RebindModels is true),
//  6. creating a new checkpoint commit when manual code edits are resumed at review.
func (e *Engine) ResumeWithOptions(ctx context.Context, taskID string, opts ResumeOptions) (state.TaskState, error) {
	taskDir, err := e.resolveTaskDir(taskID)
	if err != nil {
		return state.TaskState{}, err
	}

	curBootID, bootErr := e.opts.BootID()
	lock, err := AcquireTaskLock(taskDir, "resume", curBootID, e.opts.Now())
	if err != nil {
		return state.TaskState{}, err
	}
	defer func() { _ = lock.Release() }()

	st, err := loadTaskState(taskDir)
	if err != nil {
		return st, err
	}

	// Step 1: Process group safety guard MUST run BEFORE any workflow state change or budget use (AC-09).
	if err := e.verifyAndClearProcessGuard(taskDir, &st, curBootID, bootErr); err != nil {
		return st, err
	}

	// Step 2: Reconcile any missing event from a crash between SaveAtomic and AppendEvent (idempotent).
	if _, err := state.ReconcileEvents(taskDir, st); err != nil {
		return st, fmt.Errorf("reconcile events: %w", err)
	}

	effCfg, err := e.effectiveConfig(st)
	if err != nil {
		return st, err
	}
	if err := e.validateRoleProviders(); err != nil {
		return st, err
	}

	// Step 3: Collect current input hashes and workspace dirty state.
	curHashes, repoDirty, err := e.collectCurrentInputs(taskDir, st, effCfg)
	if err != nil {
		return st, err
	}

	// Step 4: Compute earliest required stage and validate user-provided --from (AC-10).
	required := state.ComputeEarliestRequiredStage(st, curHashes, repoDirty)
	requestedFrom := strings.TrimSpace(opts.FromStage)
	if err := state.ValidateResumeFrom(st, required, requestedFrom); err != nil {
		return st, newSafetyErr(CodeInvalidResumeFrom, err.Error(), err)
	}

	startStage := required
	if requestedFrom != "" {
		startStage = requestedFrom
	}

	// Step 5: Verify frozen model identity constraints (or re-probe when initial/rebind).
	if err := e.ensureModelsAdmitted(ctx, taskDir, &st, effCfg, opts.RebindModels); err != nil {
		return st, err
	}

	// Step 6: All required stages completed and no inputs changed -> only finish missing patch/export or return idempotently.
	if startStage == "" {
		return e.ensurePatchAndFinalize(taskDir, &st)
	}

	inputsChanged := curHashes != st.Hashes || repoDirty
	explicitEarlierFrom := requestedFrom != "" && (required == "" || state.StageIndex(requestedFrom) < state.StageIndex(required))

	// Step 7: Handle manual code edits resumed at review -> cut a fresh checkpoint before reviewing (AC-10).
	if startStage == state.StageReview && repoDirty {
		repoDir := filepath.Join(taskDir, "repo")
		st.Version++
		chkSHA, chkTree, chkErr := gitops.CreateCheckpointCommit(repoDir, st.Version)
		if chkErr != nil {
			return st, fmt.Errorf("create checkpoint for manual code edits: %w", chkErr)
		}
		st.CheckpointSHA = chkSHA
		st.CheckpointTree = chkTree
		st.CandidateAvailable = true
		st.PendingCodeRevision = 0
		st.Hashes = curHashes
		st.InvalidateFromStage(state.StageReview)
		if err := e.commitState(taskDir, &st, "manual_code_checkpoint", state.ReasonManualCheckpoint, state.StageReview,
			fmt.Sprintf("created checkpoint v%d (%s) for manual workspace edits", st.Version, shortHash(chkSHA))); err != nil {
			return st, err
		}
		return e.executeFromStage(ctx, taskDir, &st, effCfg, state.StageReview)
	}

	// Step 8: Synchronize hashes, clear invalidated downstream stages, and preserve/reset pending revision pointers.
	if inputsChanged || explicitEarlierFrom {
		st.InvalidateFromStage(startStage)
		st.Hashes = curHashes
		if state.StageIndex(startStage) <= state.StageIndex(state.StageDesignReview) {
			st.PendingDesignRevision = 0
			st.PendingCodeRevision = 0
		} else if state.StageIndex(startStage) <= state.StageIndex(state.StageReview) {
			st.PendingCodeRevision = 0
		}
	} else if startStage == state.StageTest {
		// Re-running test cleanly clears any stale failed test evidence while keeping valid patch evidence.
		st.InvalidateFromStage(state.StageTest)
	}

	if err := e.commitState(taskDir, &st, "resume_started", state.ReasonResumeStarted, startStage,
		fmt.Sprintf("resuming task from stage %s (required=%s, inputs_changed=%t, repo_dirty=%t)", startStage, required, inputsChanged, repoDirty)); err != nil {
		return st, err
	}

	return e.executeFromStage(ctx, taskDir, &st, effCfg, startStage)
}

// verifyAndClearProcessGuard enforces TECH_DESIGN §3.2 and AC-09:
//   - IDLE: allowed immediately.
//   - RUNNING / LAUNCHING / UNKNOWN with proven OS reboot (both ActiveBootID and curBootID non-empty and distinct):
//     old OS process groups cannot survive reboot -> clear to IDLE and record reboot evidence event.
//   - RUNNING (same boot or missing boot_id): probe ActivePGID via kill(-pgid, 0).
//     Only GroupExited (ESRCH) allows clearing to IDLE; ALIVE or UNKNOWN rejects with exit code 2 without signaling.
//   - LAUNCHING / UNKNOWN without proven reboot (including historical records missing ActiveBootID):
//     always rejected with exit code 2 for manual verification.
func (e *Engine) verifyAndClearProcessGuard(taskDir string, st *state.TaskState, curBootID string, bootErr error) error {
	if st.ProcessState == "" || st.ProcessState == state.ProcessIdle {
		return nil
	}

	rebootProven := bootErr == nil &&
		strings.TrimSpace(st.ActiveBootID) != "" &&
		strings.TrimSpace(curBootID) != "" &&
		strings.TrimSpace(st.ActiveBootID) != strings.TrimSpace(curBootID)

	if rebootProven {
		oldState := st.ProcessState
		oldPGID := st.ActivePGID
		oldBoot := st.ActiveBootID
		oldAttempt := st.ActiveAttemptID
		clearActiveProcess(st)
		summary := fmt.Sprintf("cleared %s process guard (attempt=%s pgid=%d) after confirmed OS reboot (old_boot=%s -> cur_boot=%s)",
			oldState, oldAttempt, oldPGID, oldBoot, curBootID)
		return e.commitState(taskDir, st, "process_cleared_after_reboot", state.ReasonProcessClearedAfterReboot, st.CurrentStage, summary)
	}

	switch st.ProcessState {
	case state.ProcessRunning:
		if st.ActivePGID <= 0 {
			return newSafetyErr(CodeProcessGuard,
				fmt.Sprintf("cannot resume: process_state=RUNNING but active_pgid=%d is missing/invalid; inspect logs manually", st.ActivePGID), nil)
		}
		grpState, probeErr := e.opts.ProbeGroup(st.ActivePGID)
		switch grpState {
		case provider.GroupExited:
			oldPGID := st.ActivePGID
			oldAttempt := st.ActiveAttemptID
			clearActiveProcess(st)
			summary := fmt.Sprintf("verified prior process group exited (attempt=%s pgid=%d)", oldAttempt, oldPGID)
			return e.commitState(taskDir, st, "process_exit_verified", state.ReasonProcessExitVerified, st.CurrentStage, summary)
		case provider.GroupAlive:
			return newSafetyErr(CodeProcessGuard,
				fmt.Sprintf("cannot resume: prior process group pgid=%d (attempt=%s stage=%s) is still alive; wait for exit or stop it manually",
					st.ActivePGID, st.ActiveAttemptID, st.ActiveStage), nil)
		default:
			return newSafetyErr(CodeProcessGuard,
				fmt.Sprintf("cannot resume: prior process group pgid=%d liveness is UNKNOWN; refusing to proceed or signal", st.ActivePGID), probeErr)
		}

	case state.ProcessLaunching, state.ProcessUnknown:
		reason := "startup registration interrupted or exit state unknown"
		if strings.TrimSpace(st.ActiveBootID) == "" {
			reason = "historical state is missing active_boot_id; manual verification required"
		}
		return newSafetyErr(CodeProcessGuard,
			fmt.Sprintf("cannot resume: process_state=%s (attempt=%s pgid=%d): %s",
				st.ProcessState, st.ActiveAttemptID, st.ActivePGID, reason), nil)

	default:
		return newSafetyErr(CodeProcessGuard,
			fmt.Sprintf("cannot resume: unrecognized process_state %q", st.ProcessState), nil)
	}
}
