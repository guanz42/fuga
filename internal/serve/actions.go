package serve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

// ErrAlreadyRunning is returned when a task already has an active in-process resume job.
var ErrAlreadyRunning = errors.New("resume already running for this task")

// ErrShuttingDown is returned when a new resume is requested while serve is shutting down.
var ErrShuttingDown = errors.New("server is shutting down")

// EngineFactory builds a task-scoped workflow Engine from a resolved task config.
type EngineFactory func(cfg config.Config) (*engine.Engine, error)

// DefaultEngineFactory constructs real dev and review providers matching cmd/fuga/main.go.
func DefaultEngineFactory(cfg config.Config) (*engine.Engine, error) {
	dev, err := provider.NewFromConfig(provider.RoleDev, cfg.DevProvider)
	if err != nil {
		return nil, err
	}
	reviewer, err := provider.NewFromConfig(provider.RoleReview, cfg.ReviewProvider)
	if err != nil {
		return nil, err
	}
	return engine.New(cfg, dev, reviewer, func(opts *engine.Options) {
		opts.SkipConfigReload = true
	}), nil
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
// (R-AC-05 / TECH_DESIGN_v0.2.md §5.2).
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

// CommandService exposes the controlled remote read/write operations shared by the HTTP write
// endpoints and the Feishu long-connection command dispatcher.
type CommandService interface {
	ListTasks() ([]TaskSummary, error)
	TaskDetail(taskID string) (TaskDetail, error)
	Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error)
	Export(taskID string, force bool) (engine.ExportResult, error)
	StartResume(taskID, fromStage string) error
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

// Ignore synchronously records a finding disposition via engine.Ignore.
func (a *ActionService) Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error) {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return state.TaskState{}, err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	return eng.Ignore(taskID, reportAttemptID, findingID, reason)
}

// Export synchronously rebuilds and verifies candidate.patch via engine.Export.
func (a *ActionService) Export(taskID string, force bool) (engine.ExportResult, error) {
	if _, err := resolveTaskDir(a.runsRoot, taskID); err != nil {
		return engine.ExportResult{}, err
	}
	eng := engine.New(a.baseCfg, nil, nil)
	return eng.Export(taskID, force)
}

// StartResume validates task state, constructs a task-scoped Engine from st.OrigRepo, checks lock
// contention, and launches engine.Resume in a background goroutine managed by JobManager.
func (a *ActionService) StartResume(taskID, fromStage string) error {
	taskDir, err := resolveTaskDir(a.runsRoot, taskID)
	if err != nil {
		return err
	}
	fromStage = strings.TrimSpace(fromStage)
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
		_, runErr := eng.Resume(jobCtx, taskID, fromStage)
		if runErr != nil {
			slog.Warn("serve: async resume ended with error", "task_id", taskID, "from", fromStage, "error", runErr)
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

// mapActionError maps engine and serve errors to canonical HTTP status codes (TECH_DESIGN_v0.2.md §5.3).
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
			engine.CodeTamperDetected,
			engine.CodeValidationFailed:
			return http.StatusUnprocessableEntity, ee.Code, ee.Error()
		case engine.CodeInvalidInput, engine.CodeUnsafeConfig:
			return http.StatusBadRequest, ee.Code, ee.Error()
		}
	}
	return http.StatusInternalServerError, "INTERNAL_ERROR", err.Error()
}
