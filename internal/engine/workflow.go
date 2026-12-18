package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/prompt"
	"fuga/internal/provider"
	"fuga/internal/state"
	"fuga/internal/validator"
)

const (
	maxPromptDiffBytes         = 128 * 1024
	maxReviewValidationRetries = 1
)

func (e *Engine) executeFromStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	startStage string,
) (state.TaskState, error) {
	curStage := startStage

	for curStage != "" {
		switch curStage {
		case state.StageDesign:
			if !st.EnableDesignStage {
				curStage = state.StageDev
				continue
			}
			next, err := e.runDesignStage(ctx, taskDir, st, cfg, false)
			if err != nil {
				return *st, err
			}
			curStage = next

		case state.StageDesignReview:
			if !st.EnableDesignStage {
				curStage = state.StageDev
				continue
			}
			next, err := e.runDesignReviewStage(ctx, taskDir, st, cfg)
			if err != nil {
				return *st, err
			}
			curStage = next

		case state.StageDev:
			next, err := e.runDevOrFixStage(ctx, taskDir, st, cfg, false)
			if err != nil {
				return *st, err
			}
			curStage = next

		case state.StageReview:
			next, err := e.runCodeReviewStage(ctx, taskDir, st, cfg)
			if err != nil {
				return *st, err
			}
			curStage = next

		case state.StageTest:
			next, err := e.runTestStage(ctx, taskDir, st, cfg)
			if err != nil {
				return *st, err
			}
			curStage = next

		default:
			return *st, newUsageErr(CodeInvalidInput, fmt.Sprintf("unknown stage %q", curStage), nil)
		}
	}

	// If workflow paused cleanly for user confirmation (e.g. --pause-after-design) before all stages finished,
	// return immediately without attempting patch export.
	if st.TaskStatus == state.TaskWaitingUser || state.FirstUnfinishedStage(*st) != "" {
		return *st, nil
	}

	return e.ensurePatchAndFinalize(taskDir, st)
}

func (e *Engine) runDesignStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	allocateRevision bool,
) (string, error) {
	agentCfg := cfg.StageProvider(state.StageDesign)
	repoDir := filepath.Join(taskDir, "repo")

	// Capture previous design and review findings before version bump (when revising).
	var prevDesign, openFindingsJSON, nonBlockingFindingsJSON string
	revRound := st.PendingDesignRevision
	if allocateRevision && revRound == 0 {
		revRound = st.DesignRevisionCount + 1
	}
	if revRound == 0 && st.Evidence.PreContextRenderedPath == "" {
		if _, err := e.runStageHooks(ctx, taskDir, st, cfg, state.StageDesign); err != nil {
			return "", err
		}
	}
	beforeRepoSnap, err := gitops.WorkspaceSnapshot(repoDir, cfg.IgnoreBuildGlobs)
	if err != nil {
		return "", fmt.Errorf("snapshot repo before design: %w", err)
	}
	if revRound > 0 {
		if st.ActiveDesignPath != "" {
			if data, rerr := os.ReadFile(filepath.Join(taskDir, st.ActiveDesignPath)); rerr == nil {
				prevDesign = string(data)
			}
		}
		if st.Evidence.DesignReview != nil && st.Evidence.DesignReview.ReportPath != "" {
			reportPath := filepath.Join(taskDir, st.Evidence.DesignReview.ReportPath)
			openFindingsJSON = extractOpenFindingsJSON(reportPath, st, state.StageDesignReview, st.Evidence.DesignReview)
			nonBlockingFindingsJSON = extractMediumFindingsJSON(reportPath)
		} else {
			_, openFindingsJSON, nonBlockingFindingsJSON = loadPriorReviewContext(taskDir, st, state.StageDesignReview)
		}
	}

	startSummary := fmt.Sprintf("starting design (v%d)", st.Version)
	if revRound > 0 {
		startSummary = fmt.Sprintf("starting design revision %d/%d", revRound, st.MaxRevisions)
	}
	attemptID, err := e.beginTrackedAttempt(taskDir, st, attemptPrep{
		stage:              state.StageDesign,
		consumeAgentBudget: true,
		allocateDesignRev:  allocateRevision,
		emitStageStarted:   true,
		startSummary:       startSummary,
		cfg:                &cfg,
	})
	if err != nil {
		return "", err
	}

	taskSpec, decisionMD, err := readTaskSpecAndDecision(taskDir)
	if err != nil {
		clearActiveProcess(st)
		_ = e.saveStateOnly(taskDir, st)
		return "", err
	}

	designRelPath := fmt.Sprintf("v%d/design.md", st.Version)
	attemptDir := filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "attempts", attemptID)
	attemptOutPath := filepath.Join(attemptDir, "design.md")

	renderedPrompt, err := prompt.RenderDesign(prompt.DesignInput{
		TaskID:                  st.TaskID,
		TaskSpec:                taskSpec,
		DecisionMD:              decisionMD,
		ExternalContext:         loadPreContextPrompt(taskDir, *st),
		DesignOutputPath:        designRelPath,
		PreviousDesign:          prevDesign,
		OpenFindingsJSON:        openFindingsJSON,
		NonBlockingFindingsJSON: nonBlockingFindingsJSON,
		RevisionRound:           revRound,
	})
	if err != nil {
		clearActiveProcess(st)
		_ = e.saveStateOnly(taskDir, st)
		return "", err
	}

	sctx, cancel := context.WithTimeout(ctx, cfg.StageTimeout(state.StageDesign))
	defer cancel()

	startedAt := e.opts.Now()
	onEvent, closeStream := e.makeAttemptEventSink(state.StageDesign, attemptDir, attemptID)
	res, runErr := e.designProv.Run(sctx, provider.RunRequest{
		Role:           provider.RoleDev,
		WorkDir:        repoDir,
		AttemptDir:     attemptDir,
		OutputPath:     attemptOutPath,
		AttemptID:      attemptID,
		Prompt:         renderedPrompt,
		RequestedModel: agentCfg.Model,
		Budget:         stageAttemptBudget(agentCfg),
		IdleTimeout:    cfg.StageIdleTimeout(),
		OnStart:        e.makeOnStart(taskDir, st),
		OnEvent:        onEvent,
	})
	closeStream()
	if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
		return "", finishErr
	}

	// Verify repo was untouched during design stage.
	afterRepoSnap, snapErr := gitops.WorkspaceSnapshot(repoDir, cfg.IgnoreBuildGlobs)
	repoTouched := snapErr == nil && afterRepoSnap != beforeRepoSnap

	rec := buildStageRecord(st, attemptID, state.StageDesign, startedAt, e.opts.Now(), e.designProv.Name(), res)
	if runErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			rec.Result = state.StageResultBlocked
			rec.Summary = "design stage cancelled by user"
			rec.ReasonCode = state.ReasonTaskCancelled
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "task_cancelled", rec.ReasonCode, state.StageDesign, rec.Summary)
			return "", newBlockedErr(CodeStageBlocked, rec.Summary, ctx.Err())
		}
		rec.Result = state.StageResultFailed
		rec.Summary = runErr.Error()
		rec.ReasonCode = state.ReasonStageExecutionFailed
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "stage_failed", rec.ReasonCode, state.StageDesign, runErr.Error())
		return "", newBlockedErr(CodeStageBlocked, "design stage execution failed", runErr)
	}

	// Verify runtime model identity against frozen binding (AC-02).
	if idErr := provider.VerifyRuntimeIdentity(res.Identity, st.Models.ForStage(state.StageDesign).ActualModel, st.Models.ForStage(state.StageDesignReview).ActualModel); idErr != nil {
		if repoTouched {
			e.isolateAndRestoreRepo(repoDir, st, attemptDir, "drifted.diff")
		}
		rec.Result = state.StageResultBlocked
		rec.Summary = idErr.Error()
		rec.ReasonCode = state.ReasonModelIdentityViolation
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "model_identity_violation", rec.ReasonCode, state.StageDesign, idErr.Error())
		return "", identityBlockedErr(idErr)
	}

	if repoTouched {
		e.isolateAndRestoreRepo(repoDir, st, attemptDir, "design-tamper.diff")
		rec.Result = state.StageResultBlocked
		rec.Summary = "design stage modified repository files"
		rec.ReasonCode = state.ReasonDesignWorkspaceChanged
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "stage_blocked", rec.ReasonCode, state.StageDesign, rec.Summary)
		return "", newBlockedErr(CodeTamperDetected, rec.Summary, nil)
	}

	designContent := strings.TrimSpace(res.OutputText)
	if designContent == "" {
		rec.Result = state.StageResultFailed
		rec.Summary = "design output is empty"
		rec.ReasonCode = state.ReasonDesignOutputEmpty
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "stage_failed", rec.ReasonCode, state.StageDesign, rec.Summary)
		return "", newBlockedErr(CodeValidationFailed, rec.Summary, nil)
	}

	designAbsPath := filepath.Join(taskDir, designRelPath)
	if err := os.MkdirAll(filepath.Dir(designAbsPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(designAbsPath, []byte(res.OutputText), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", designRelPath, err)
	}
	designHash, err := state.SHA256File(designAbsPath)
	if err != nil {
		return "", err
	}

	rec.Result = state.StageResultPassed
	rec.ReportPath = designRelPath
	rec.Summary = fmt.Sprintf("design written to %s (sha256=%s)", designRelPath, shortHash(designHash))
	rec.ReasonCode = state.ReasonDesignSaved
	st.StageHistory = append(st.StageHistory, rec)
	st.ActiveDesignPath = designRelPath
	st.Hashes.DesignMD = designHash
	st.PendingDesignRevision = 0
	st.CompletedStages[state.StageDesign] = true
	delete(st.CompletedStages, state.StageDesignReview)
	st.Evidence.DesignReview = nil

	if err := e.commitState(taskDir, st, "stage_completed", rec.ReasonCode, state.StageDesign, rec.Summary); err != nil {
		return "", err
	}
	return state.StageDesignReview, nil
}

func (e *Engine) runDesignReviewStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
) (string, error) {
	agentCfg := cfg.StageProvider(state.StageDesignReview)
	if st.ActiveDesignPath == "" {
		return state.StageDesign, nil
	}
	designAbsPath := filepath.Join(taskDir, st.ActiveDesignPath)
	designBytes, err := os.ReadFile(designAbsPath)
	if err != nil {
		return "", fmt.Errorf("read active design %s: %w", st.ActiveDesignPath, err)
	}
	beforeHash := state.SHA256Bytes(designBytes)

	// If we already have a valid DesignReview bound to this exact design_hash (e.g., user ran `ignore` and resumed),
	// re-evaluate remaining open blocking findings without wasting an agent call.
	if st.Evidence.DesignReview != nil && st.Evidence.DesignReview.Valid && st.Evidence.DesignReview.TargetHash == beforeHash {
		openIDs := remainingOpenBlocking(st, state.StageDesignReview, st.Evidence.DesignReview)
		if len(openIDs) == 0 {
			st.CompletedStages[state.StageDesignReview] = true
			if err := e.commitState(taskDir, st, "stage_completed", state.ReasonReviewPassed, state.StageDesignReview, "design review cleared via existing valid report"); err != nil {
				return "", err
			}
			if st.PauseAfterDesign {
				st.TaskStatus = state.TaskWaitingUser
				_ = e.commitState(taskDir, st, "awaiting_design_confirmation", state.ReasonDesignConfirmationRequired, state.StageDesignReview, "design review passed; paused per --pause-after-design")
				return "", nil
			}
			return state.StageDev, nil
		}
		return e.handleDesignReviewBlocking(ctx, taskDir, st, cfg, openIDs)
	}

	repoDir := filepath.Join(taskDir, "repo")
	beforeRepoSnap, err := gitops.WorkspaceSnapshot(repoDir, cfg.IgnoreBuildGlobs)
	if err != nil {
		return "", fmt.Errorf("snapshot repo before design-review: %w", err)
	}
	taskSpec, decisionMD, err := readTaskSpecAndDecision(taskDir)
	if err != nil {
		return "", err
	}
	priorOpen, priorOpenJSON, _ := loadPriorReviewContext(taskDir, st, state.StageDesignReview)
	schemaJSON := validator.DesignReviewSchemaJSON(st.Models.ForStage(state.StageDesignReview).ActualModel, beforeHash)

	var (
		attemptID          string
		reportRelPath      string
		cleanedJSON        string
		report             validator.ReviewReport
		rec                state.StageRecord
		validationFeedback string
	)
	for valRetry := 0; ; valRetry++ {
		renderedPrompt, err := prompt.RenderDesignReview(prompt.DesignReviewInput{
			TaskID:                st.TaskID,
			TaskSpec:              taskSpec,
			DecisionMD:            decisionMD,
			ExternalContext:       loadPreContextPrompt(taskDir, *st),
			DesignPath:            st.ActiveDesignPath,
			DesignHash:            beforeHash,
			DesignContent:         string(designBytes),
			ExpectedReviewerModel: st.Models.ForStage(state.StageDesignReview).ActualModel,
			PriorOpenFindingIDs:   priorOpen,
			PriorOpenFindingsJSON: priorOpenJSON,
			RevisionRound:         st.DesignRevisionCount,
			ValidationFeedback:    validationFeedback,
		})
		if err != nil {
			return "", err
		}

		startSummary := fmt.Sprintf("starting design-review (v%d)", st.Version)
		if valRetry > 0 {
			startSummary = fmt.Sprintf("retrying design-review after format validation failure (v%d)", st.Version)
		}
		attemptID, err = e.beginTrackedAttempt(taskDir, st, attemptPrep{
			stage:              state.StageDesignReview,
			consumeAgentBudget: true,
			emitStageStarted:   true,
			startSummary:       startSummary,
			cfg:                &cfg,
		})
		if err != nil {
			return "", err
		}

		attemptDir := filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "attempts", attemptID)
		if err := os.MkdirAll(attemptDir, 0o755); err != nil {
			clearActiveProcess(st)
			_ = e.saveStateOnly(taskDir, st)
			return "", err
		}
		backupDesignPath := filepath.Join(attemptDir, "design.before.md")
		if err := os.WriteFile(backupDesignPath, designBytes, 0o644); err != nil {
			clearActiveProcess(st)
			_ = e.saveStateOnly(taskDir, st)
			return "", err
		}

		reportAbsPath := filepath.Join(attemptDir, "design-review.json")
		reportRelPath, _ = filepath.Rel(taskDir, reportAbsPath)

		sctx, cancel := context.WithTimeout(ctx, cfg.StageTimeout(state.StageDesignReview))
		startedAt := e.opts.Now()
		onEvent, closeStream := e.makeAttemptEventSink(state.StageDesignReview, attemptDir, attemptID)
		res, runErr := e.designRevProv.Run(sctx, provider.RunRequest{
			Role:             provider.RoleReview,
			WorkDir:          repoDir,
			AttemptDir:       attemptDir,
			OutputPath:       reportAbsPath,
			AttemptID:        attemptID,
			Prompt:           renderedPrompt,
			OutputSchemaJSON: schemaJSON,
			RequestedModel:   agentCfg.Model,
			Budget:           stageAttemptBudget(agentCfg),
			IdleTimeout:      cfg.StageIdleTimeout(),
			OnStart:          e.makeOnStart(taskDir, st),
			OnEvent:          onEvent,
		})
		cancel()
		closeStream()
		if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
			return "", finishErr
		}

		// Bidirectional anti-tamper check: check BOTH design.md hash AND repo snapshot (AC-05).
		afterHash, hashErr := state.SHA256File(designAbsPath)
		afterRepoSnap, snapErr := gitops.WorkspaceSnapshot(repoDir, cfg.IgnoreBuildGlobs)
		designTampered := hashErr != nil || afterHash != beforeHash
		repoTampered := snapErr != nil || afterRepoSnap != beforeRepoSnap

		rec = buildStageRecord(st, attemptID, state.StageDesignReview, startedAt, e.opts.Now(), e.designRevProv.Name(), res)

		if designTampered || repoTampered {
			if designTampered {
				_ = os.WriteFile(designAbsPath, designBytes, 0o644)
			}
			if repoTampered {
				e.isolateAndRestoreRepo(repoDir, st, attemptDir, "tamper.diff")
			}
			rec.Result = state.StageResultBlocked
			rec.Summary = fmt.Sprintf("design reviewer tamper detected (design_tampered=%t, repo_tampered=%t); clean state restored", designTampered, repoTampered)
			rec.ReasonCode = state.ReasonReviewWorkspaceChanged
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "tamper_detected", rec.ReasonCode, state.StageDesignReview, rec.Summary)
			return "", newBlockedErr(CodeTamperDetected, rec.Summary, nil)
		}

		if runErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				rec.Result = state.StageResultBlocked
				rec.Summary = "design-review stage cancelled by user"
				rec.ReasonCode = state.ReasonTaskCancelled
				st.StageHistory = append(st.StageHistory, rec)
				st.TaskStatus = state.TaskWaitingUser
				_ = e.commitState(taskDir, st, "task_cancelled", rec.ReasonCode, state.StageDesignReview, rec.Summary)
				return "", newBlockedErr(CodeStageBlocked, rec.Summary, ctx.Err())
			}
			rec.Result = state.StageResultFailed
			rec.Summary = runErr.Error()
			rec.ReasonCode = state.ReasonStageExecutionFailed
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "stage_failed", rec.ReasonCode, state.StageDesignReview, runErr.Error())
			return "", newBlockedErr(CodeStageBlocked, "design-review execution failed", runErr)
		}

		if idErr := provider.VerifyRuntimeIdentity(res.Identity, st.Models.ForStage(state.StageDesignReview).ActualModel, st.Models.ForStage(state.StageDesign).ActualModel); idErr != nil {
			rec.Result = state.StageResultBlocked
			rec.Summary = idErr.Error()
			rec.ReasonCode = state.ReasonModelIdentityViolation
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "model_identity_violation", rec.ReasonCode, state.StageDesignReview, idErr.Error())
			return "", identityBlockedErr(idErr)
		}

		// Ensure report JSON is persisted in attempt dir before validation.
		cleanedJSON = validator.ExtractJSONText(res.OutputText)
		if err := os.WriteFile(reportAbsPath, []byte(cleanedJSON+"\n"), 0o644); err != nil {
			return "", fmt.Errorf("write design-review.json: %w", err)
		}

		var issues []string
		var valErr error
		report, issues, valErr = validator.ValidateReviewReport(reportAbsPath, beforeHash, validator.ModeDesign, "")
		if valErr != nil || len(issues) > 0 {
			msg := formatValidationErr("design-review.json", valErr, issues)
			rec.Result = state.StageResultFailed
			rec.ReportPath = reportRelPath
			rec.Summary = msg
			rec.ReasonCode = state.ReasonReviewValidationFailed
			st.StageHistory = append(st.StageHistory, rec)
			if valRetry < maxReviewValidationRetries && checkTaskBudget(cfg, st) == "" && ctx.Err() == nil {
				validationFeedback = msg
				continue
			}
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "validation_failed", rec.ReasonCode, state.StageDesignReview, msg)
			return "", newBlockedErr(CodeValidationFailed, msg, valErr)
		}
		if err := validator.CheckReviewerModel(report, st.Models.ForStage(state.StageDesignReview).ActualModel); err != nil {
			rec.Result = state.StageResultFailed
			rec.ReportPath = reportRelPath
			rec.Summary = err.Error()
			rec.ReasonCode = state.ReasonReviewerModelMismatch
			st.StageHistory = append(st.StageHistory, rec)
			if valRetry < maxReviewValidationRetries && checkTaskBudget(cfg, st) == "" && ctx.Err() == nil {
				validationFeedback = err.Error()
				continue
			}
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "validation_failed", rec.ReasonCode, state.StageDesignReview, err.Error())
			return "", newBlockedErr(CodeValidationFailed, err.Error(), err)
		}
		break
	}

	// Also write convenience copy at v<N>/design-review.json; state binds unique attempt path.
	_ = os.WriteFile(filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "design-review.json"), []byte(cleanedJSON+"\n"), 0o644)

	blockingIDs := report.BlockingFindingIDs()
	st.Evidence.DesignReview = &state.ReviewEvidence{
		AttemptID:          attemptID,
		Version:            st.Version,
		ReportPath:         reportRelPath,
		TargetHash:         beforeHash,
		ReviewerModel:      report.ReviewerModel,
		Valid:              true,
		BlockingFindingIDs: blockingIDs,
	}

	openIDs := remainingOpenBlocking(st, state.StageDesignReview, st.Evidence.DesignReview)
	rec.ReportPath = reportRelPath
	if len(openIDs) == 0 {
		rec.Result = state.StageResultPassed
		rec.Summary = "design review passed with 0 open blocking findings"
		rec.ReasonCode = state.ReasonReviewPassed
		st.StageHistory = append(st.StageHistory, rec)
		st.CompletedStages[state.StageDesignReview] = true
		if err := e.commitState(taskDir, st, "stage_completed", rec.ReasonCode, state.StageDesignReview, rec.Summary); err != nil {
			return "", err
		}
		// Per Q-002: default proceeds automatically to dev; pause only when --pause-after-design is set.
		if st.PauseAfterDesign {
			st.TaskStatus = state.TaskWaitingUser
			if err := e.commitState(taskDir, st, "awaiting_design_confirmation", state.ReasonDesignConfirmationRequired, state.StageDesignReview, "design review passed; paused per --pause-after-design"); err != nil {
				return "", err
			}
			return "", nil
		}
		return state.StageDev, nil
	}

	rec.Result = state.StageResultNeedsFix
	rec.Summary = fmt.Sprintf("design review found %d open blocking finding(s): %s", len(openIDs), strings.Join(openIDs, ", "))
	rec.ReasonCode = state.ReasonReviewNeedsFix
	st.StageHistory = append(st.StageHistory, rec)
	if err := e.commitState(taskDir, st, "stage_needs_fix", rec.ReasonCode, state.StageDesignReview, rec.Summary); err != nil {
		return "", err
	}

	return e.handleDesignReviewBlocking(ctx, taskDir, st, cfg, openIDs)
}

func (e *Engine) handleDesignReviewBlocking(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	openIDs []string,
) (string, error) {
	if st.PendingDesignRevision == 0 && st.DesignRevisionCount >= st.MaxRevisions {
		st.TaskStatus = state.TaskWaitingUser
		msg := fmt.Sprintf("design review has %d open blocking finding(s) (%s) and reached max_revisions=%d",
			len(openIDs), strings.Join(openIDs, ", "), st.MaxRevisions)
		_ = e.commitState(taskDir, st, "stage_blocked", state.ReasonReviewRevisionLimitReached, state.StageDesignReview, msg)
		return "", newBlockedErr(CodeRevisionExhausted, msg, nil)
	}
	if msg := checkTaskBudget(cfg, st); msg != "" {
		st.TaskStatus = state.TaskWaitingUser
		fullMsg := msg + " before design revision"
		_ = e.commitState(taskDir, st, "budget_exhausted", state.ReasonBudgetExhausted, state.StageDesignReview, fullMsg)
		return "", newBlockedErr(CodeBudgetExhausted, fullMsg, nil)
	}
	return e.runDesignStage(ctx, taskDir, st, cfg, true)
}

func (e *Engine) runDevOrFixStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	allocateRevision bool,
) (string, error) {
	agentCfg := cfg.StageProvider(state.StageDev)
	repoDir := filepath.Join(taskDir, "repo")
	prevSHA := st.CheckpointSHA
	if prevSHA == "" {
		prevSHA = st.BaseSHA
	}

	// Capture open findings BEFORE beginTrackedAttempt clears st.Evidence.CodeReview on new revision allocation.
	revRound := st.PendingCodeRevision
	if allocateRevision && revRound == 0 {
		revRound = st.CodeRevisionCount + 1
	}
	var openFindingsJSON string
	if revRound > 0 {
		if st.Evidence.CodeReview != nil && st.Evidence.CodeReview.ReportPath != "" {
			openFindingsJSON = extractOpenFindingsJSON(filepath.Join(taskDir, st.Evidence.CodeReview.ReportPath), st, state.StageReview, st.Evidence.CodeReview)
		} else {
			_, openFindingsJSON, _ = loadPriorReviewContext(taskDir, st, state.StageReview)
		}
	}

	needsPreContext := !st.EnableDesignStage && revRound == 0 && st.Evidence.PreContextRenderedPath == ""
	if needsPreContext {
		if _, err := e.runStageHooks(ctx, taskDir, st, cfg, state.StageDev); err != nil {
			return "", err
		}
	}
	externalContext := loadPreContextPrompt(taskDir, *st)
	devStartSummary := fmt.Sprintf("starting dev (v%d)", st.Version)
	if revRound > 0 {
		devStartSummary = fmt.Sprintf("starting code revision %d/%d", revRound, st.MaxRevisions)
	}
	attemptID, err := e.beginTrackedAttempt(taskDir, st, attemptPrep{
		stage:              state.StageDev,
		consumeAgentBudget: true,
		allocateCodeRev:    allocateRevision,
		emitStageStarted:   true,
		startSummary:       devStartSummary,
		cfg:                &cfg,
	})
	if err != nil {
		return "", err
	}

	taskSpec, decisionMD, err := readTaskSpecAndDecision(taskDir)
	if err != nil {
		clearActiveProcess(st)
		_ = e.saveStateOnly(taskDir, st)
		return "", err
	}
	var guidanceMD string
	if gData, gerr := os.ReadFile(filepath.Join(taskDir, "guidance.md")); gerr == nil {
		guidanceMD = string(gData)
	}
	var designMD, designAdvisoryJSON string
	if st.EnableDesignStage && st.ActiveDesignPath != "" {
		if data, rerr := os.ReadFile(filepath.Join(taskDir, st.ActiveDesignPath)); rerr == nil {
			designMD = string(data)
		}
		if revRound == 0 && st.Evidence.DesignReview != nil && st.Evidence.DesignReview.ReportPath != "" {
			designAdvisoryJSON = extractMediumFindingsJSON(filepath.Join(taskDir, st.Evidence.DesignReview.ReportPath))
		}
	}

	handoffRelPath := fmt.Sprintf("v%d/handoff.md", st.Version)
	attemptDir := filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "attempts", attemptID)
	attemptHandoffPath := filepath.Join(attemptDir, "handoff.md")

	var renderedPrompt string
	if revRound > 0 {
		if openFindingsJSON == "" {
			openFindingsJSON = "[]"
		}
		renderedPrompt, err = prompt.RenderFix(prompt.FixInput{
			TaskID:           st.TaskID,
			TaskSpec:         taskSpec,
			DecisionMD:       decisionMD,
			GuidanceMD:       guidanceMD,
			DesignMD:         designMD,
			ExternalContext:  externalContext,
			CheckpointSHA:    prevSHA,
			OpenFindingsJSON: openFindingsJSON,
			HandoffPath:      handoffRelPath,
			RevisionRound:    revRound,
		})
	} else {
		renderedPrompt, err = prompt.RenderDev(prompt.DevInput{
			TaskID:             st.TaskID,
			TaskSpec:           taskSpec,
			DecisionMD:         decisionMD,
			GuidanceMD:         guidanceMD,
			DesignMD:           designMD,
			DesignAdvisoryJSON: designAdvisoryJSON,
			ExternalContext:    externalContext,
			BaseSHA:            st.BaseSHA,
			HandoffPath:        handoffRelPath,
		})
	}
	if err != nil {
		clearActiveProcess(st)
		_ = e.saveStateOnly(taskDir, st)
		return "", err
	}

	sctx, cancel := context.WithTimeout(ctx, cfg.StageTimeout(state.StageDev))
	defer cancel()

	startedAt := e.opts.Now()
	onEvent, closeStream := e.makeAttemptEventSink(state.StageDev, attemptDir, attemptID)
	res, runErr := e.devProv.Run(sctx, provider.RunRequest{
		Role:           provider.RoleDev,
		WorkDir:        repoDir,
		AttemptDir:     attemptDir,
		OutputPath:     attemptHandoffPath,
		AttemptID:      attemptID,
		Prompt:         renderedPrompt,
		RequestedModel: agentCfg.Model,
		Budget:         stageAttemptBudget(agentCfg),
		IdleTimeout:    cfg.StageIdleTimeout(),
		OnStart:        e.makeOnStart(taskDir, st),
		OnEvent:        onEvent,
	})
	closeStream()
	if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
		return "", finishErr
	}

	rec := buildStageRecord(st, attemptID, state.StageDev, startedAt, e.opts.Now(), e.devProv.Name(), res)
	if runErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			rec.Result = state.StageResultBlocked
			rec.Summary = "dev stage cancelled by user"
			rec.ReasonCode = state.ReasonTaskCancelled
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "task_cancelled", rec.ReasonCode, state.StageDev, rec.Summary)
			return "", newBlockedErr(CodeStageBlocked, rec.Summary, ctx.Err())
		}
		rec.Result = state.StageResultFailed
		rec.Summary = runErr.Error()
		rec.ReasonCode = state.ReasonStageExecutionFailed
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "stage_failed", rec.ReasonCode, state.StageDev, runErr.Error())
		return "", newBlockedErr(CodeStageBlocked, "dev/fix execution failed", runErr)
	}

	// Verify runtime model identity BEFORE accepting workspace mutations (AC-02).
	if idErr := provider.VerifyRuntimeIdentity(res.Identity, st.Models.Dev.ActualModel, st.Models.Review.ActualModel); idErr != nil {
		// Isolate any mutations made by a drifted/unknown writable invocation and restore previous candidate.
		e.isolateAndRestoreRepo(repoDir, st, attemptDir, "drifted.diff")
		rec.Result = state.StageResultBlocked
		rec.Summary = idErr.Error()
		rec.ReasonCode = state.ReasonModelIdentityViolation
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "model_identity_violation", rec.ReasonCode, state.StageDev, idErr.Error())
		return "", identityBlockedErr(idErr)
	}

	handoffAbsPath := filepath.Join(taskDir, handoffRelPath)
	if err := os.MkdirAll(filepath.Dir(handoffAbsPath), 0o755); err != nil {
		return "", err
	}
	handoffText := res.OutputText
	if strings.TrimSpace(handoffText) == "" {
		handoffText = fmt.Sprintf("# Handoff (v%d)\n\n（Dev 未输出 handoff 正文）\n", st.Version)
	}
	if err := os.WriteFile(handoffAbsPath, []byte(handoffText), 0o644); err != nil {
		return "", fmt.Errorf("write %s: %w", handoffRelPath, err)
	}

	chkSHA, chkTree, err := gitops.CreateCheckpointCommit(repoDir, st.Version)
	if err != nil {
		rec.Result = state.StageResultFailed
		rec.Summary = err.Error()
		rec.ReasonCode = state.ReasonCheckpointFailed
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "checkpoint_failed", rec.ReasonCode, state.StageDev, err.Error())
		return "", err
	}
	if chkSHA == prevSHA {
		rec.Result = state.StageResultBlocked
		rec.Summary = "dev/fix produced no repository changes relative to previous snapshot"
		rec.ReasonCode = state.ReasonDevNoChanges
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "stage_blocked", rec.ReasonCode, state.StageDev, rec.Summary)
		return "", newBlockedErr(CodeStageBlocked, rec.Summary, nil)
	}

	rec.Result = state.StageResultPassed
	rec.ReportPath = handoffRelPath
	rec.Summary = fmt.Sprintf("checkpoint v%d created (%s)", st.Version, shortHash(chkSHA))
	rec.ReasonCode = state.ReasonCheckpointCreated
	st.StageHistory = append(st.StageHistory, rec)
	st.CheckpointSHA = chkSHA
	st.CheckpointTree = chkTree
	st.CandidateAvailable = true
	st.PendingCodeRevision = 0
	st.CompletedStages[state.StageDev] = true
	st.InvalidateFromStage(state.StageReview)

	if err := e.commitState(taskDir, st, "stage_completed", rec.ReasonCode, state.StageDev, rec.Summary); err != nil {
		return "", err
	}
	return state.StageReview, nil
}

func (e *Engine) runCodeReviewStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
) (string, error) {
	agentCfg := cfg.StageProvider(state.StageReview)
	if st.CheckpointSHA == "" {
		return state.StageDev, nil
	}

	// Reuse existing valid CodeReview bound to current checkpoint (e.g., after `fuga ignore` + `resume`).
	if st.Evidence.CodeReview != nil && st.Evidence.CodeReview.Valid && st.Evidence.CodeReview.TargetHash == st.CheckpointSHA {
		openIDs := remainingOpenBlocking(st, state.StageReview, st.Evidence.CodeReview)
		if len(openIDs) == 0 {
			st.CompletedStages[state.StageReview] = true
			if err := e.commitState(taskDir, st, "stage_completed", state.ReasonReviewPassed, state.StageReview, "code review cleared via existing valid report"); err != nil {
				return "", err
			}
			return state.StageTest, nil
		}
		return e.handleCodeReviewBlocking(ctx, taskDir, st, cfg, openIDs)
	}

	repoDir := filepath.Join(taskDir, "repo")
	cleanBefore, diffBefore, err := gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)
	if err != nil {
		return "", fmt.Errorf("pre-review consistency check: %w", err)
	}
	if !cleanBefore {
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "workspace_dirty", state.ReasonWorkspaceCheckpointMismatch, state.StageReview, "workspace inconsistent with checkpoint prior to review")
		return "", newBlockedErr(CodeTamperDetected, "workspace inconsistent with checkpoint before review:\n"+diffBefore, nil)
	}

	externalEvidence, err := e.runStageHooks(ctx, taskDir, st, cfg, state.StageReview)
	if err != nil {
		return "", err
	}
	diffText, err := gitops.DiffRange(repoDir, st.BaseSHA, st.CheckpointSHA)
	if err != nil {
		return "", err
	}
	diffTruncated := false
	if len(diffText) > maxPromptDiffBytes {
		diffText = diffText[:maxPromptDiffBytes] + "\n... [diff truncated; inspect repo/ directly]\n"
		diffTruncated = true
	}

	taskSpec, decisionMD, err := readTaskSpecAndDecision(taskDir)
	if err != nil {
		return "", err
	}
	var designMD, handoffMD string
	if st.EnableDesignStage && st.ActiveDesignPath != "" {
		if data, rerr := os.ReadFile(filepath.Join(taskDir, st.ActiveDesignPath)); rerr == nil {
			designMD = string(data)
		}
	}
	if data, rerr := os.ReadFile(filepath.Join(taskDir, fmt.Sprintf("v%d/handoff.md", st.Version))); rerr == nil {
		handoffMD = string(data)
	}

	priorOpen, priorOpenJSON, _ := loadPriorReviewContext(taskDir, st, state.StageReview)

	schemaJSON := validator.CodeReviewSchemaJSON(st.Models.Review.ActualModel, st.CheckpointSHA)

	var (
		attemptID          string
		reportRelPath      string
		cleanedJSON        string
		report             validator.ReviewReport
		rec                state.StageRecord
		validationFeedback string
	)
	for valRetry := 0; ; valRetry++ {
		renderedPrompt, err := prompt.RenderCodeReview(prompt.CodeReviewInput{
			TaskID:                st.TaskID,
			TaskSpec:              taskSpec,
			DecisionMD:            decisionMD,
			DesignMD:              designMD,
			HandoffMD:             handoffMD,
			CheckpointSHA:         st.CheckpointSHA,
			DiffText:              diffText,
			DiffTruncated:         diffTruncated,
			ExternalEvidence:      externalEvidence,
			ExpectedReviewerModel: st.Models.Review.ActualModel,
			PriorOpenFindingIDs:   priorOpen,
			PriorOpenFindingsJSON: priorOpenJSON,
			RevisionRound:         st.CodeRevisionCount,
			ValidationFeedback:    validationFeedback,
		})
		if err != nil {
			return "", err
		}

		startSummary := fmt.Sprintf("starting code review (v%d)", st.Version)
		if valRetry > 0 {
			startSummary = fmt.Sprintf("retrying code review after format validation failure (v%d)", st.Version)
		}
		attemptID, err = e.beginTrackedAttempt(taskDir, st, attemptPrep{
			stage:              state.StageReview,
			consumeAgentBudget: true,
			emitStageStarted:   true,
			startSummary:       startSummary,
			cfg:                &cfg,
		})
		if err != nil {
			return "", err
		}

		attemptDir := filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "attempts", attemptID)
		reportAbsPath := filepath.Join(attemptDir, "findings.json")
		reportRelPath, _ = filepath.Rel(taskDir, reportAbsPath)

		sctx, cancel := context.WithTimeout(ctx, cfg.StageTimeout(state.StageReview))
		startedAt := e.opts.Now()
		onEvent, closeStream := e.makeAttemptEventSink(state.StageReview, attemptDir, attemptID)
		res, runErr := e.revProv.Run(sctx, provider.RunRequest{
			Role:             provider.RoleReview,
			WorkDir:          repoDir,
			AttemptDir:       attemptDir,
			OutputPath:       reportAbsPath,
			AttemptID:        attemptID,
			Prompt:           renderedPrompt,
			OutputSchemaJSON: schemaJSON,
			RequestedModel:   agentCfg.Model,
			Budget:           stageAttemptBudget(agentCfg),
			IdleTimeout:      cfg.StageIdleTimeout(),
			OnStart:          e.makeOnStart(taskDir, st),
			OnEvent:          onEvent,
		})
		cancel()
		closeStream()
		if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
			return "", finishErr
		}

		rec = buildStageRecord(st, attemptID, state.StageReview, startedAt, e.opts.Now(), e.revProv.Name(), res)

		// Post-review anti-tamper consistency check (AC-05).
		cleanAfter, tamperDiff, consErr := gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)
		if consErr != nil || !cleanAfter {
			_ = os.MkdirAll(attemptDir, 0o755)
			_ = os.WriteFile(filepath.Join(attemptDir, "tamper.diff"), []byte(tamperDiff), 0o644)
			_ = os.WriteFile(filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "tamper.diff"), []byte(tamperDiff), 0o644)
			_ = gitops.RestoreCheckpointClean(repoDir, st.CheckpointSHA)

			rec.Result = state.StageResultBlocked
			rec.Summary = "code reviewer modified workspace; saved tamper.diff and restored clean checkpoint"
			rec.ReasonCode = state.ReasonReviewWorkspaceChanged
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "tamper_detected", rec.ReasonCode, state.StageReview, rec.Summary)
			return "", newBlockedErr(CodeTamperDetected, rec.Summary, consErr)
		}

		if runErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				rec.Result = state.StageResultBlocked
				rec.Summary = "code review stage cancelled by user"
				rec.ReasonCode = state.ReasonTaskCancelled
				st.StageHistory = append(st.StageHistory, rec)
				st.TaskStatus = state.TaskWaitingUser
				_ = e.commitState(taskDir, st, "task_cancelled", rec.ReasonCode, state.StageReview, rec.Summary)
				return "", newBlockedErr(CodeStageBlocked, rec.Summary, ctx.Err())
			}
			rec.Result = state.StageResultFailed
			rec.Summary = runErr.Error()
			rec.ReasonCode = state.ReasonStageExecutionFailed
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "stage_failed", rec.ReasonCode, state.StageReview, runErr.Error())
			return "", newBlockedErr(CodeStageBlocked, "code review execution failed", runErr)
		}

		if idErr := provider.VerifyRuntimeIdentity(res.Identity, st.Models.Review.ActualModel, st.Models.Dev.ActualModel); idErr != nil {
			rec.Result = state.StageResultBlocked
			rec.Summary = idErr.Error()
			rec.ReasonCode = state.ReasonModelIdentityViolation
			st.StageHistory = append(st.StageHistory, rec)
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "model_identity_violation", rec.ReasonCode, state.StageReview, idErr.Error())
			return "", identityBlockedErr(idErr)
		}

		cleanedJSON = validator.ExtractJSONText(res.OutputText)
		if err := os.MkdirAll(attemptDir, 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(reportAbsPath, []byte(cleanedJSON+"\n"), 0o644); err != nil {
			return "", fmt.Errorf("write findings.json: %w", err)
		}

		var issues []string
		var valErr error
		report, issues, valErr = validator.ValidateReviewReport(reportAbsPath, st.CheckpointSHA, validator.ModeCode, repoDir)
		if valErr != nil || len(issues) > 0 {
			msg := formatValidationErr("findings.json", valErr, issues)
			rec.Result = state.StageResultFailed
			rec.ReportPath = reportRelPath
			rec.Summary = msg
			rec.ReasonCode = state.ReasonReviewValidationFailed
			st.StageHistory = append(st.StageHistory, rec)
			if valRetry < maxReviewValidationRetries && checkTaskBudget(cfg, st) == "" && ctx.Err() == nil {
				validationFeedback = msg
				continue
			}
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "validation_failed", rec.ReasonCode, state.StageReview, msg)
			return "", newBlockedErr(CodeValidationFailed, msg, valErr)
		}
		if err := validator.CheckReviewerModel(report, st.Models.Review.ActualModel); err != nil {
			rec.Result = state.StageResultFailed
			rec.ReportPath = reportRelPath
			rec.Summary = err.Error()
			rec.ReasonCode = state.ReasonReviewerModelMismatch
			st.StageHistory = append(st.StageHistory, rec)
			if valRetry < maxReviewValidationRetries && checkTaskBudget(cfg, st) == "" && ctx.Err() == nil {
				validationFeedback = err.Error()
				continue
			}
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "validation_failed", rec.ReasonCode, state.StageReview, err.Error())
			return "", newBlockedErr(CodeValidationFailed, err.Error(), err)
		}
		break
	}

	// Copy to v<N>/findings.json for human readability while binding state to unique attempt path.
	_ = os.WriteFile(filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "findings.json"), []byte(cleanedJSON+"\n"), 0o644)

	blockingIDs := report.BlockingFindingIDs()
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID:          attemptID,
		Version:            st.Version,
		ReportPath:         reportRelPath,
		TargetHash:         st.CheckpointSHA,
		ReviewerModel:      report.ReviewerModel,
		Valid:              true,
		BlockingFindingIDs: blockingIDs,
	}

	openIDs := remainingOpenBlocking(st, state.StageReview, st.Evidence.CodeReview)
	rec.ReportPath = reportRelPath
	if len(openIDs) == 0 {
		rec.Result = state.StageResultPassed
		rec.Summary = "code review passed with 0 open blocking findings"
		rec.ReasonCode = state.ReasonReviewPassed
		st.StageHistory = append(st.StageHistory, rec)
		st.CompletedStages[state.StageReview] = true
		if err := e.commitState(taskDir, st, "stage_completed", rec.ReasonCode, state.StageReview, rec.Summary); err != nil {
			return "", err
		}
		return state.StageTest, nil
	}

	rec.Result = state.StageResultNeedsFix
	rec.Summary = fmt.Sprintf("code review found %d open blocking finding(s): %s", len(openIDs), strings.Join(openIDs, ", "))
	rec.ReasonCode = state.ReasonReviewNeedsFix
	st.StageHistory = append(st.StageHistory, rec)
	if err := e.commitState(taskDir, st, "stage_needs_fix", rec.ReasonCode, state.StageReview, rec.Summary); err != nil {
		return "", err
	}

	return e.handleCodeReviewBlocking(ctx, taskDir, st, cfg, openIDs)
}

func (e *Engine) handleCodeReviewBlocking(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	openIDs []string,
) (string, error) {
	if st.PendingCodeRevision == 0 && st.CodeRevisionCount >= st.MaxRevisions {
		st.TaskStatus = state.TaskWaitingUser
		msg := fmt.Sprintf("code review has %d open blocking finding(s) (%s) and reached max_revisions=%d",
			len(openIDs), strings.Join(openIDs, ", "), st.MaxRevisions)
		_ = e.commitState(taskDir, st, "stage_blocked", state.ReasonReviewRevisionLimitReached, state.StageReview, msg)
		return "", newBlockedErr(CodeRevisionExhausted, msg, nil)
	}
	if msg := checkTaskBudget(cfg, st); msg != "" {
		st.TaskStatus = state.TaskWaitingUser
		fullMsg := msg + " before code revision"
		_ = e.commitState(taskDir, st, "budget_exhausted", state.ReasonBudgetExhausted, state.StageReview, fullMsg)
		return "", newBlockedErr(CodeBudgetExhausted, fullMsg, nil)
	}
	return e.runDevOrFixStage(ctx, taskDir, st, cfg, true)
}

func (e *Engine) runTestStage(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
) (string, error) {
	if st.CheckpointSHA == "" {
		return state.StageDev, nil
	}

	testCmd, err := state.ExtractTestCmd(filepath.Join(taskDir, "task.md"))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(testCmd) == "" {
		testCmd = strings.TrimSpace(cfg.DefaultTestCmd)
	}
	if strings.TrimSpace(testCmd) == "" {
		st.TaskStatus = state.TaskWaitingUser
		msg := "verification command is empty; set ## Verification Command in task.md or default_test_cmd in config"
		_ = e.commitState(taskDir, st, "stage_blocked", state.ReasonVerificationCommandMissing, state.StageTest, msg)
		return "", newBlockedErr(CodeTestsFailed, msg, nil)
	}

	repoDir := filepath.Join(taskDir, "repo")
	cleanBefore, diffBefore, err := gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)
	if err != nil {
		return "", fmt.Errorf("pre-test consistency check: %w", err)
	}
	if !cleanBefore {
		st.TaskStatus = state.TaskWaitingUser
		msg := "workspace inconsistent with checkpoint prior to verification:\n" + diffBefore
		_ = e.commitState(taskDir, st, "workspace_dirty", state.ReasonWorkspaceCheckpointMismatch, state.StageTest, "workspace dirty before verification")
		return "", newBlockedErr(CodeTamperDetected, msg, nil)
	}

	// Local verification command does NOT consume agent call budget, but DOES follow process-group tracking.
	attemptID, err := e.beginTrackedAttempt(taskDir, st, attemptPrep{
		stage:              state.StageTest,
		consumeAgentBudget: false,
		emitStageStarted:   true,
		startSummary:       fmt.Sprintf("starting verification command (v%d)", st.Version),
	})
	if err != nil {
		return "", err
	}

	attemptDir := filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "attempts", attemptID)
	stdoutPath := filepath.Join(attemptDir, "test-stdout.log")
	stderrPath := filepath.Join(attemptDir, "test-stderr.log")

	sctx, cancel := context.WithTimeout(ctx, cfg.StageTimeout(state.StageTest))
	defer cancel()

	startedAt := e.opts.Now()
	procRes, runErr := e.opts.RunProcess(sctx, provider.ProcessSpec{
		Name:       "/bin/sh",
		Args:       []string{"-c", testCmd},
		Dir:        repoDir,
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, e.makeOnStart(taskDir, st))
	if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
		return "", finishErr
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		rec := state.StageRecord{
			TransitionSeq: st.TransitionSeq + 1,
			AttemptID:     attemptID,
			Version:       st.Version,
			Stage:         state.StageTest,
			Result:        state.StageResultBlocked,
			StartedAt:     startedAt.Format(time.RFC3339),
			FinishedAt:    e.opts.Now().Format(time.RFC3339),
			DurationMS:    procRes.DurationMS,
			ReasonCode:    state.ReasonTaskCancelled,
			Summary:       "verification stage cancelled by user",
			TokensUsed:    nil,
			CostUSD:       nil,
		}
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "task_cancelled", rec.ReasonCode, state.StageTest, rec.Summary)
		return "", newBlockedErr(CodeStageBlocked, rec.Summary, ctx.Err())
	}

	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	combinedOutput := string(stdoutBytes)
	if len(stderrBytes) > 0 {
		if len(combinedOutput) > 0 && !strings.HasSuffix(combinedOutput, "\n") {
			combinedOutput += "\n"
		}
		combinedOutput += string(stderrBytes)
	}

	// Post-test workspace consistency check (tracked files / index have ZERO exemption even under dist/*).
	cleanAfter, tamperDiff, consErr := gitops.CheckWorkspaceConsistency(repoDir, st.CheckpointSHA, cfg.IgnoreBuildGlobs)
	consistent := consErr == nil && cleanAfter

	parseRes, parseErr := ParseTestEvidence(combinedOutput, cfg.TestEvidenceRegex)
	if parseErr != nil {
		parseRes = TestParseResult{
			ExecutedConfirmed: false,
			RuleUsed:          "regex:invalid",
			Detail:            parseErr.Error(),
		}
	}

	checksLogAbs := filepath.Join(attemptDir, "checks.log")
	checksLogRel, _ := filepath.Rel(taskDir, checksLogAbs)
	var logBuf strings.Builder
	fmt.Fprintf(&logBuf, "checkpoint_sha: %s\ncommand: %s\nexit_code: %d\nconsistent: %t\nexecuted_confirmed: %t\nrule_used: %s\ndetail: %s\n",
		st.CheckpointSHA, testCmd, procRes.ExitCode, consistent, parseRes.ExecutedConfirmed, parseRes.RuleUsed, parseRes.Detail)
	logBuf.WriteString("--- OUTPUT ---\n")
	logBuf.WriteString(combinedOutput)
	if !consistent {
		logBuf.WriteString("\n--- CONSISTENCY VIOLATION ---\n")
		logBuf.WriteString(tamperDiff)
		// Preserve workspace diff for inspection without resetting (TECH_DESIGN §4.3).
		_ = os.WriteFile(filepath.Join(attemptDir, "test-tamper.diff"), []byte(tamperDiff), 0o644)
		_ = os.WriteFile(filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "test-tamper.diff"), []byte(tamperDiff), 0o644)
	}
	_ = os.WriteFile(checksLogAbs, []byte(logBuf.String()), 0o644)
	_ = os.WriteFile(filepath.Join(taskDir, fmt.Sprintf("v%d", st.Version), "checks.log"), []byte(logBuf.String()), 0o644)

	testPassed := runErr == nil && procRes.ExitCode == 0 && consistent
	st.Hashes.TestCmd = state.SHA256String(testCmd)
	st.Hashes.TestRule = state.SHA256String(cfg.TestEvidenceRegex)
	st.Evidence.Test = &state.TestEvidence{
		AttemptID:         attemptID,
		Version:           st.Version,
		CheckpointSHA:     st.CheckpointSHA,
		TestCmdHash:       st.Hashes.TestCmd,
		TestRuleHash:      st.Hashes.TestRule,
		LogPath:           checksLogRel,
		RuleUsed:          parseRes.RuleUsed,
		ExitCode:          procRes.ExitCode,
		Consistent:        consistent,
		Passed:            testPassed,
		ExecutedConfirmed: parseRes.ExecutedConfirmed,
		ExecutedCount:     parseRes.ExecutedCount,
	}

	rec := state.StageRecord{
		TransitionSeq: st.TransitionSeq + 1,
		AttemptID:     attemptID,
		Version:       st.Version,
		Stage:         state.StageTest,
		StartedAt:     startedAt.Format(time.RFC3339),
		FinishedAt:    e.opts.Now().Format(time.RFC3339),
		DurationMS:    procRes.DurationMS,
		ReportPath:    checksLogRel,
		TokensUsed:    nil,
		CostUSD:       nil,
	}

	if !consistent {
		rec.Result = state.StageResultBlocked
		rec.Summary = "verification command modified tracked files, index, or non-whitelisted untracked files; preserved diff for inspection"
		rec.ReasonCode = state.ReasonVerificationWorkspaceChanged
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "verification_tamper", rec.ReasonCode, state.StageTest, rec.Summary)
		return "", newBlockedErr(CodeTamperDetected, rec.Summary, consErr)
	}

	if !st.Evidence.Test.IsPassed() || !st.Evidence.Test.IsExecutedConfirmed() {
		rec.Result = state.StageResultFailed
		if !st.Evidence.Test.IsPassed() {
			rec.ReasonCode = state.ReasonVerificationExecutionFailed
			rec.Summary = fmt.Sprintf("verification failed (exit_code=%d)", procRes.ExitCode)
		} else {
			rec.ReasonCode = state.ReasonVerificationExecutionUnconfirmed
			rec.Summary = fmt.Sprintf("verification exited 0 but failed non-zero execution confirmation (%s)", parseRes.Detail)
		}
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "verification_failed", rec.ReasonCode, state.StageTest, rec.Summary)
		return "", newBlockedErr(CodeTestsFailed, rec.Summary, runErr)
	}

	rec.Result = state.StageResultPassed
	rec.Summary = fmt.Sprintf("verification passed (%s)", parseRes.Detail)
	rec.ReasonCode = state.ReasonVerificationPassed
	st.StageHistory = append(st.StageHistory, rec)
	st.CompletedStages[state.StageTest] = true
	if err := e.commitState(taskDir, st, "stage_completed", rec.ReasonCode, state.StageTest, rec.Summary); err != nil {
		return "", err
	}
	return "", nil
}

func (e *Engine) ensurePatchAndFinalize(taskDir string, st *state.TaskState) (state.TaskState, error) {
	patch := st.Evidence.Patch
	cacheValid := st.QualityEvidence().PatchVerified && patch.SHA256 != ""
	if cacheValid {
		digest, err := state.SHA256File(filepath.Join(taskDir, "candidate.patch"))
		cacheValid = err == nil && digest == patch.SHA256
	}
	if !cacheValid {
		if err := rebuildPatch(taskDir, st); err != nil {
			st.TaskStatus = state.TaskWaitingUser
			if saveErr := e.commitState(taskDir, st, "patch_verify_failed", state.ReasonPatchVerifyFailed, "patch", err.Error()); saveErr != nil {
				return *st, saveErr
			}
			return *st, err
		}
	}

	q := state.ComputeQualityStatus(st.QualityEvidence())
	st.QualityStatus = q
	if canDeliver(q) {
		alreadyDelivered := st.TaskStatus == state.TaskCompleted && cacheValid
		st.TaskStatus = state.TaskCompleted
		if _, err := os.Stat(filepath.Join(taskDir, "delivery.md")); alreadyDelivered && err == nil {
			return *st, nil
		}
		if err := writeDelivery(taskDir, *st); err != nil {
			return *st, err
		}
		err := e.commitState(taskDir, st, "task_completed", state.ReasonTaskCompleted, "delivery", "task completed with quality_status="+q)
		return *st, err
	}

	st.TaskStatus = state.TaskWaitingUser
	err := e.commitState(taskDir, st, "task_waiting", state.ReasonPatchVerifiedQualityPendingAction, "delivery", "patch verified but quality_status="+q)
	return *st, err
}

func rebuildPatch(taskDir string, st *state.TaskState) error {
	if st.CheckpointSHA == "" || st.CheckpointTree == "" {
		return newBlockedErr(CodePatchVerifyFailed, "no checkpoint available for patch export", nil)
	}
	repoDir := filepath.Join(taskDir, "repo")
	patch := &state.PatchEvidence{
		CheckpointSHA:  st.CheckpointSHA,
		CheckpointTree: st.CheckpointTree,
		Attempted:      true,
	}
	st.Evidence.Patch = patch

	tree, err := gitops.RevParse(repoDir, st.CheckpointSHA+"^{tree}")
	if err == nil && tree != st.CheckpointTree {
		err = fmt.Errorf("checkpoint tree changed: recorded %s, actual %s", st.CheckpointTree, tree)
	}
	if err == nil {
		var patchPath string
		patch.Verified, patchPath, patch.Detail, err = gitops.ExportAndVerifyPatch(
			repoDir,
			st.BaseSHA,
			st.CheckpointSHA,
			taskDir,
		)
		if patch.Verified {
			patch.PatchPath = filepath.Base(patchPath)
			patch.SHA256, err = state.SHA256File(patchPath)
			patch.Verified = err == nil
		}
	}
	if patch.Verified {
		return nil
	}
	if err != nil {
		patch.Detail = err.Error()
	}
	return newBlockedErr(CodePatchVerifyFailed, patch.Detail, err)
}

func (e *Engine) isolateAndRestoreRepo(repoDir string, st *state.TaskState, attemptDir, diffFilename string) {
	_ = os.MkdirAll(attemptDir, 0o755)
	if diffText, err := gitops.DiffWorkingTree(repoDir); err == nil && diffText != "" {
		_ = os.WriteFile(filepath.Join(attemptDir, diffFilename), []byte(diffText), 0o644)
	}
	restoreSHA := st.CheckpointSHA
	if restoreSHA == "" {
		restoreSHA = st.BaseSHA
	}
	if restoreSHA != "" {
		_ = gitops.RestoreCheckpointClean(repoDir, restoreSHA)
	}
}

func remainingOpenBlocking(st *state.TaskState, stage string, rev *state.ReviewEvidence) []string {
	if rev == nil {
		return nil
	}
	var open []string
	for _, id := range rev.BlockingFindingIDs {
		if !st.HasIgnoredFinding(stage, rev.TargetHash, rev.AttemptID, id) {
			open = append(open, id)
		}
	}
	return open
}

func extractOpenFindingsJSON(reportAbsPath string, st *state.TaskState, stage string, rev *state.ReviewEvidence) string {
	data, err := os.ReadFile(reportAbsPath)
	if err != nil {
		return "[]"
	}
	var rep validator.ReviewReport
	if err := json.Unmarshal([]byte(validator.ExtractJSONText(string(data))), &rep); err != nil {
		return "[]"
	}
	var open []validator.Finding
	for _, f := range rep.Findings {
		if validator.IsBlockingSeverity(f.Severity) && f.Status != validator.StatusFixed && f.Status != validator.StatusRejected {
			if !st.HasIgnoredFinding(stage, rev.TargetHash, rev.AttemptID, f.ID) {
				open = append(open, f)
			}
		}
	}
	out, err := json.MarshalIndent(open, "", "  ")
	if err != nil {
		return "[]"
	}
	return string(out)
}

func extractMediumFindingsJSON(reportAbsPath string) string {
	data, err := os.ReadFile(reportAbsPath)
	if err != nil {
		return ""
	}
	var rep validator.ReviewReport
	if err := json.Unmarshal([]byte(validator.ExtractJSONText(string(data))), &rep); err != nil {
		return ""
	}
	var advisory []validator.Finding
	for _, f := range rep.Findings {
		if strings.EqualFold(f.Severity, validator.SeverityMedium) && f.Status == validator.StatusOpen {
			advisory = append(advisory, f)
		}
	}
	if len(advisory) == 0 {
		return ""
	}
	out, err := json.MarshalIndent(advisory, "", "  ")
	if err != nil {
		return ""
	}
	return string(out)
}

// loadPriorReviewContext locates the most recent blocking review report for stage even after
// version allocation cleared active st.Evidence, so re-review prompts always receive prior
// open blocking findings for convergent verification.
func loadPriorReviewContext(taskDir string, st *state.TaskState, stage string) (ids []string, openJSON string, mediumJSON string) {
	var reportRelPath, attemptID, targetHash string
	switch stage {
	case state.StageDesignReview:
		if st.Evidence.DesignReview != nil && st.Evidence.DesignReview.ReportPath != "" {
			reportRelPath = st.Evidence.DesignReview.ReportPath
			attemptID = st.Evidence.DesignReview.AttemptID
			targetHash = st.Evidence.DesignReview.TargetHash
		}
	case state.StageReview:
		if st.Evidence.CodeReview != nil && st.Evidence.CodeReview.ReportPath != "" {
			reportRelPath = st.Evidence.CodeReview.ReportPath
			attemptID = st.Evidence.CodeReview.AttemptID
			targetHash = st.Evidence.CodeReview.TargetHash
		}
	}
	if reportRelPath == "" {
		for i := len(st.StageHistory) - 1; i >= 0; i-- {
			rec := st.StageHistory[i]
			if rec.Stage != stage || rec.ReportPath == "" {
				continue
			}
			if rec.Result == state.StageResultNeedsFix {
				reportRelPath = rec.ReportPath
				attemptID = rec.AttemptID
				break
			}
			if rec.Result == state.StageResultPassed {
				// Last completed review for this stage already passed cleanly; no prior blocking items.
				return nil, "", ""
			}
		}
	}
	if reportRelPath == "" {
		return nil, "", ""
	}
	reportAbsPath := filepath.Join(taskDir, reportRelPath)
	data, err := os.ReadFile(reportAbsPath)
	if err != nil {
		return nil, "", ""
	}
	var rep validator.ReviewReport
	if err := json.Unmarshal([]byte(validator.ExtractJSONText(string(data))), &rep); err != nil {
		return nil, "", ""
	}
	if targetHash == "" {
		if stage == state.StageDesignReview {
			targetHash = rep.DesignHash
		} else {
			targetHash = rep.CheckpointSHA
		}
	}
	var open []validator.Finding
	for _, f := range rep.Findings {
		if validator.IsBlockingSeverity(f.Severity) && f.Status != validator.StatusFixed && f.Status != validator.StatusRejected {
			if !st.HasIgnoredFinding(stage, targetHash, attemptID, f.ID) {
				ids = append(ids, f.ID)
				open = append(open, f)
			}
		}
	}
	if len(open) > 0 {
		if out, err := json.MarshalIndent(open, "", "  "); err == nil {
			openJSON = string(out)
		}
	}
	mediumJSON = extractMediumFindingsJSON(reportAbsPath)
	return ids, openJSON, mediumJSON
}

func stageAttemptBudget(provCfg config.ProviderConfig) provider.AttemptBudget {
	return provider.AttemptBudget{
		MaxBudgetUSD: provCfg.MaxBudgetUSD,
		Effort:       provCfg.Effort,
	}
}

func readTaskSpecAndDecision(taskDir string) (string, string, error) {
	taskData, err := os.ReadFile(filepath.Join(taskDir, "task.md"))
	if err != nil {
		return "", "", fmt.Errorf("read task.md: %w", err)
	}
	var decisionMD string
	if decData, derr := os.ReadFile(filepath.Join(taskDir, "decision.md")); derr == nil {
		decisionMD = string(decData)
	}
	return string(taskData), decisionMD, nil
}

func buildStageRecord(st *state.TaskState, attemptID, stage string, startedAt, finishedAt time.Time, provName string, res provider.RunResult) state.StageRecord {
	model := res.Identity.ActualModel
	if model == "" {
		model = "unknown"
	}
	return state.StageRecord{
		TransitionSeq: st.TransitionSeq + 1,
		AttemptID:     attemptID,
		Version:       st.Version,
		Stage:         stage,
		StartedAt:     startedAt.Format(time.RFC3339),
		FinishedAt:    finishedAt.Format(time.RFC3339),
		DurationMS:    finishedAt.Sub(startedAt).Milliseconds(),
		Provider:      provName,
		Model:         model,
		SessionID:     res.SessionID,
		TokensUsed:    res.Usage.TokensUsed,
		CostUSD:       res.Usage.CostUSD,
	}
}

func identityBlockedErr(idErr error) error {
	switch {
	case errors.Is(idErr, provider.ErrSameModelIdentity):
		return newBlockedErr(CodeModelNotDistinct, "runtime model collided with peer role model", idErr)
	case errors.Is(idErr, provider.ErrModelIdentityDrifted):
		return newBlockedErr(CodeModelDrifted, "runtime model identity drifted from frozen binding", idErr)
	default:
		return newBlockedErr(CodeModelUnknown, "runtime model identity unknown or missing trusted metadata", idErr)
	}
}

func formatValidationErr(name string, valErr error, issues []string) string {
	if valErr != nil {
		return fmt.Sprintf("invalid %s: %v", name, valErr)
	}
	return fmt.Sprintf("invalid %s: %s", name, strings.Join(issues, "; "))
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}
