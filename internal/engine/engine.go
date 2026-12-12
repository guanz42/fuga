package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

// Options customizes deterministic hooks on Engine (useful for testing without real clocks or OS reboots).
type Options struct {
	Now            func() time.Time
	BootID         func() (string, error)
	ProbeGroup     func(pgid int) (provider.GroupState, error)
	TerminateGroup func(pgid int, grace, verifyWait time.Duration) (provider.GroupState, error)
	RunProcess     func(ctx context.Context, spec provider.ProcessSpec, onStart func(pid, pgid int) error) (provider.ProcessResult, error)
	// SkipConfigReload prevents Run/Resume from reloading ~/.fuga/config.json over the injected Config.
	// Useful in deterministic unit tests with custom Config values.
	SkipConfigReload bool
	// OnStageEvent receives normalized streaming progress events emitted by providers during Run.
	OnStageEvent func(stage, attemptID string, ev provider.StreamEvent)
	// OnTransition receives each persisted state transition event after events.jsonl is appended.
	OnTransition func(ev state.Event)
}

// Engine orchestrates Fuga's sequential multi-agent workflow without any terminal I/O coupling.
// It never reads os.Stdin and never calls os.Exit.
type Engine struct {
	cfg        config.Config
	devProv    provider.Provider
	revProv    provider.Provider
	opts       Options
	attemptSeq uint64
}

// New constructs an Engine with injected Config and role Providers.
func New(cfg config.Config, devProv, revProv provider.Provider, optFns ...func(*Options)) *Engine {
	opts := Options{
		Now:            time.Now,
		BootID:         provider.CurrentBootID,
		ProbeGroup:     provider.ProbeProcessGroup,
		TerminateGroup: provider.TerminateProcessGroup,
		RunProcess:     provider.RunProcessGroup,
	}
	for _, fn := range optFns {
		if fn != nil {
			fn(&opts)
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.BootID == nil {
		opts.BootID = provider.CurrentBootID
	}
	if opts.ProbeGroup == nil {
		opts.ProbeGroup = provider.ProbeProcessGroup
	}
	if opts.TerminateGroup == nil {
		opts.TerminateGroup = provider.TerminateProcessGroup
	}
	if opts.RunProcess == nil {
		opts.RunProcess = provider.RunProcessGroup
	}
	return &Engine{
		cfg:     cfg,
		devProv: devProv,
		revProv: revProv,
		opts:    opts,
	}
}

// InitRequest holds parameters for initializing an isolated Fuga task workspace.
type InitRequest struct {
	DiscussionSource   *state.DiscussionSource
	TaskID             string
	Title              string
	OrigRepo           string
	BaseSHA            string
	Template           string // "bug" or "feature"
	EnableDesignStage  bool
	PauseAfterDesign   bool
	Goal               string
	DecisionContent    string
	HasDecisionContent bool // An explicitly supplied decision file can be empty.
	HookEnv            map[string]string
	NonGoals           []string
	AcceptanceCriteria []string
	TestCmd            string
}

var safeTaskIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// TaskDir returns the directory path for taskID under RunsRoot.
func (e *Engine) TaskDir(taskID string) string {
	return filepath.Join(e.cfg.RunsRoot, taskID)
}

// Init creates an isolated task workspace under RunsRoot using a detached git worktree,
// writes task.md, freezes revision/call budgets, and persists initial state.json and events.jsonl.
func (e *Engine) Init(req InitRequest) (state.TaskState, error) {
	taskID := strings.TrimSpace(req.TaskID)
	if !safeTaskIDRe.MatchString(taskID) {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, fmt.Sprintf("invalid task_id %q: must match %s", req.TaskID, safeTaskIDRe.String()), nil)
	}
	origRepo := strings.TrimSpace(req.OrigRepo)
	if origRepo == "" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "orig_repo is required", nil)
	}
	baseRef := strings.TrimSpace(req.BaseSHA)
	if baseRef == "" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "base_sha is required", nil)
	}
	template := strings.ToLower(strings.TrimSpace(req.Template))
	if template != "bug" && template != "feature" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, fmt.Sprintf("invalid template %q: must be \"bug\" or \"feature\"", req.Template), nil)
	}
	if template == "bug" && req.EnableDesignStage {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "bug template does not support EnableDesignStage=true", nil)
	}
	if req.PauseAfterDesign && !req.EnableDesignStage {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "--pause-after-design requires EnableDesignStage=true", nil)
	}
	if strings.TrimSpace(req.Goal) == "" {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "goal is required", nil)
	}
	if err := validateHookEnv(req.HookEnv); err != nil {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "invalid task hook environment", err)
	}

	// Validate config bounds and RunsRoot safety BEFORE writing anything to disk.
	if err := e.cfg.Validate(); err != nil {
		return state.TaskState{}, newUsageErr(CodeUnsafeConfig, "invalid configuration", err)
	}
	resolvedRunsRoot, err := config.ValidateRunsRoot(e.cfg.RunsRoot, origRepo)
	if err != nil {
		return state.TaskState{}, newSafetyErr(CodeUnsafeConfig, "unsafe runs_root rejected", err)
	}
	e.cfg.RunsRoot = resolvedRunsRoot

	// Validate provider role admission before creating workspace (AC-02: reject read-only dev before start).
	if err := e.validateRoleProviders(); err != nil {
		return state.TaskState{}, err
	}

	absOrigRepo, err := filepath.Abs(origRepo)
	if err != nil {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, "resolve orig_repo path failed", err)
	}
	resolvedBase, err := gitops.RevParse(absOrigRepo, baseRef+"^{commit}")
	if err != nil {
		return state.TaskState{}, newUsageErr(CodeInvalidInput, fmt.Sprintf("invalid base_sha %q in %s", baseRef, absOrigRepo), err)
	}

	taskDir := filepath.Join(resolvedRunsRoot, taskID)
	if err := os.MkdirAll(resolvedRunsRoot, 0o755); err != nil {
		return state.TaskState{}, fmt.Errorf("create runs root: %w", err)
	}
	if err := os.Mkdir(taskDir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return state.TaskState{}, newUsageErr(CodeInvalidInput, fmt.Sprintf("task %q already exists at %s", taskID, taskDir), err)
		}
		return state.TaskState{}, fmt.Errorf("create task dir %s: %w", taskDir, err)
	}
	repoDir := filepath.Join(taskDir, "repo")
	cleanupOnErr := func(err error) (state.TaskState, error) {
		_ = gitops.RemoveWorktree(absOrigRepo, repoDir)
		_ = os.RemoveAll(taskDir)
		return state.TaskState{}, err
	}
	bootID, _ := e.opts.BootID()
	lock, err := AcquireTaskLock(taskDir, "init", bootID, e.opts.Now())
	if err != nil {
		return cleanupOnErr(err)
	}
	defer lock.Release()

	if err := gitops.CreateWorktree(absOrigRepo, resolvedBase, repoDir); err != nil {
		return cleanupOnErr(fmt.Errorf("create task worktree: %w", err))
	}

	testCmd := strings.TrimSpace(req.TestCmd)
	if testCmd == "" {
		testCmd = strings.TrimSpace(e.cfg.DefaultTestCmd)
	}
	taskMDPath := filepath.Join(taskDir, "task.md")
	taskMDContent := RenderInitialTaskMD(taskID, req.Goal, req.NonGoals, req.AcceptanceCriteria, testCmd)
	if err := os.WriteFile(taskMDPath, []byte(taskMDContent), 0o644); err != nil {
		return cleanupOnErr(fmt.Errorf("write task.md: %w", err))
	}
	var decisionHash string
	if req.HasDecisionContent || req.DecisionContent != "" {
		path := filepath.Join(taskDir, "decision.md")
		if err := os.WriteFile(path, []byte(req.DecisionContent), 0o644); err != nil {
			return cleanupOnErr(fmt.Errorf("write decision.md: %w", err))
		}
		decisionHash = state.SHA256String(req.DecisionContent)
	}

	taskSpecHash, err := state.HashTaskSpec(taskMDPath)
	if err != nil {
		return cleanupOnErr(err)
	}
	extractedCmd, err := state.ExtractTestCmd(taskMDPath)
	if err != nil {
		return cleanupOnErr(err)
	}
	if req.DiscussionSource != nil && extractedCmd != testCmd {
		return cleanupOnErr(newUsageErr(CodeInvalidInput, "confirmed verification command changed during rendering", nil))
	}

	nowStr := e.opts.Now().Format(time.RFC3339)
	firstStage := state.StageDev
	if req.EnableDesignStage {
		firstStage = state.StageDesign
	}

	st := state.TaskState{
		DiscussionSource:  req.DiscussionSource,
		TaskID:            taskID,
		Title:             state.NormalizeTitle(req.Title, req.Goal),
		OrigRepo:          absOrigRepo,
		BaseSHA:           resolvedBase,
		Template:          template,
		EnableDesignStage: req.EnableDesignStage,
		PauseAfterDesign:  req.PauseAfterDesign,
		HookEnv:           maps.Clone(req.HookEnv),
		TaskStatus:        state.TaskWaitingUser,
		QualityStatus:     state.QualityPending,
		CurrentStage:      firstStage,
		Version:           1,
		TransitionSeq:     0,
		CreatedAt:         nowStr,
		UpdatedAt:         nowStr,
		ProcessState:      state.ProcessIdle,
		MaxRevisions:      e.cfg.MaxRevisions,
		MaxAgentCalls:     e.cfg.MaxAgentCalls,
		Hashes: state.Hashes{
			TaskSpec:   taskSpecHash,
			TestCmd:    state.SHA256String(extractedCmd),
			TestRule:   state.SHA256String(e.cfg.TestEvidenceRegex),
			DecisionMD: decisionHash,
			DesignMD:   "",
		},
		CompletedStages: make(map[string]bool),
		IgnoredFindings: []state.IgnoredFinding{},
		StageHistory:    []state.StageRecord{},
	}

	if err := e.commitState(taskDir, &st, "task_initialized", state.ReasonTaskInitialized, firstStage, fmt.Sprintf("initialized %s task (design=%t)", template, req.EnableDesignStage)); err != nil {
		return cleanupOnErr(err)
	}
	return st, nil
}

// Run executes the configured sequential workflow for taskID until COMPLETED or WAITING_USER.
func (e *Engine) Run(ctx context.Context, taskID string) (state.TaskState, error) {
	taskDir, err := e.resolveTaskDir(taskID)
	if err != nil {
		return state.TaskState{}, err
	}

	bootID, _ := e.opts.BootID()
	lock, err := AcquireTaskLock(taskDir, "run", bootID, e.opts.Now())
	if err != nil {
		return state.TaskState{}, err
	}
	defer func() { _ = lock.Release() }()

	st, err := loadTaskState(taskDir)
	if err != nil {
		return st, err
	}

	// Never bypass process group guard via Run.
	if st.ProcessState != state.ProcessIdle {
		return st, newSafetyErr(CodeProcessGuard, fmt.Sprintf("task %q has active/unverified process_state=%s; use resume after verifying process exit", taskID, st.ProcessState), nil)
	}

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

	// If external files or workspace changed after initialization, require explicit Resume.
	curHashes, repoDirty, err := e.collectCurrentInputs(taskDir, st, effCfg)
	if err != nil {
		return st, err
	}
	if repoDirty || (st.TransitionSeq > 1 && curHashes != st.Hashes) {
		return st, newSafetyErr(CodeResumeRequired, "task inputs or workspace changed since last run; use `fuga resume` for safe recovery", nil)
	}

	// The task worksheet is editable until the first workflow invocation.
	if st.TransitionSeq == 1 {
		st.Hashes = curHashes
	}

	if err := e.ensureModelsAdmitted(ctx, taskDir, &st, effCfg, false); err != nil {
		return st, err
	}

	startStage := state.FirstUnfinishedStage(st)
	if startStage == "" {
		return e.ensurePatchAndFinalize(taskDir, &st)
	}

	return e.executeFromStage(ctx, taskDir, &st, effCfg, startStage)
}

func (e *Engine) resolveTaskDir(taskID string) (string, error) {
	id := strings.TrimSpace(taskID)
	if !safeTaskIDRe.MatchString(id) {
		return "", newUsageErr(CodeInvalidInput, fmt.Sprintf("invalid task_id %q", taskID), nil)
	}
	if strings.TrimSpace(e.cfg.RunsRoot) == "" {
		return "", newUsageErr(CodeUnsafeConfig, "runs_root is empty", nil)
	}
	taskDir := e.TaskDir(id)
	if info, err := os.Lstat(taskDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", newSafetyErr(CodeUnsafeConfig, "task directory must not be a symlink", nil)
	}
	return taskDir, nil
}

func loadTaskState(taskDir string) (state.TaskState, error) {
	st, err := state.Load(taskDir)
	if err != nil {
		return st, newUsageErr(CodeInvalidInput, fmt.Sprintf("load task state from %q", taskDir), err)
	}
	if st.TaskID != filepath.Base(taskDir) {
		return st, newUsageErr(CodeInvalidInput, "task ID does not match its state directory", nil)
	}
	if _, err := config.ValidateRunsRoot(filepath.Dir(taskDir), st.OrigRepo); err != nil {
		return st, newSafetyErr(CodeUnsafeConfig, "unsafe task workspace location", err)
	}
	return st, nil
}

func (e *Engine) effectiveConfig(st state.TaskState) (config.Config, error) {
	cfg := e.cfg
	if !e.opts.SkipConfigReload && st.OrigRepo != "" {
		loaded, err := config.Load(st.OrigRepo)
		if err != nil {
			return config.Config{}, newUsageErr(CodeUnsafeConfig, "cannot load effective config", err)
		}
		cfg = loaded
	}
	// Preserve task-frozen revision and budget bounds.
	cfg.MaxRevisions = st.MaxRevisions
	cfg.MaxAgentCalls = st.MaxAgentCalls
	if err := cfg.Validate(); err != nil {
		return config.Config{}, newUsageErr(CodeUnsafeConfig, "invalid effective config", err)
	}
	return cfg, nil
}

func (e *Engine) validateRoleProviders() error {
	if err := provider.ValidateRoleAdmission(e.devProv, provider.RoleDev); err != nil {
		return newSafetyErr(CodeRoleNotAdmitted, "dev provider failed role admission", err)
	}
	if err := provider.ValidateRoleAdmission(e.revProv, provider.RoleReview); err != nil {
		return newSafetyErr(CodeRoleNotAdmitted, "review provider failed role admission", err)
	}
	return nil
}

func (e *Engine) nextAttemptID(stage string) string {
	seq := atomic.AddUint64(&e.attemptSeq, 1)
	ts := e.opts.Now().UTC().Format("20060102T150405.000000000Z")
	return fmt.Sprintf("%s-%s-%d-%03d", stage, ts, os.Getpid(), seq)
}

// commitState atomically persists state.json first, then appends an event with the exact same TransitionSeq.
func (e *Engine) commitState(taskDir string, st *state.TaskState, eventName, reasonCode, stage, summary string) error {
	st.TransitionSeq++
	st.UpdatedAt = e.opts.Now().Format(time.RFC3339)
	st.QualityStatus = state.ComputeQualityStatus(st.QualityEvidence())

	if err := state.SaveAtomic(taskDir, *st); err != nil {
		return fmt.Errorf("persist state.json: %w", err)
	}
	ev := state.Event{
		TS:            st.UpdatedAt,
		TaskID:        st.TaskID,
		TransitionSeq: st.TransitionSeq,
		Version:       st.Version,
		Stage:         stage,
		Event:         eventName,
		ReasonCode:    reasonCode,
		Summary:       summary,
		TaskStatus:    st.TaskStatus,
		QualityStatus: st.QualityStatus,
	}
	if err := state.AppendEvent(taskDir, ev); err != nil {
		return fmt.Errorf("append events.jsonl: %w", err)
	}
	if e.opts.OnTransition != nil {
		e.opts.OnTransition(ev)
	}
	return nil
}

// persistProcessState saves state.json without bumping TransitionSeq for intra-attempt process tracking,
// OR bumps TransitionSeq when recording a lifecycle boundary. To keep TransitionSeq strictly monotonic
// across crash recovery, we persist state.json atomically and sync events.jsonl on lifecycle transitions.
func (e *Engine) saveStateOnly(taskDir string, st *state.TaskState) error {
	st.UpdatedAt = e.opts.Now().Format(time.RFC3339)
	st.QualityStatus = state.ComputeQualityStatus(st.QualityEvidence())
	return state.SaveAtomic(taskDir, *st)
}

// collectCurrentInputs hashes task.md (spec + test cmd), test rule, decision.md, active design.md,
// and checks whether the isolated repo is dirty relative to the active checkpoint (or base_sha).
func (e *Engine) collectCurrentInputs(taskDir string, st state.TaskState, cfg config.Config) (state.Hashes, bool, error) {
	if mergedWorktreeRemoved(taskDir, st) {
		return state.Hashes{}, false, newSafetyErr(CodeStageBlocked,
			"task worktree was removed after local merge; initialize a new task to continue", nil)
	}
	taskMDPath := filepath.Join(taskDir, "task.md")
	specHash, err := state.HashTaskSpec(taskMDPath)
	if err != nil {
		return state.Hashes{}, false, err
	}
	testCmd, err := state.ExtractTestCmd(taskMDPath)
	if err != nil {
		return state.Hashes{}, false, err
	}
	decisionHash, err := state.HashOptionalFile(filepath.Join(taskDir, "decision.md"))
	if err != nil {
		return state.Hashes{}, false, err
	}

	designHash := ""
	if st.EnableDesignStage && st.ActiveDesignPath != "" {
		designHash, err = state.HashOptionalFile(filepath.Join(taskDir, st.ActiveDesignPath))
		if err != nil {
			return state.Hashes{}, false, err
		}
	}

	cur := state.Hashes{
		TaskSpec:   specHash,
		TestCmd:    state.SHA256String(testCmd),
		TestRule:   state.SHA256String(cfg.TestEvidenceRegex),
		DecisionMD: decisionHash,
		DesignMD:   designHash,
	}

	repoDir := filepath.Join(taskDir, "repo")
	expectedSHA := st.CheckpointSHA
	if expectedSHA == "" {
		expectedSHA = st.BaseSHA
	}
	clean, _, err := gitops.CheckWorkspaceConsistency(repoDir, expectedSHA, cfg.IgnoreBuildGlobs)
	if err != nil {
		return state.Hashes{}, false, err
	}
	return cur, !clean, nil
}

func (e *Engine) ensureModelsAdmitted(ctx context.Context, taskDir string, st *state.TaskState, cfg config.Config, rebind bool) error {
	isRebind := st.Models.Dev != nil && st.Models.Review != nil
	// If already frozen and explicit rebind was not requested, verify backend CLI names still match.
	if isRebind && !rebind {
		if e.devProv.Name() != st.Models.Dev.CLI || e.revProv.Name() != st.Models.Review.CLI {
			return newSafetyErr(CodeModelDrifted,
				fmt.Sprintf("configured providers (%s/%s) differ from frozen task providers (%s/%s); use `fuga resume %s --rebind-models` to re-probe and rebind, or start a new task",
					e.devProv.Name(), e.revProv.Name(), st.Models.Dev.CLI, st.Models.Review.CLI, st.TaskID),
				provider.ErrModelIdentityDrifted)
		}
		return nil
	}

	repoDir := filepath.Join(taskDir, "repo")
	oldDev := st.Models.Dev
	oldRev := st.Models.Review

	devID, err := e.runTrackedProbe(ctx, taskDir, st, cfg, provider.RoleDev, e.devProv, repoDir, cfg.DevProvider.Model)
	if err != nil {
		return err
	}
	revID, err := e.runTrackedProbe(ctx, taskDir, st, cfg, provider.RoleReview, e.revProv, repoDir, cfg.ReviewProvider.Model)
	if err != nil {
		return err
	}

	rejectEvent := "admission_rejected"
	if isRebind {
		rejectEvent = "rebind_rejected"
	}

	if strings.TrimSpace(devID.MetadataSource) == "" || strings.TrimSpace(devID.ActualModel) == "" ||
		strings.TrimSpace(revID.MetadataSource) == "" || strings.TrimSpace(revID.ActualModel) == "" {
		if !isRebind {
			st.TaskStatus = state.TaskFailed
		} else {
			st.TaskStatus = state.TaskWaitingUser
		}
		_ = e.commitState(taskDir, st, rejectEvent, state.ReasonModelIdentityUnknown, "probe", "model identity unknown or missing trusted metadata")
		return newSafetyErr(CodeModelUnknown,
			fmt.Sprintf("model identity unknown during probe (dev=%q source=%q, review=%q source=%q)",
				devID.ActualModel, devID.MetadataSource, revID.ActualModel, revID.MetadataSource),
			provider.ErrUnknownModelIdentity)
	}

	if err := provider.AssertHeterogeneous(devID.ActualModel, revID.ActualModel); err != nil {
		if !isRebind {
			st.TaskStatus = state.TaskFailed
		} else {
			st.TaskStatus = state.TaskWaitingUser
		}
		identityReason := state.ReasonModelIdentityUnknown
		if errors.Is(err, provider.ErrSameModelIdentity) {
			identityReason = state.ReasonModelsNotDistinct
		}
		_ = e.commitState(taskDir, st, rejectEvent, identityReason, "probe", err.Error())
		if errors.Is(err, provider.ErrSameModelIdentity) {
			return newSafetyErr(CodeModelNotDistinct, "dev and review resolved to the same underlying model", err)
		}
		return newSafetyErr(CodeModelUnknown, "failed heterogeneous model check", err)
	}

	st.Models.Dev = &state.ModelBinding{
		CLI:            devID.CLI,
		Version:        devID.Version,
		RequestedModel: devID.RequestedModel,
		ActualModel:    devID.ActualModel,
		MetadataSource: devID.MetadataSource,
	}
	st.Models.Review = &state.ModelBinding{
		CLI:            revID.CLI,
		Version:        revID.Version,
		RequestedModel: revID.RequestedModel,
		ActualModel:    revID.ActualModel,
		MetadataSource: revID.MetadataSource,
	}
	if isRebind {
		return e.commitState(taskDir, st, "models_rebound", state.ReasonModelsRebound, "probe",
			fmt.Sprintf("rebound distinct models: dev=%s (%s) -> %s (%s), review=%s (%s) -> %s (%s)",
				oldDev.ActualModel, oldDev.CLI, st.Models.Dev.ActualModel, st.Models.Dev.CLI,
				oldRev.ActualModel, oldRev.CLI, st.Models.Review.ActualModel, st.Models.Review.CLI))
	}
	return e.commitState(taskDir, st, "models_admitted", state.ReasonModelsAdmitted, "probe",
		fmt.Sprintf("frozen distinct models: dev=%s (%s), review=%s (%s)",
			st.Models.Dev.ActualModel, st.Models.Dev.CLI, st.Models.Review.ActualModel, st.Models.Review.CLI))
}

type attemptPrep struct {
	stage              string
	consumeAgentBudget bool
	allocateDesignRev  bool
	allocateCodeRev    bool
	emitStageStarted   bool
	startSummary       string
	cfg                *config.Config
}

func taskUsageTotals(history []state.StageRecord) (tokens int64, cost float64) {
	for _, rec := range history {
		if rec.TokensUsed != nil {
			tokens += *rec.TokensUsed
		}
		if rec.CostUSD != nil {
			cost += *rec.CostUSD
		}
	}
	return tokens, cost
}

func checkTaskBudget(cfg config.Config, st *state.TaskState) string {
	if st.AgentCallsUsed >= st.MaxAgentCalls {
		return fmt.Sprintf("agent call budget exhausted (%d/%d)", st.AgentCallsUsed, st.MaxAgentCalls)
	}
	if cfg.MaxTaskTokens > 0 || cfg.MaxTaskCostUSD > 0 {
		tokens, cost := taskUsageTotals(st.StageHistory)
		if cfg.MaxTaskTokens > 0 && tokens >= cfg.MaxTaskTokens {
			return fmt.Sprintf("task token budget exhausted (%d/%d)", tokens, cfg.MaxTaskTokens)
		}
		if cfg.MaxTaskCostUSD > 0 && cost >= cfg.MaxTaskCostUSD {
			return fmt.Sprintf("task cost budget exhausted ($%.4f/$%.4f)", cost, cfg.MaxTaskCostUSD)
		}
	}
	return ""
}

// beginTrackedAttempt atomically checks budget/revision caps and persists LAUNCHING + boot_id + attempt_id
// BEFORE launching any external subprocess (AC-08, AC-09, TECH_DESIGN §3.2 & §5.2).
func (e *Engine) beginTrackedAttempt(taskDir string, st *state.TaskState, prep attemptPrep) (string, error) {
	effectiveCfg := e.cfg
	if prep.cfg != nil {
		effectiveCfg = *prep.cfg
	}
	if prep.consumeAgentBudget {
		if msg := checkTaskBudget(effectiveCfg, st); msg != "" {
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "budget_exhausted", state.ReasonBudgetExhausted, prep.stage, msg)
			return "", newBlockedErr(CodeBudgetExhausted, msg, nil)
		}
	}
	if prep.allocateDesignRev && st.PendingDesignRevision == 0 {
		if st.DesignRevisionCount >= st.MaxRevisions {
			st.TaskStatus = state.TaskWaitingUser
			msg := fmt.Sprintf("design revision cap reached (%d/%d)", st.DesignRevisionCount, st.MaxRevisions)
			_ = e.commitState(taskDir, st, "revision_exhausted", state.ReasonRevisionExhausted, prep.stage, msg)
			return "", newBlockedErr(CodeRevisionExhausted, msg, nil)
		}
	}
	if prep.allocateCodeRev && st.PendingCodeRevision == 0 {
		if st.CodeRevisionCount >= st.MaxRevisions {
			st.TaskStatus = state.TaskWaitingUser
			msg := fmt.Sprintf("code revision cap reached (%d/%d)", st.CodeRevisionCount, st.MaxRevisions)
			_ = e.commitState(taskDir, st, "revision_exhausted", state.ReasonRevisionExhausted, prep.stage, msg)
			return "", newBlockedErr(CodeRevisionExhausted, msg, nil)
		}
	}

	bootID, err := e.opts.BootID()
	if err != nil {
		return "", newSafetyErr(CodeProcessGuard, "cannot obtain system boot_id prior to launch", err)
	}
	attemptID := e.nextAttemptID(prep.stage)

	if prep.consumeAgentBudget {
		st.AgentCallsUsed++
	}
	if prep.allocateDesignRev && st.PendingDesignRevision == 0 {
		st.Version++
		st.DesignRevisionCount++
		st.PendingDesignRevision = st.DesignRevisionCount
		delete(st.CompletedStages, state.StageDesign)
		delete(st.CompletedStages, state.StageDesignReview)
		st.Evidence.DesignReview = nil
	}
	if prep.allocateCodeRev && st.PendingCodeRevision == 0 {
		st.Version++
		st.CodeRevisionCount++
		st.PendingCodeRevision = st.CodeRevisionCount
		delete(st.CompletedStages, state.StageDev)
		delete(st.CompletedStages, state.StageReview)
		delete(st.CompletedStages, state.StageTest)
		st.Evidence.CodeReview = nil
		st.Evidence.PreReviewHooks = nil
		st.Evidence.Test = nil
		st.Evidence.Patch = nil
	}

	st.TaskStatus = state.TaskRunning
	st.CurrentStage = prep.stage
	st.ProcessState = state.ProcessLaunching
	st.ActivePID = 0
	st.ActivePGID = 0
	st.ActiveAttemptID = attemptID
	st.ActiveBootID = bootID
	st.ActiveStage = prep.stage

	if prep.emitStageStarted {
		summary := strings.TrimSpace(prep.startSummary)
		if summary == "" {
			summary = fmt.Sprintf("starting %s (v%d)", prep.stage, st.Version)
		}
		if err := e.commitState(taskDir, st, "stage_started", state.ReasonStageStarted, prep.stage, summary); err != nil {
			return "", fmt.Errorf("persist LAUNCHING state and stage_started: %w", err)
		}
		return attemptID, nil
	}
	if err := e.saveStateOnly(taskDir, st); err != nil {
		return "", fmt.Errorf("persist LAUNCHING state: %w", err)
	}
	return attemptID, nil
}

func (e *Engine) makeOnStart(taskDir string, st *state.TaskState) func(pid, pgid int) error {
	return func(pid, pgid int) error {
		st.ProcessState = state.ProcessRunning
		st.ActivePID = pid
		st.ActivePGID = pgid
		return e.saveStateOnly(taskDir, st)
	}
}

func (e *Engine) makeAttemptEventSink(stage, attemptDir, attemptID string) (func(provider.StreamEvent), func()) {
	var writer *provider.StreamLogWriter
	if attemptDir != "" {
		if err := os.MkdirAll(attemptDir, 0o755); err == nil {
			if w, err := provider.NewStreamLogWriter(filepath.Join(attemptDir, "stream.jsonl")); err == nil {
				writer = w
			}
		}
	}
	onEvent := func(ev provider.StreamEvent) {
		if writer != nil {
			_ = writer.WriteEvent(ev)
		}
		if e.opts.OnStageEvent != nil {
			e.opts.OnStageEvent(stage, attemptID, ev)
		}
	}
	closeFn := func() {
		if writer != nil {
			_ = writer.Close()
		}
	}
	return onEvent, closeFn
}

func (e *Engine) finishTrackedAttempt(taskDir string, st *state.TaskState, runErr error) error {
	// Determine whether process group exit was confirmed.
	var onStartErr *provider.OnStartError
	if errors.As(runErr, &onStartErr) {
		if !onStartErr.GroupCleared {
			st.ProcessState = state.ProcessUnknown
			st.TaskStatus = state.TaskWaitingUser
			_ = e.commitState(taskDir, st, "process_unknown", state.ReasonProcessUnknown, st.ActiveStage, onStartErr.Error())
			return newSafetyErr(CodeProcessGuard, "subprocess cleanup failed after registration error", runErr)
		}
		clearActiveProcess(st)
		_ = e.saveStateOnly(taskDir, st)
		return runErr
	}

	if errors.Is(runErr, provider.ErrProcessGroupUnclear) {
		st.ProcessState = state.ProcessUnknown
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "process_unknown", state.ReasonProcessUnknown, st.ActiveStage, runErr.Error())
		return newSafetyErr(CodeProcessGuard, "subprocess group exit could not be confirmed", runErr)
	}

	// Normal exit, StartError, or confirmed timeout cleanup: clear active process registration.
	clearActiveProcess(st)
	if err := e.saveStateOnly(taskDir, st); err != nil {
		return fmt.Errorf("clear active process state: %w", err)
	}
	return nil
}

func clearActiveProcess(st *state.TaskState) {
	st.ProcessState = state.ProcessIdle
	st.ActivePID = 0
	st.ActivePGID = 0
	st.ActiveAttemptID = ""
	st.ActiveBootID = ""
	st.ActiveStage = ""
}

func (e *Engine) runTrackedProbe(
	ctx context.Context,
	taskDir string,
	st *state.TaskState,
	cfg config.Config,
	role provider.Role,
	prov provider.Provider,
	repoDir string,
	requestedModel string,
) (provider.ModelIdentity, error) {
	stageLabel := "probe-" + string(role)
	attemptID, err := e.beginTrackedAttempt(taskDir, st, attemptPrep{
		stage:              stageLabel,
		consumeAgentBudget: true,
		cfg:                &cfg,
	})
	if err != nil {
		return provider.ModelIdentity{}, err
	}

	attemptDir := filepath.Join(taskDir, "probes", attemptID)
	pctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.StageTimeoutSec)*time.Second)
	defer cancel()

	startedAt := e.opts.Now()
	id, runErr := prov.Probe(pctx, provider.ProbeRequest{
		WorkDir:        repoDir,
		AttemptDir:     attemptDir,
		AttemptID:      attemptID,
		RequestedModel: requestedModel,
		OnStart:        e.makeOnStart(taskDir, st),
	})
	durationMS := e.opts.Now().Sub(startedAt).Milliseconds()
	if finishErr := e.finishTrackedAttempt(taskDir, st, runErr); finishErr != nil {
		return provider.ModelIdentity{}, finishErr
	}

	rec := state.StageRecord{
		TransitionSeq: st.TransitionSeq + 1,
		AttemptID:     attemptID,
		Version:       st.Version,
		Stage:         stageLabel,
		Result:        state.StageResultPassed,
		StartedAt:     startedAt.Format(time.RFC3339),
		FinishedAt:    e.opts.Now().Format(time.RFC3339),
		DurationMS:    durationMS,
		Provider:      prov.Name(),
		Model:         id.ActualModel,
		TokensUsed:    nil,
		CostUSD:       nil,
	}
	if runErr != nil {
		rec.Result = state.StageResultFailed
		rec.Summary = runErr.Error()
		rejected := errors.Is(runErr, provider.ErrUnsupportedVersion) ||
			errors.Is(runErr, provider.ErrUnsafePermissions) || errors.Is(runErr, provider.ErrRoleNotSupported)
		rec.ReasonCode = state.ReasonProbeFailed
		if rejected {
			rec.ReasonCode = state.ReasonProbeRejected
		}
		st.StageHistory = append(st.StageHistory, rec)
		st.TaskStatus = state.TaskWaitingUser
		_ = e.commitState(taskDir, st, "probe_failed", rec.ReasonCode, stageLabel, runErr.Error())
		if rejected {
			return provider.ModelIdentity{}, newSafetyErr(CodeRoleNotAdmitted, "provider admission probe rejected", runErr)
		}
		return provider.ModelIdentity{}, newBlockedErr(CodeStageBlocked, fmt.Sprintf("probe %s failed", prov.Name()), runErr)
	}
	if rec.Model == "" {
		rec.Model = "unknown"
	}
	rec.ReasonCode = state.ReasonProbePassed
	st.StageHistory = append(st.StageHistory, rec)
	return id, nil
}

// RenderInitialTaskMD renders the exact initial specification for creation and reconciliation.
func RenderInitialTaskMD(taskID, goal string, nonGoals, acs []string, testCmd string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Task: %s\n\n## Goal\n%s\n\n## Non-Goals\n", taskID, strings.TrimSpace(goal))
	if len(nonGoals) == 0 {
		sb.WriteString("- （选填：明确不做事项）\n")
	} else {
		for _, ng := range nonGoals {
			fmt.Fprintf(&sb, "- %s\n", strings.TrimSpace(ng))
		}
	}
	sb.WriteString("\n## Acceptance Criteria\n")
	if len(acs) == 0 {
		sb.WriteString("- [ ] （必填：具体可验证的验收条件）\n")
	} else {
		for _, ac := range acs {
			fmt.Fprintf(&sb, "- [ ] %s\n", strings.TrimSpace(ac))
		}
	}
	sb.WriteString("\n## Verification Command\n```bash\n")
	sb.WriteString(strings.TrimSpace(testCmd))
	sb.WriteString("\n```\n")
	return sb.String()
}
