package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/state"
)

// ErrAlreadyRunning is returned when a task already has an active in-process resume job.
var ErrAlreadyRunning = errors.New("resume already running for this task")

// ErrShuttingDown is returned when a new resume is requested while serve is shutting down.
var ErrShuttingDown = errors.New("server is shutting down")

// ErrNotManaged is returned when cancel is requested for a task not actively run by this serve process.
var ErrNotManaged = errors.New("task is not actively managed by this serve process")

// EngineFactory builds a task-scoped workflow Engine from a resolved task config.
type EngineFactory func(cfg config.Config) (*engine.Engine, error)

// DefaultEngineFactory constructs real dev and review providers matching cmd/fuga/main.go.
func DefaultEngineFactory(cfg config.Config) (*engine.Engine, error) {
	return engine.NewConfigured(cfg)
}

type activeJob struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// AsyncTracker runs short background tasks (such as slow card-triggered exports) under the
// server's graceful-shutdown WaitGroup so SIGTERM waits for them to finish cleanly.
type AsyncTracker interface {
	Go(fn func(ctx context.Context)) bool
}

// JobManager tracks in-process asynchronous resume goroutines (and short background remote
// operations) and supports graceful shutdown waiting for child process groups to exit cleanly
// (R-AC-05 / docs/TECH_DESIGN.md §7.3).
type JobManager struct {
	mu           sync.Mutex
	active       map[string]*activeJob
	bgCancels    map[uint64]context.CancelFunc
	nextBGID     uint64
	shuttingDown bool
	wg           sync.WaitGroup
}

// NewJobManager constructs an empty JobManager.
func NewJobManager() *JobManager {
	return &JobManager{
		active:    make(map[string]*activeJob),
		bgCancels: make(map[uint64]context.CancelFunc),
	}
}

// Go runs fn in a tracked goroutine that receives a context cancelled on shutdown and is awaited
// by CancelAllAndWait. Returns false if shutdown has already started.
func (jm *JobManager) Go(fn func(ctx context.Context)) bool {
	if jm == nil || fn == nil {
		return false
	}
	jm.mu.Lock()
	if jm.shuttingDown {
		jm.mu.Unlock()
		return false
	}
	jm.nextBGID++
	id := jm.nextBGID
	ctx, cancel := context.WithCancel(context.Background())
	if jm.bgCancels == nil {
		jm.bgCancels = make(map[uint64]context.CancelFunc)
	}
	jm.bgCancels[id] = cancel
	jm.wg.Add(1)
	jm.mu.Unlock()

	go func() {
		defer func() {
			cancel()
			jm.mu.Lock()
			delete(jm.bgCancels, id)
			jm.mu.Unlock()
			jm.wg.Done()
		}()
		fn(ctx)
	}()
	return true
}

// IsActive reports whether taskID currently has a running in-process resume job.
func (jm *JobManager) IsActive(taskID string) bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	_, ok := jm.active[taskID]
	return ok
}

// Cancel requests cancellation of an active in-process run/resume job for taskID.
// Returns true if an active job was found and cancelled.
func (jm *JobManager) Cancel(taskID string) bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	job, ok := jm.active[taskID]
	jm.mu.Unlock()
	if !ok || job == nil {
		return false
	}
	job.cancel()
	return true
}

// CancelAllAndWait cancels every active resume job and waits up to timeout for all goroutines
// (including engine subprocess group termination and state persistence) to exit cleanly.
func (jm *JobManager) CancelAllAndWait(timeout time.Duration) error {
	if jm == nil {
		return nil
	}
	jm.mu.Lock()
	jm.shuttingDown = true
	for _, job := range jm.active {
		job.cancel()
	}
	for _, cancel := range jm.bgCancels {
		cancel()
	}
	jm.mu.Unlock()

	done := make(chan struct{})
	go func() {
		jm.wg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		<-done
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("timed out after %s waiting for active resume jobs to stop", timeout)
	}
}

// CreateTaskRequest carries parameters for creating and immediately starting a task via the
// remote control plane. Only repository aliases registered in global remote.allowed_repos are
// accepted; arbitrary host paths are rejected (Fail-Closed).
type CreateTaskRequest struct {
	RepoAlias        string            `json:"repo_alias"`
	Title            string            `json:"title,omitempty"`
	BaseRef          string            `json:"base_ref,omitempty"`
	Template         string            `json:"template,omitempty"`
	EnableDesign     bool              `json:"enable_design,omitempty"`
	PauseAfterDesign bool              `json:"pause_after_design,omitempty"`
	Goal             string            `json:"goal"`
	TestCmd          string            `json:"test_cmd,omitempty"`
	HookEnv          map[string]string `json:"hook_env,omitempty"`
}

// CommandService exposes the controlled remote read/write operations shared by the HTTP write
// endpoints and the Feishu menu and card handlers.
type CommandService interface {
	ListTasks() ([]TaskSummary, error)
	TaskDetail(taskID string) (TaskDetail, error)
	TaskDesignPreview(taskID string) (string, error)
	AllowedRepoAliases() []string
	CreateAndStart(req CreateTaskRequest) (state.TaskState, error)
	Cancel(taskID string) error
	Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error)
	SubmitDecisionAndResume(taskID, feedback string) error
	SteerAndResume(taskID string, opts engine.SteerOptions) error
	Export(taskID string, force bool) (engine.ExportResult, error)
	CommitLocal(taskID string, opts engine.CommitOptions) (engine.CommitResult, error)
	StartResumeWithOptions(taskID string, opts engine.ResumeOptions) error
}

// ActionService executes controlled remote actions (ignore, export, async resume) strictly through
// internal/engine, preserving task.lock, process_state guards, and per-task orig_repo config.
type ActionService struct {
	runsRoot      string
	baseCfg       config.Config
	engineFactory EngineFactory
	jobs          *JobManager

	// preflightWait bounds how long StartResume waits for immediate engine guard failures
	// (e.g. CodeProcessGuard, CodeInvalidResumeFrom, CodeRoleNotAdmitted) before returning 202.
	preflightWait time.Duration
}

// NewActionService creates an ActionService rooted at runsRoot.
func NewActionService(baseCfg config.Config, runsRoot string, factory EngineFactory, jobs *JobManager) *ActionService {
	if runsRoot == "" {
		runsRoot = baseCfg.RunsRoot
	}
	baseCfg.RunsRoot = runsRoot
	if factory == nil {
		factory = DefaultEngineFactory
	}
	if jobs == nil {
		jobs = NewJobManager()
	}
	return &ActionService{
		runsRoot:      runsRoot,
		baseCfg:       baseCfg,
		engineFactory: factory,
		jobs:          jobs,
		preflightWait: 150 * time.Millisecond,
	}
}

// Jobs returns the underlying JobManager for liveness checks and graceful shutdown.
func (a *ActionService) Jobs() *JobManager { return a.jobs }

// ListTasks implements CommandService.
func (a *ActionService) ListTasks() ([]TaskSummary, error) {
	return ListTasks(a.runsRoot)
}

// TaskDetail implements CommandService.
func (a *ActionService) TaskDetail(taskID string) (TaskDetail, error) {
	return LoadTaskDetail(a.runsRoot, taskID, a.jobs.IsActive)
}

// TaskDesignPreview implements CommandService.
func (a *ActionService) TaskDesignPreview(taskID string) (string, error) {
	return buildDesignPreview(a.runsRoot, taskID)
}

// AllowedRepoAliases returns the sorted list of repository aliases configured in global
// remote.allowed_repos.
func (a *ActionService) AllowedRepoAliases() []string {
	if len(a.baseCfg.Remote.AllowedRepos) == 0 {
		return nil
	}
	aliases := make([]string, 0, len(a.baseCfg.Remote.AllowedRepos))
	for alias := range a.baseCfg.Remote.AllowedRepos {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	return aliases
}

// CreateAndStart validates the whitelisted repository alias, synchronously initializes an isolated
// task via engine.Init, and immediately launches engine.Run asynchronously under JobManager.
func (a *ActionService) CreateAndStart(req CreateTaskRequest) (state.TaskState, error) {
	return a.createAndStart(req, nil)
}

type reservedCreation struct {
	id                   string
	source               state.DiscussionSource
	nonGoals, acceptance []string
	beforeInit           func(config.Config, string) error
	afterInit            func(state.TaskState) error
}

func (a *ActionService) createAndStart(req CreateTaskRequest, reserved *reservedCreation) (state.TaskState, error) {
	a.jobs.mu.Lock()
	if a.jobs.shuttingDown {
		a.jobs.mu.Unlock()
		return state.TaskState{}, ErrShuttingDown
	}
	a.jobs.mu.Unlock()

	repoAlias := strings.TrimSpace(req.RepoAlias)
	rawRepoPath, ok := a.baseCfg.Remote.AllowedRepos[repoAlias]
	if repoAlias == "" || !ok {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: fmt.Sprintf("unknown or disallowed repo_alias %q", repoAlias),
		}
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: "goal is required",
		}
	}

	template := strings.ToLower(strings.TrimSpace(req.Template))
	if template == "" {
		template = "feature"
	}
	if template != "bug" && template != "feature" {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: fmt.Sprintf("invalid template %q: must be \"bug\" or \"feature\"", req.Template),
		}
	}
	if template == "bug" && req.EnableDesign {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: "bug template does not support enable_design=true",
		}
	}
	if req.PauseAfterDesign && !req.EnableDesign {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: "pause_after_design requires enable_design=true",
		}
	}
	baseRef := strings.TrimSpace(req.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}

	repoPath, err := config.ExpandPath(rawRepoPath)
	if err != nil {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeUnsafeConfig,
			Message: fmt.Sprintf("resolve repo path for alias %q failed", repoAlias),
			Cause:   err,
		}
	}
	taskCfg, err := config.Load(repoPath)
	if err != nil {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeUnsafeConfig,
			Message: fmt.Sprintf("load repo config for alias %q failed", repoAlias),
			Cause:   err,
		}
	}
	taskCfg.RunsRoot = a.runsRoot

	eng, err := a.engineFactory(taskCfg)
	if err != nil {
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeUnsafeConfig,
			Message: "construct task engine failed",
			Cause:   err,
		}
	}

	now := time.Now()
	var st state.TaskState
	var initErr error
	for suffix := 0; suffix < 100; suffix++ {
		taskID := formatGeneratedTaskID(repoAlias, now, suffix)
		if reserved != nil {
			taskID = reserved.id
		}
		if !safeTaskIDRe.MatchString(taskID) {
			return state.TaskState{}, &engine.EngineError{
				Kind:    engine.ErrKindUsageOrConfig,
				Code:    engine.CodeInvalidInput,
				Message: fmt.Sprintf("generated task_id %q is invalid", taskID),
			}
		}
		if _, statErr := os.Lstat(filepath.Join(a.runsRoot, taskID)); !errors.Is(statErr, os.ErrNotExist) {
			if reserved != nil {
				return state.TaskState{}, fmt.Errorf("reserved task path unavailable: %s", taskID)
			}
			if statErr == nil {
				continue
			}
			return state.TaskState{}, statErr
		}
		initReq := engine.InitRequest{
			TaskID:            taskID,
			Title:             req.Title,
			OrigRepo:          repoPath,
			BaseSHA:           baseRef,
			Template:          template,
			EnableDesignStage: req.EnableDesign,
			PauseAfterDesign:  req.PauseAfterDesign,
			Goal:              goal,
			TestCmd:           strings.TrimSpace(req.TestCmd),
			HookEnv:           req.HookEnv,
		}
		if reserved != nil {
			initReq.DiscussionSource = &reserved.source
			initReq.NonGoals = reserved.nonGoals
			initReq.AcceptanceCriteria = reserved.acceptance
			if err := reserved.beforeInit(taskCfg, repoPath); err != nil {
				return state.TaskState{}, err
			}
		}
		st, initErr = eng.Init(initReq)
		if reserved != nil {
			if initErr != nil {
				return st, initErr
			}
			if err := reserved.afterInit(st); err != nil {
				return st, err
			}
		}
		if initErr == nil {
			break
		}
		if errors.Is(initErr, os.ErrExist) {
			continue
		}
		return state.TaskState{}, initErr
	}
	if st.TaskID == "" {
		if initErr != nil {
			return state.TaskState{}, initErr
		}
		return state.TaskState{}, &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeInvalidInput,
			Message: fmt.Sprintf("unable to allocate unique task_id for alias %q", repoAlias),
		}
	}

	a.jobs.mu.Lock()
	if a.jobs.shuttingDown {
		a.jobs.mu.Unlock()
		return st, ErrShuttingDown
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	job := &activeJob{cancel: cancel, done: make(chan struct{})}
	a.jobs.active[st.TaskID] = job
	a.jobs.wg.Add(1)
	a.jobs.mu.Unlock()

	earlyErrCh := make(chan error, 1)
	go func() {
		defer func() {
			cancel()
			a.jobs.mu.Lock()
			if cur, ok := a.jobs.active[st.TaskID]; ok && cur == job {
				delete(a.jobs.active, st.TaskID)
			}
			a.jobs.mu.Unlock()
			close(job.done)
			a.jobs.wg.Done()
		}()
		_, runErr := eng.Run(jobCtx, st.TaskID)
		if runErr != nil {
			slog.Warn("serve: async run ended with error", "task_id", st.TaskID, "error", runErr)
		}
		earlyErrCh <- runErr
	}()

	if a.preflightWait <= 0 {
		return st, nil
	}
	timer := time.NewTimer(a.preflightWait)
	defer timer.Stop()
	select {
	case runErr := <-earlyErrCh:
		return st, runErr
	case <-timer.C:
		return st, nil
	}
}

func formatGeneratedTaskID(alias string, now time.Time, suffix int) string {
	base := fmt.Sprintf("%s-%s", alias, now.Format("20060102-150405"))
	if suffix <= 0 {
		return base
	}
	return fmt.Sprintf("%s-%02d", base, suffix)
}

// Ignore synchronously records a finding disposition via engine.Ignore.
func (a *ActionService) Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error) {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return state.TaskState{}, err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	return eng.Ignore(taskID, reportAttemptID, findingID, reason)
}

// SubmitDecisionAndResume atomically records human feedback into decision.md and immediately
// starts an asynchronous resume so the engine re-runs from the invalidated stage (e.g. design).
func (a *ActionService) SubmitDecisionAndResume(taskID, feedback string) error {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	if _, err := eng.UpdateDecision(taskID, feedback); err != nil {
		return err
	}
	return a.StartResume(taskID, "")
}

// SteerAndResume atomically records code-level human guidance (and optional local test failure
// excerpt) into guidance.md, grants +1 revision round when requested, and resumes from StageDev
// while preserving any approved design.md.
func (a *ActionService) SteerAndResume(taskID string, opts engine.SteerOptions) error {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	if _, err := eng.SteerTask(taskID, opts); err != nil {
		return err
	}
	return a.StartResume(taskID, state.StageDev)
}

// Export synchronously rebuilds and verifies candidate.patch via engine.Export.
func (a *ActionService) Export(taskID string, force bool) (engine.ExportResult, error) {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return engine.ExportResult{}, err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	return eng.Export(taskID, force)
}

// CommitLocal merges and commits a completed verified task locally in orig_repo (never pushing).
func (a *ActionService) CommitLocal(taskID string, opts engine.CommitOptions) (engine.CommitResult, error) {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return engine.CommitResult{}, err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	return eng.CommitLocal(taskID, opts)
}

// Cancel stops an actively running in-process run/resume job managed by this serve process.
func (a *ActionService) Cancel(taskID string) error {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return err
	}
	if !a.jobs.Cancel(taskID) {
		return ErrNotManaged
	}
	return nil
}

// StartResume validates task state, constructs a task-scoped Engine from st.OrigRepo, checks lock
// contention, and launches engine.Resume in a background goroutine managed by JobManager.
func (a *ActionService) StartResume(taskID, fromStage string) error {
	return a.StartResumeWithOptions(taskID, engine.ResumeOptions{FromStage: fromStage})
}

// StartResumeWithOptions validates task state, constructs a task-scoped Engine from st.OrigRepo,
// checks lock contention, and launches engine.ResumeWithOptions in a background goroutine.
func (a *ActionService) StartResumeWithOptions(taskID string, opts engine.ResumeOptions) error {
	taskDir, err := resolveTaskDir(a.runsRoot, taskID)
	if err != nil {
		return err
	}
	fromStage := strings.TrimSpace(opts.FromStage)
	opts.FromStage = fromStage
	if fromStage != "" && !state.IsValidStage(fromStage) {
		return &engine.EngineError{
			Kind:    engine.ErrKindSafetyIntercept,
			Code:    engine.CodeInvalidResumeFrom,
			Message: fmt.Sprintf("invalid resume stage %q", fromStage),
		}
	}

	// Fast in-process dedupe before touching config or lock.
	a.jobs.mu.Lock()
	if a.jobs.shuttingDown {
		a.jobs.mu.Unlock()
		return ErrShuttingDown
	}
	if _, exists := a.jobs.active[taskID]; exists {
		a.jobs.mu.Unlock()
		return ErrAlreadyRunning
	}
	a.jobs.mu.Unlock()

	// Dynamically load task-specific config from st.OrigRepo (preserving global RunsRoot & Q-008).
	roEngine := engine.New(a.baseCfg, nil, nil)
	st, err := roEngine.Status(taskID)
	if err != nil {
		return err
	}
	taskCfg, err := config.Load(st.OrigRepo)
	if err != nil {
		return &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeUnsafeConfig,
			Message: "load task orig_repo config failed",
			Cause:   err,
		}
	}
	taskCfg.RunsRoot = a.runsRoot

	eng, err := a.engineFactory(taskCfg)
	if err != nil {
		return &engine.EngineError{
			Kind:    engine.ErrKindUsageOrConfig,
			Code:    engine.CodeUnsafeConfig,
			Message: "construct task engine failed",
			Cause:   err,
		}
	}

	// Non-blocking flock preflight to surface external CLI lock contention immediately as 409.
	preflightLock, err := engine.AcquireTaskLock(taskDir, "serve-resume-preflight", "", time.Now())
	if err != nil {
		return err
	}
	_ = preflightLock.Release()

	// Atomically claim the in-process slot.
	a.jobs.mu.Lock()
	if a.jobs.shuttingDown {
		a.jobs.mu.Unlock()
		return ErrShuttingDown
	}
	if _, exists := a.jobs.active[taskID]; exists {
		a.jobs.mu.Unlock()
		return ErrAlreadyRunning
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	job := &activeJob{cancel: cancel, done: make(chan struct{})}
	a.jobs.active[taskID] = job
	a.jobs.wg.Add(1)
	a.jobs.mu.Unlock()

	earlyErrCh := make(chan error, 1)
	go func() {
		defer func() {
			cancel()
			a.jobs.mu.Lock()
			if cur, ok := a.jobs.active[taskID]; ok && cur == job {
				delete(a.jobs.active, taskID)
			}
			a.jobs.mu.Unlock()
			close(job.done)
			a.jobs.wg.Done()
		}()
		_, runErr := eng.ResumeWithOptions(jobCtx, taskID, opts)
		if runErr != nil {
			slog.Warn("serve: async resume ended with error", "task_id", taskID, "from", fromStage, "rebind_models", opts.RebindModels, "error", runErr)
		}
		earlyErrCh <- runErr
	}()

	if a.preflightWait <= 0 {
		return nil
	}
	timer := time.NewTimer(a.preflightWait)
	defer timer.Stop()
	select {
	case runErr := <-earlyErrCh:
		return runErr
	case <-timer.C:
		return nil
	}
}

// mapActionError maps engine and serve errors to canonical HTTP status codes (docs/TECH_DESIGN.md §7.4).
func mapActionError(err error) (status int, code string, message string) {
	if err == nil {
		return http.StatusOK, "", ""
	}
	if isNotFound(err) || errors.Is(err, os.ErrNotExist) {
		return http.StatusNotFound, "NOT_FOUND", "task not found"
	}
	if errors.Is(err, ErrAlreadyRunning) {
		return http.StatusConflict, engine.CodeTaskLocked, err.Error()
	}
	if errors.Is(err, ErrShuttingDown) {
		return http.StatusServiceUnavailable, "SHUTTING_DOWN", err.Error()
	}
	if errors.Is(err, ErrNotManaged) {
		return http.StatusConflict, "NOT_MANAGED", err.Error()
	}
	var ee *engine.EngineError
	if errors.As(err, &ee) {
		switch ee.Code {
		case engine.CodeTaskLocked,
			engine.CodeProcessGuard,
			engine.CodeResumeRequired,
			engine.CodeInvalidResumeFrom,
			engine.CodeRoleNotAdmitted,
			engine.CodeModelNotDistinct,
			engine.CodeModelUnknown,
			engine.CodeModelDrifted:
			return http.StatusConflict, ee.Code, ee.Error()
		case engine.CodeBudgetExhausted,
			engine.CodeRevisionExhausted,
			engine.CodeStageBlocked,
			engine.CodeTestsFailed,
			engine.CodePatchVerifyFailed,
			engine.CodeCommitFailed,
			engine.CodeCommitTargetDirty,
			engine.CodeTamperDetected,
			engine.CodeValidationFailed:
			return http.StatusUnprocessableEntity, ee.Code, ee.Error()
		case engine.CodeInvalidInput, engine.CodeUnsafeConfig:
			return http.StatusBadRequest, ee.Code, ee.Error()
		}
	}
	return http.StatusInternalServerError, "INTERNAL_ERROR", err.Error()
}
