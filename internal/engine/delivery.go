package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fuga/internal/gitops"
	"fuga/internal/report"
	"fuga/internal/state"
	"fuga/internal/validator"
)

type ExportResult struct {
	State        state.TaskState
	PatchPath    string
	DeliveryPath string
}

const (
	CommitModeMerge  = "local_commit"
	CommitModeBranch = "local_branch"
)

// CommitOptions configures Engine.CommitLocal. Leaving NewBranch=false and Branch="" merges and
// commits onto origRepo's current local branch (never pushing); setting NewBranch=true or Branch
// creates a brand-new local branch without modifying origRepo's working tree.
type CommitOptions struct {
	Branch    string
	Message   string
	NewBranch bool
}

// CommitResult describes the outcome of Engine.CommitLocal.
type CommitResult struct {
	State            state.TaskState
	Mode             string
	Branch           string
	CommitSHA        string
	CommitMessage    string
	AlreadyCommitted bool
}

// Status reads the last atomic state snapshot even while a writer holds task.lock.
func (e *Engine) Status(taskID string) (state.TaskState, error) {
	taskDir, err := e.resolveTaskDir(taskID)
	if err != nil {
		return state.TaskState{}, err
	}
	return loadTaskState(taskDir)
}

// Ignore records a human disposition without changing the archived review.
func (e *Engine) Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error) {
	findingID = strings.TrimSpace(findingID)
	reason = strings.TrimSpace(reason)
	if findingID == "" || reason == "" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "finding ID and a non-empty --reason are required", nil)
	}
	taskDir, st, lock, err := e.openDeliveryTask(taskID, "ignore")
	if err != nil {
		return st, err
	}
	defer lock.Release()

	review, err := selectReview(taskDir, st, strings.TrimSpace(reportAttemptID), findingID)
	if err != nil {
		return st, err
	}
	cfg, err := e.effectiveConfig(st)
	if err != nil {
		return st, err
	}
	cur, dirty, err := e.collectCurrentInputs(taskDir, st, cfg)
	if err != nil {
		return st, err
	}
	upstreamChanged := cur.TaskSpec != st.Hashes.TaskSpec ||
		cur.DecisionMD != st.Hashes.DecisionMD ||
		cur.DesignMD != st.Hashes.DesignMD ||
		(review.Stage == state.StageReview && cur.GuidanceMD != st.Hashes.GuidanceMD)
	if upstreamChanged || (dirty && review.Stage == state.StageReview) {
		return st, newSafetyErr(CodeResumeRequired, "review inputs changed; resume before issuing a disposition", nil)
	}
	if _, err := state.ReconcileEvents(taskDir, st); err != nil {
		return st, err
	}

	for _, prev := range st.IgnoredFindings {
		if prev.Stage != review.Stage || prev.TargetHash != review.TargetHash ||
			prev.ReportAttemptID != review.AttemptID || prev.FindingID != findingID {
			continue
		}
		if prev.Reason == reason {
			return st, nil
		}
		return st, newUsageErr(CodeInvalidInput, fmt.Sprintf("%s already has a recorded disposition for %s",
			findingID, review.AttemptID), nil)
	}

	st.IgnoredFindings = append(st.IgnoredFindings, state.IgnoredFinding{
		Stage:           review.Stage,
		TargetHash:      review.TargetHash,
		ReportAttemptID: review.AttemptID,
		FindingID:       findingID,
		Status:          validator.StatusIgnored,
		Reason:          reason,
		DecidedAt:       e.opts.Now().Format(time.RFC3339),
	})
	if len(remainingOpenBlocking(&st, review.Stage, review.ReviewEvidence)) == 0 {
		if st.CompletedStages == nil {
			st.CompletedStages = map[string]bool{}
		}
		st.CompletedStages[review.Stage] = true
	}
	summary := fmt.Sprintf("%s ignored for report %s (target %s): %s", findingID, review.AttemptID, review.TargetHash, reason)
	err = e.commitState(taskDir, &st, "finding_ignored", state.ReasonFindingIgnored, review.Stage, summary)
	return st, err
}

func selectReview(taskDir string, st state.TaskState, attemptID, findingID string) (report.Review, error) {
	matches := []report.Review{}
	for _, review := range report.CurrentReviews(st) {
		if attemptID != "" && review.AttemptID != attemptID {
			continue
		}
		if slices.Contains(review.BlockingFindingIDs, findingID) {
			matches = append(matches, review)
		}
	}
	if len(matches) > 1 {
		return report.Review{}, ambiguousFinding(findingID)
	}
	if len(matches) == 0 {
		return report.Review{}, newUsageErr(CodeInvalidInput, fmt.Sprintf(
			"%s is not blocking in the selected current report; use fuga status for active reports", findingID), nil)
	}
	review := matches[0]
	raw, err := review.Read(taskDir)
	if err != nil || !slices.Equal(raw.BlockingFindingIDs(), review.BlockingFindingIDs) {
		return report.Review{}, newSafetyErr(CodeValidationFailed, "selected review archive could not be verified", err)
	}
	if attemptID != "" {
		return review, nil
	}

	// A shorthand reference must be unique across design and code, including superseded attempts.
	seen := map[string]bool{review.AttemptID: true}
	for _, active := range report.CurrentReviews(st) {
		if seen[active.AttemptID] {
			continue
		}
		seen[active.AttemptID] = true
		raw, err := active.Read(taskDir)
		if err != nil {
			return report.Review{}, newSafetyErr(CodeValidationFailed, "cannot check active reports; specify --report", err)
		}
		if containsFinding(raw, findingID) {
			return report.Review{}, ambiguousFinding(findingID)
		}
	}
	for _, attempt := range st.StageHistory {
		isReview := attempt.Stage == state.StageDesignReview || attempt.Stage == state.StageReview
		if !isReview || attempt.ReportPath == "" || seen[attempt.AttemptID] {
			continue
		}
		seen[attempt.AttemptID] = true
		raw, err := report.ReadReview(taskDir, attempt.ReportPath)
		if err != nil {
			// A malformed rejected output contains no usable Finding IDs. Syntax
			// errors, type mismatches (e.g. "findings": "none"), and invalid
			// location.paragraph values can all result from rejected model output,
			// so skip any of them for a failed attempt.
			var syntax *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			recoverable := errors.As(err, &syntax) || errors.As(err, &typeErr) ||
				errors.Is(err, validator.ErrInvalidLocationParagraph)
			if attempt.Result == state.StageResultFailed && recoverable {
				continue
			}
			return report.Review{}, newSafetyErr(CodeValidationFailed, "cannot check report history; specify --report", err)
		}
		if containsFinding(raw, findingID) {
			return report.Review{}, ambiguousFinding(findingID)
		}
	}
	return review, nil
}

func containsFinding(raw validator.ReviewReport, findingID string) bool {
	return slices.ContainsFunc(raw.Findings, func(f validator.Finding) bool { return f.ID == findingID })
}

func ambiguousFinding(id string) error {
	return newUsageErr(CodeInvalidInput,
		fmt.Sprintf("%s occurs in multiple reports; use fuga status and specify --report <attempt-id>", id), nil)
}

// Export rebuilds delivery artifacts, or returns the verified copies after merge cleanup.
func (e *Engine) Export(taskID string, force bool) (ExportResult, error) {
	taskDir, st, lock, err := e.openDeliveryTask(taskID, "export")
	result := ExportResult{State: st}
	if err != nil {
		return result, err
	}
	defer lock.Release()

	if st.CheckpointSHA == "" || st.CheckpointTree == "" {
		return result, newBlockedErr(CodePatchVerifyFailed, "no checkpoint available for patch export", nil)
	}
	if mergedWorktreeRemoved(taskDir, st) {
		patchPath := verifiedPatchPath(taskDir, st)
		if patchPath == "" {
			return result, newBlockedErr(CodePatchVerifyFailed, "archived patch is missing or does not match its verified digest", nil)
		}
		deliveryPath := filepath.Join(taskDir, "delivery.md")
		if _, err := os.Stat(deliveryPath); err != nil {
			return result, fmt.Errorf("read archived delivery report: %w", err)
		}
		result.PatchPath = patchPath
		result.DeliveryPath = deliveryPath
		return result, nil
	}
	cfg, err := e.effectiveConfig(st)
	if err != nil {
		return result, err
	}
	cur, dirty, err := e.collectCurrentInputs(taskDir, st, cfg)
	if err != nil {
		return result, err
	}
	if cur != st.Hashes || (dirty && !force) {
		return result, newSafetyErr(CodeResumeRequired, "candidate inputs changed; resume before exporting", nil)
	}
	quality := st.QualityEvidence()
	quality.PatchAttempted = true
	quality.PatchVerified = true
	if !force && !canDeliver(state.ComputeQualityStatus(quality)) {
		return result, newBlockedErr(CodeStageBlocked, "current review or verification did not pass; use export --force", nil)
	}
	// Non-force export must only refresh evidence for a fully completed delivery;
	// otherwise delivery.md could report quality_status = PASSED while the task is
	// still WAITING_USER (which cannot be represented by a passing exit code).
	if !force && st.TaskStatus != state.TaskCompleted {
		return result, newSafetyErr(CodeResumeRequired,
			"task has not completed delivery; run fuga resume to finish, or use export --force to export evidence", nil)
	}
	if _, err := state.ReconcileEvents(taskDir, st); err != nil {
		return result, err
	}
	if err := rebuildPatch(taskDir, &st); err != nil {
		if saveErr := e.commitState(taskDir, &st, "patch_verify_failed", state.ReasonPatchVerifyFailed, "patch", err.Error()); saveErr != nil {
			err = saveErr
		}
		result.State = st
		return result, err
	}

	// Q-005: exporting evidence leaves the task lifecycle unchanged.
	st.QualityStatus = state.ComputeQualityStatus(st.QualityEvidence())
	if err := writeDelivery(taskDir, st); err != nil {
		return result, err
	}
	if err := e.commitState(taskDir, &st, "candidate_exported", state.ReasonCandidateExported, "delivery", "rebuilt and verified candidate.patch; refreshed delivery.md"); err != nil {
		result.State = st
		return result, err
	}

	result.State = st
	result.PatchPath = filepath.Join(taskDir, st.Evidence.Patch.PatchPath)
	result.DeliveryPath = filepath.Join(taskDir, "delivery.md")
	return result, nil
}

// CommitLocal merges and commits the verified task patch into origRepo locally (never executing
// git push). The default mode applies the patch on the current local branch and removes the task
// worktree after recording delivery. The new-branch mode leaves both worktrees in place.
func (e *Engine) CommitLocal(taskID string, opts CommitOptions) (CommitResult, error) {
	taskDir, st, lock, err := e.openDeliveryTask(taskID, "commit")
	result := CommitResult{State: st}
	if err != nil {
		return result, err
	}
	defer lock.Release()

	if st.CheckpointSHA == "" || st.CheckpointTree == "" {
		return result, newBlockedErr(CodeCommitFailed, "no checkpoint available for local commit", nil)
	}
	mode := CommitModeMerge
	branchName := strings.TrimSpace(opts.Branch)
	if opts.NewBranch || branchName != "" {
		mode = CommitModeBranch
		if branchName == "" {
			branchName = "fuga/" + st.TaskID
		}
	}
	if mode == CommitModeMerge && mergedWorktreeRemoved(taskDir, st) {
		return recordedCommit(st, true), nil
	}

	cfg, err := e.effectiveConfig(st)
	if err != nil {
		return result, err
	}
	cur, dirty, err := e.collectCurrentInputs(taskDir, st, cfg)
	if err != nil {
		return result, err
	}
	if cur != st.Hashes || dirty {
		return result, newSafetyErr(CodeResumeRequired, "candidate inputs changed; resume before local commit", nil)
	}
	if st.TaskStatus != state.TaskCompleted || !canDeliver(st.QualityStatus) {
		return result, newBlockedErr(CodeStageBlocked,
			fmt.Sprintf("only COMPLETED tasks with PASSED or ACCEPTED_WITH_RISKS quality can be committed (current: %s / %s)", st.TaskStatus, st.QualityStatus), nil)
	}
	if _, err := state.ReconcileEvents(taskDir, st); err != nil {
		return result, err
	}

	patchPath := verifiedPatchPath(taskDir, st)
	patchRebuilt := patchPath == ""
	if patchRebuilt {
		if err := rebuildPatch(taskDir, &st); err != nil {
			_ = e.commitState(taskDir, &st, "patch_verify_failed", state.ReasonPatchVerifyFailed, "patch", err.Error())
			result.State = st
			return result, err
		}
		patchPath = filepath.Join(taskDir, st.Evidence.Patch.PatchPath)
	}

	// Retry unfinished delivery bookkeeping without re-applying a recorded commit.
	if del := st.Evidence.Delivery; del != nil && del.CheckpointTree == st.CheckpointTree && del.Mode == mode {
		if mode == CommitModeMerge || del.Branch == branchName {
			result = recordedCommit(st, true)
			if patchRebuilt {
				err := e.commitState(
					taskDir, &st, "candidate_exported", state.ReasonCandidateExported, "delivery", "rebuilt and verified candidate.patch",
				)
				result.State = st
				if err != nil {
					return result, err
				}
			}
			return finishLocalDelivery(taskDir, result, writeDelivery(taskDir, st))
		}
	}

	message := strings.TrimSpace(opts.Message)
	if message == "" {
		if title := strings.TrimSpace(st.Title); title != "" {
			message = fmt.Sprintf("%s (fuga: %s)", title, st.TaskID)
		} else {
			message = fmt.Sprintf("fuga: deliver %s", st.TaskID)
		}
	}

	bootID, _ := e.opts.BootID()
	repoLock, err := AcquireRepoDeliverLock(st.OrigRepo, "commit", bootID, e.opts.Now())
	if err != nil {
		return result, err
	}
	defer repoLock.Release()

	var committedBranch, commitSHA string
	var eventName, reasonCode string
	if mode == CommitModeMerge {
		committedBranch, commitSHA, err = gitops.ApplyPatchAndCommit(st.OrigRepo, st.BaseSHA, st.CheckpointTree, patchPath, message)
		if err != nil {
			code := CodeCommitFailed
			if errors.Is(err, gitops.ErrDirtyDeliveryWorktree) {
				code = CodeCommitTargetDirty
			}
			return result, newBlockedErr(code, "local merge-commit failed", err)
		}
		eventName = "local_committed"
		reasonCode = state.ReasonLocalCommitted
	} else {
		commitSHA, err = gitops.CommitToNewBranch(st.OrigRepo, st.BaseSHA, st.CheckpointTree, branchName, message)
		if err != nil {
			return result, newBlockedErr(CodeCommitFailed, "local branch commit failed", err)
		}
		committedBranch = branchName
		eventName = "branch_committed"
		reasonCode = state.ReasonBranchCommitted
	}

	st.Evidence.Delivery = &state.DeliveryEvidence{
		Mode:           mode,
		Branch:         committedBranch,
		CommitSHA:      commitSHA,
		CommitMessage:  message,
		CheckpointTree: st.CheckpointTree,
		CommittedAt:    e.opts.Now().Format(time.RFC3339),
	}
	reportErr := writeDelivery(taskDir, st)
	summary := fmt.Sprintf("committed locally to branch %s (%s): %s", committedBranch, shortHash(commitSHA), message)
	if err := e.commitState(taskDir, &st, eventName, reasonCode, "delivery", summary); err != nil {
		return recordedCommit(st, false), err
	}
	return finishLocalDelivery(taskDir, recordedCommit(st, false), reportErr)
}

func recordedCommit(st state.TaskState, alreadyCommitted bool) CommitResult {
	del := st.Evidence.Delivery
	return CommitResult{
		State:            st,
		Mode:             del.Mode,
		Branch:           del.Branch,
		CommitSHA:        del.CommitSHA,
		CommitMessage:    del.CommitMessage,
		AlreadyCommitted: alreadyCommitted,
	}
}

func finishLocalDelivery(taskDir string, result CommitResult, reportErr error) (CommitResult, error) {
	if reportErr != nil {
		return result, fmt.Errorf("local commit %s recorded; write delivery report: %w", result.CommitSHA, reportErr)
	}
	if result.Mode == CommitModeMerge {
		repoDir := filepath.Join(taskDir, "repo")
		if err := gitops.RemoveWorktree(result.State.OrigRepo, repoDir); err != nil {
			return result, fmt.Errorf("local commit %s recorded; remove task worktree: %w", result.CommitSHA, err)
		}
	}
	return result, nil
}

func mergedWorktreeRemoved(taskDir string, st state.TaskState) bool {
	del := st.Evidence.Delivery
	if del == nil || del.Mode != CommitModeMerge {
		return false
	}
	if del.CommitSHA == "" || del.CheckpointTree != st.CheckpointTree {
		return false
	}
	_, err := os.Lstat(filepath.Join(taskDir, "repo"))
	return errors.Is(err, os.ErrNotExist)
}

func verifiedPatchPath(taskDir string, st state.TaskState) string {
	patch := st.Evidence.Patch
	if !st.QualityEvidence().PatchVerified || patch.SHA256 == "" {
		return ""
	}
	path := filepath.Join(taskDir, patch.PatchPath)
	if digest, err := state.SHA256File(path); err == nil && digest == patch.SHA256 {
		return path
	}
	return ""
}

// UpdateDecision atomically appends human architectural feedback to <task-dir>/decision.md while
// holding task.lock and verifying IDLE process state. It intentionally leaves st.Hashes.DecisionMD
// unchanged so a subsequent Resume naturally detects the input hash change and re-runs from the
// earliest affected stage (design when enabled, else dev).
func (e *Engine) UpdateDecision(taskID, feedback string) (state.TaskState, error) {
	return e.updateDecision(taskID, feedback, nil)
}

// DesignTarget identifies the reviewed design shown to the user. A task may
// stay paused while another client edits its files without changing the seq.
type DesignTarget struct {
	TaskID  string
	Seq     int64
	Version int
	Hash    string
}

func (t DesignTarget) Matches(st state.TaskState, dir string) bool {
	if st.TaskID != t.TaskID || st.TransitionSeq != t.Seq || st.Version != t.Version ||
		!st.PauseAfterDesign || st.TaskStatus != state.TaskWaitingUser || st.ProcessState != state.ProcessIdle ||
		!st.IsStageValidlyCompleted(state.StageDesignReview) || st.IsStageValidlyCompleted(state.StageDev) ||
		t.Hash == "" || st.Hashes.DesignMD != t.Hash || !filepath.IsLocal(st.ActiveDesignPath) {
		return false
	}
	hash, err := state.SHA256File(filepath.Join(dir, st.ActiveDesignPath))
	if err != nil || hash != t.Hash {
		return false
	}
	decision, err := state.HashOptionalFile(filepath.Join(dir, "decision.md"))
	return err == nil && decision == st.Hashes.DecisionMD
}

func (e *Engine) UpdateDesignDecision(target DesignTarget, feedback string) (state.TaskState, error) {
	return e.updateDecision(target.TaskID, feedback, &target)
}

func (e *Engine) updateDecision(taskID, feedback string, target *DesignTarget) (state.TaskState, error) {
	feedback = strings.TrimSpace(feedback)
	if feedback == "" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "decision feedback must not be empty", nil)
	}
	taskDir, st, lock, err := e.openDeliveryTask(taskID, "decision")
	if err != nil {
		return st, err
	}
	defer lock.Release()

	if target != nil && !target.Matches(st, taskDir) {
		return st, newSafetyErr(CodeInvalidInput, "reviewed design or decision has changed", nil)
	}
	decisionPath := filepath.Join(taskDir, "decision.md")
	var existing string
	if data, rerr := os.ReadFile(decisionPath); rerr == nil {
		existing = strings.TrimRight(string(data), "\n")
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return st, fmt.Errorf("read decision.md: %w", rerr)
	}

	var next strings.Builder
	if existing != "" {
		next.WriteString(existing)
		next.WriteString("\n\n")
	}
	fmt.Fprintf(&next, "## 人工反馈 (%s)\n\n%s\n", e.opts.Now().Format(time.RFC3339), feedback)

	tmpPath := decisionPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return st, fmt.Errorf("open temp decision.md: %w", err)
	}
	if _, err := f.WriteString(next.String()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return st, fmt.Errorf("write temp decision.md: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return st, fmt.Errorf("sync temp decision.md: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return st, fmt.Errorf("close temp decision.md: %w", err)
	}
	if err := os.Rename(tmpPath, decisionPath); err != nil {
		_ = os.Remove(tmpPath)
		return st, fmt.Errorf("rename temp decision.md: %w", err)
	}
	return st, nil
}

// SteerOptions configures human-authorized code-level steering and forward-fix recovery.
type SteerOptions struct {
	Guidance           string
	IncludeTestFailure bool
	GrantRevision      bool
}

// SteerTask atomically appends code-level human guidance (plus any active code-review blockers or
// local test failure excerpt) to <task-dir>/guidance.md without invalidating an approved design.md,
// and optionally grants +1 human-authorized code revision round (audited in events.jsonl).
func (e *Engine) SteerTask(taskID string, opts SteerOptions) (state.TaskState, error) {
	taskDir, st, lock, err := e.openDeliveryTask(taskID, "steer")
	if err != nil {
		return st, err
	}
	defer lock.Release()

	if mergedWorktreeRemoved(taskDir, st) {
		return st, newSafetyErr(CodeStageBlocked,
			"task worktree was removed after local merge; initialize a new task to continue", nil)
	}
	if _, err := state.ReconcileEvents(taskDir, st); err != nil {
		return st, err
	}

	note := strings.TrimSpace(opts.Guidance)
	var openFindingsJSON string
	if cr := st.Evidence.CodeReview; cr != nil && cr.ReportPath != "" && filepath.IsLocal(cr.ReportPath) {
		if len(remainingOpenBlocking(&st, state.StageReview, cr)) > 0 {
			raw := extractOpenFindingsJSON(filepath.Join(taskDir, cr.ReportPath), &st, state.StageReview, cr)
			if raw != "" && raw != "[]" {
				openFindingsJSON = raw
			}
		}
	}

	var testLogTail string
	if opts.IncludeTestFailure && st.Evidence.Test != nil && !st.Evidence.Test.IsPassed() {
		testLogTail = readSafeTestTail(taskDir, st.Evidence.Test.LogPath, 4096)
	}

	if note == "" && openFindingsJSON == "" && testLogTail == "" {
		return st, newUsageErr(CodeInvalidInput, "guidance text or active review blocker / test failure is required", nil)
	}

	guidancePath := filepath.Join(taskDir, "guidance.md")
	var existing string
	if data, rerr := os.ReadFile(guidancePath); rerr == nil {
		existing = strings.TrimRight(string(data), "\n")
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return st, fmt.Errorf("read guidance.md: %w", rerr)
	}

	var next strings.Builder
	if existing != "" {
		next.WriteString(existing)
		next.WriteString("\n\n")
	}
	fmt.Fprintf(&next, "## 人工修复指导 (%s)\n", e.opts.Now().Format(time.RFC3339))
	if note != "" {
		next.WriteString("\n")
		next.WriteString(note)
		next.WriteString("\n")
	}
	if openFindingsJSON != "" {
		next.WriteString("\n### 待修复的阻塞代码评审项\n\n```json\n")
		next.WriteString(strings.TrimSpace(openFindingsJSON))
		next.WriteString("\n```\n")
	}
	if testLogTail != "" {
		next.WriteString("\n### 上一轮本地验证失败日志摘录\n\n```text\n")
		next.WriteString(strings.TrimSpace(testLogTail))
		next.WriteString("\n```\n")
	}

	if err := writeAtomicText(guidancePath, next.String()); err != nil {
		return st, fmt.Errorf("write guidance.md: %w", err)
	}

	if opts.GrantRevision && st.CheckpointSHA != "" {
		if st.CodeRevisionCount >= st.MaxRevisions {
			st.MaxRevisions = st.CodeRevisionCount + 1
		}
		st.CodeRevisionCount++
		st.Version++
	}
	if minCalls := st.AgentCallsUsed + 2; st.MaxAgentCalls < minCalls {
		st.MaxAgentCalls = minCalls
	}

	summary := fmt.Sprintf("recorded guidance.md (rev %d/%d, calls %d/%d)",
		st.CodeRevisionCount, st.MaxRevisions, st.AgentCallsUsed, st.MaxAgentCalls)
	if err := e.commitState(taskDir, &st, "human_steered", state.ReasonHumanSteered, state.StageDev, summary); err != nil {
		return st, err
	}
	return st, nil
}

func writeAtomicText(targetPath, content string) error {
	tmpPath := targetPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func readSafeTestTail(taskDir, rel string, maxBytes int64) string {
	rel = strings.TrimSpace(rel)
	if rel == "" || !filepath.IsLocal(rel) {
		return ""
	}
	root, err := filepath.EvalSymlinks(taskDir)
	if err != nil {
		return ""
	}
	p := filepath.Join(root, rel)
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	if local, rerr := filepath.Rel(root, resolved); rerr != nil || !filepath.IsLocal(local) {
		return ""
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return ""
	}
	if int64(len(data)) > maxBytes {
		data = data[int64(len(data))-maxBytes:]
	}
	return string(data)
}

func (e *Engine) openDeliveryTask(taskID, command string) (string, state.TaskState, *TaskLock, error) {
	taskDir, err := e.resolveTaskDir(taskID)
	if err != nil {
		return "", state.TaskState{}, nil, err
	}
	bootID, _ := e.opts.BootID()
	lock, err := AcquireTaskLock(taskDir, command, bootID, e.opts.Now())
	if err != nil {
		return "", state.TaskState{}, nil, err
	}
	st, err := loadTaskState(taskDir)
	if err == nil && st.ProcessState != state.ProcessIdle {
		err = newSafetyErr(CodeProcessGuard, "task has an active or unverified process group; use fuga resume", nil)
	}
	if err != nil {
		_ = lock.Release()
		return "", st, nil, err
	}
	return taskDir, st, lock, nil
}

func canDeliver(quality string) bool {
	return quality == state.QualityPassed || quality == state.QualityAcceptedWithRisks
}

func writeDelivery(taskDir string, st state.TaskState) error {
	changes, err := gitops.ChangeSummary(filepath.Join(taskDir, "repo"), st.BaseSHA, st.CheckpointSHA)
	if err != nil {
		return err
	}
	return report.WriteDelivery(taskDir, st, changes)
}
