package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

// initGitRepo creates a minimal Git repo with one committed file and returns (repoDir, baseSHA).
func initGitRepo(t *testing.T, base string) (string, string) {
	t.Helper()
	repo := filepath.Join(base, "orig-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write app.txt: %v", err)
	}
	runGit("add", "app.txt")
	runGit("commit", "-m", "init")
	return repo, runGit("rev-parse", "HEAD")
}

// setupRealTask initializes a genuine isolated Fuga task via engine.Init so ignore/export/resume
// exercise the real engine, gitops, and flock code paths.
func setupRealTask(t *testing.T) (homeDir, runsRoot, origRepo, taskID, taskDir string) {
	t.Helper()
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	sysTmp := filepath.Join(base, "systmp")
	runsRoot = filepath.Join(base, "runs")
	for _, d := range []string{homeDir, sysTmp, runsRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", sysTmp)

	origRepo, baseSHA := initGitRepo(t, base)

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev-m"}
	rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "rev-m"}
	eng := engine.New(cfg, dev, rev)
	st, err := eng.Init(engine.InitRequest{
		TaskID:   "task-act",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "fix bug",
		TestCmd:  "echo 'PASS 1 test'",
	})
	if err != nil {
		t.Fatalf("engine.Init: %v", err)
	}
	return homeDir, runsRoot, origRepo, st.TaskID, eng.TaskDir(st.TaskID)
}

// blockingFakeProvider blocks in Run until ctx is cancelled, signalling startedCh on entry.
type blockingFakeProvider struct {
	name      string
	role      provider.Role
	model     string
	startedCh chan struct{}
	exitedCh  chan struct{}
}

func (p *blockingFakeProvider) Name() string { return p.name }
func (p *blockingFakeProvider) Capabilities() provider.RoleCapabilities {
	if p.role == provider.RoleDev {
		return provider.RoleCapabilities{CanWriteWorkspace: true}
	}
	return provider.RoleCapabilities{CanReadOnlyReview: true}
}
func (p *blockingFakeProvider) Probe(_ context.Context, req provider.ProbeRequest) (provider.ModelIdentity, error) {
	return provider.ModelIdentity{
		CLI:            p.name,
		Version:        "1.0.0",
		RequestedModel: req.RequestedModel,
		RawModel:       p.model,
		ActualModel:    p.model,
		MetadataSource: "fake",
	}, nil
}
func (p *blockingFakeProvider) Run(ctx context.Context, _ provider.RunRequest) (provider.RunResult, error) {
	if p.startedCh != nil {
		select {
		case <-p.startedCh:
		default:
			close(p.startedCh)
		}
	}
	defer func() {
		if p.exitedCh != nil {
			select {
			case <-p.exitedCh:
			default:
				close(p.exitedCh)
			}
		}
	}()
	<-ctx.Done()
	return provider.RunResult{ExitCode: 130}, ctx.Err()
}

func TestActionIgnoreAndAmbiguousReportMapping(t *testing.T) {
	_, runsRoot, _, taskID, taskDir := setupRealTask(t)

	// Cut a real checkpoint and attach two reviews containing F-001 (one superseded in history, one active).
	repoDir := filepath.Join(taskDir, "repo")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatalf("edit app.txt: %v", err)
	}
	chkSHA, chkTree, err := gitops.CreateCheckpointCommit(repoDir, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}

	st, err := state.Load(taskDir)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	st.Version = 1
	st.TaskStatus = state.TaskWaitingUser
	st.CheckpointSHA = chkSHA
	st.CheckpointTree = chkTree
	st.CandidateAvailable = true
	st.CompletedStages[state.StageDev] = true
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID:          "rev-att-2",
		Version:            1,
		ReportPath:         "reviews/code-2.json",
		TargetHash:         chkSHA,
		ReviewerModel:      "claude-sonnet",
		Valid:              true,
		BlockingFindingIDs: []string{"F-001"},
	}
	st.StageHistory = []state.StageRecord{
		{
			AttemptID:  "rev-att-1",
			Stage:      state.StageReview,
			Result:     state.StageResultNeedsFix,
			ReportPath: "reviews/code-1.json",
		},
	}
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	rep := `{"reviewer_model":"claude-sonnet","checkpoint_sha":"` + chkSHA + `","summary":"s","findings":[{"id":"F-001","severity":"HIGH","location":{"file":"app.txt"},"claim":"issue","evidence":"e","suggestion":"fix","status":"OPEN"}]}`
	writeReviewReport(t, taskDir, "reviews/code-1.json", rep)
	writeReviewReport(t, taskDir, "reviews/code-2.json", rep)

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	actions := NewActionService(cfg, runsRoot, nil, nil)
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
		PollInterval:   time.Hour,
		Actions:        actions,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// Without --report, F-001 is ambiguous across rev-att-1 and rev-att-2 -> HTTP 400.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/ignore",
		strings.NewReader(`{"finding_id":"F-001","reason":"accepted"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous ignore status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "--report") {
		t.Errorf("ambiguous error should hint --report: %s", rec.Body.String())
	}

	// With explicit report attempt_id -> HTTP 200 and recorded in state.json.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/ignore",
		strings.NewReader(`{"finding_id":"F-001","reason":"accepted risk","report":"rev-att-2"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("explicit report ignore status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	after, err := state.Load(taskDir)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if !after.HasIgnoredFinding(state.StageReview, chkSHA, "rev-att-2", "F-001") {
		t.Fatalf("expected F-001 to be ignored in state.json")
	}
}

func TestActionExportForcePreservesQ005Status(t *testing.T) {
	_, runsRoot, _, taskID, taskDir := setupRealTask(t)

	repoDir := filepath.Join(taskDir, "repo")
	if err := os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatalf("edit app.txt: %v", err)
	}
	chkSHA, chkTree, err := gitops.CreateCheckpointCommit(repoDir, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}
	st, err := state.Load(taskDir)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	st.Version = 1
	st.TaskStatus = state.TaskWaitingUser
	st.QualityStatus = state.QualityFailed
	st.CheckpointSHA = chkSHA
	st.CheckpointTree = chkTree
	st.CandidateAvailable = true
	st.CompletedStages[state.StageDev] = true
	st.Evidence.Test = &state.TestEvidence{
		AttemptID:         "test-1",
		Version:           1,
		CheckpointSHA:     chkSHA,
		TestCmdHash:       st.Hashes.TestCmd,
		TestRuleHash:      st.Hashes.TestRule,
		ExitCode:          1,
		Consistent:        true,
		Passed:            false,
		ExecutedConfirmed: true,
	}
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
		PollInterval:   time.Hour,
		Actions:        NewActionService(cfg, runsRoot, nil, nil),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// Non-force export on failed candidate -> 422.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/export", strings.NewReader(`{"force":false}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-force export status = %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}

	// Force export -> 200, patch verified, Q-005: task_status=WAITING_USER & quality_status=FAILED preserved.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/export", strings.NewReader(`{"force":true}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("force export status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		PatchPath     string `json:"patch_path"`
		TaskStatus    string `json:"task_status"`
		QualityStatus string `json:"quality_status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode export resp: %v", err)
	}
	if resp.TaskStatus != state.TaskWaitingUser || resp.QualityStatus != state.QualityFailed {
		t.Errorf("Q-005 violated: task_status=%q quality_status=%q", resp.TaskStatus, resp.QualityStatus)
	}
	if _, err := os.Stat(resp.PatchPath); err != nil {
		t.Errorf("exported patch missing at %q: %v", resp.PatchPath, err)
	}
}

func TestActionAsyncResumeDynamicConfigConflictAndGracefulShutdown(t *testing.T) {
	_, runsRoot, origRepo, taskID, taskDir := setupRealTask(t)

	// Place a project-level .fuga.json in origRepo to verify StartResume loads orig_repo config dynamically.
	if err := os.WriteFile(filepath.Join(origRepo, ".fuga.json"),
		[]byte(`{"dev_provider":{"model":"custom-repo-dev-model"}}`), 0o644); err != nil {
		t.Fatalf("write .fuga.json: %v", err)
	}

	startedCh := make(chan struct{})
	exitedCh := make(chan struct{})
	var seenDevModel atomic.Value
	factory := func(taskCfg config.Config) (*engine.Engine, error) {
		seenDevModel.Store(taskCfg.DevProvider.Model)
		dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev-m", startedCh: startedCh, exitedCh: exitedCh}
		rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "rev-m"}
		return engine.New(taskCfg, dev, rev, func(opts *engine.Options) {
			opts.SkipConfigReload = true
		}), nil
	}

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	actions := NewActionService(cfg, runsRoot, factory, nil)
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
		PollInterval:   time.Hour,
		Actions:        actions,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h := srv.Handler()

	// 1. Invalid --from stage rejected synchronously with 409.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/resume", strings.NewReader(`{"from":"bogus"}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("invalid from status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. External CLI lock held -> 409 Conflict without touching state.json.
	extLock, err := engine.AcquireTaskLock(taskDir, "cli-run", "boot-1", time.Now())
	if err != nil {
		t.Fatalf("AcquireTaskLock: %v", err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/resume", strings.NewReader(`{}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		_ = extLock.Release()
		t.Fatalf("externally locked resume status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	_ = extLock.Release()

	// 3. Valid async resume -> 202 Accepted, loads orig_repo .fuga.json model, and enters provider.Run.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/resume", strings.NewReader(`{}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("async resume status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("async resume did not invoke provider.Run")
	}
	if got, _ := seenDevModel.Load().(string); got != "custom-repo-dev-model" {
		t.Errorf("dynamic orig_repo config not loaded: dev_provider.model = %q", got)
	}

	// 4. Duplicate concurrent resume on same task -> 409 Conflict.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks/"+taskID+"/resume", strings.NewReader(`{}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("concurrent resume status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}

	// 5. Graceful shutdown cancels active resume and waits until provider exits cleanly (R-AC-05).
	if err := actions.Jobs().CancelAllAndWait(5 * time.Second); err != nil {
		t.Fatalf("CancelAllAndWait: %v", err)
	}
	select {
	case <-exitedCh:
	default:
		t.Fatalf("CancelAllAndWait returned before provider exited")
	}
	if actions.Jobs().IsActive(taskID) {
		t.Errorf("job still marked active after CancelAllAndWait")
	}
}

func TestMapActionErrorTable(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"not found", errNotFound, http.StatusNotFound},
		{"already running", ErrAlreadyRunning, http.StatusConflict},
		{"task locked", &engine.EngineError{Code: engine.CodeTaskLocked, Message: "locked"}, http.StatusConflict},
		{"process guard", &engine.EngineError{Code: engine.CodeProcessGuard, Message: "alive"}, http.StatusConflict},
		{"invalid from", &engine.EngineError{Code: engine.CodeInvalidResumeFrom, Message: "bad"}, http.StatusConflict},
		{"model drifted", &engine.EngineError{Code: engine.CodeModelDrifted, Message: "drift"}, http.StatusConflict},
		{"stage blocked", &engine.EngineError{Code: engine.CodeStageBlocked, Message: "blocked"}, http.StatusUnprocessableEntity},
		{"budget exhausted", &engine.EngineError{Code: engine.CodeBudgetExhausted, Message: "budget"}, http.StatusUnprocessableEntity},
		{"invalid input", &engine.EngineError{Code: engine.CodeInvalidInput, Message: "bad"}, http.StatusBadRequest},
		{"unsafe config", &engine.EngineError{Code: engine.CodeUnsafeConfig, Message: "unsafe"}, http.StatusBadRequest},
		{"unknown internal", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, _, _ := mapActionError(tc.err)
			if status != tc.wantStatus {
				t.Errorf("mapActionError(%v) = %d, want %d", tc.err, status, tc.wantStatus)
			}
		})
	}
}

func TestActionServiceCreateAndStart(t *testing.T) {
	base := t.TempDir()
	homeDir := filepath.Join(base, "home")
	sysTmp := filepath.Join(base, "systmp")
	runsRoot := filepath.Join(base, "runs")
	for _, d := range []string{homeDir, sysTmp, runsRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", sysTmp)

	origRepo, _ := initGitRepo(t, base)
	// Repo-level .fuga.json declares custom default_test_cmd, pre_context hooks, and attempts to
	// override runs_root (which CreateAndStart must override back to serve's runsRoot).
	otherRuns := filepath.Join(base, "ignored-runs")
	repoCfgJSON := `{
  "runs_root": "` + filepath.ToSlash(otherRuns) + `",
  "default_test_cmd": "go test ./internal/serve/...",
  "hooks": {
    "pre_context": [{"name": "ctx", "cmd": "echo repo-hook-ok"}]
  },
  "dev_provider": {"model": "repo-dev-m"}
}`
	if err := os.WriteFile(filepath.Join(origRepo, ".fuga.json"), []byte(repoCfgJSON), 0o644); err != nil {
		t.Fatalf("write .fuga.json: %v", err)
	}

	startedCh := make(chan struct{}, 1)
	exitedCh := make(chan struct{}, 1)
	var seenCfg atomic.Value

	baseCfg := config.Default()
	baseCfg.RunsRoot = runsRoot
	baseCfg.Remote.AllowedRepos = map[string]string{
		"zeta": origRepo,
		"fuga": origRepo,
	}

	factory := func(taskCfg config.Config) (*engine.Engine, error) {
		seenCfg.Store(taskCfg)
		dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev-m", startedCh: startedCh, exitedCh: exitedCh}
		rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "rev-m"}
		return engine.New(taskCfg, dev, rev, func(opts *engine.Options) {
			opts.SkipConfigReload = true
		}), nil
	}

	actions := NewActionService(baseCfg, runsRoot, factory, nil)

	// AllowedRepoAliases returns sorted aliases.
	aliases := actions.AllowedRepoAliases()
	if len(aliases) != 2 || aliases[0] != "fuga" || aliases[1] != "zeta" {
		t.Fatalf("AllowedRepoAliases() = %v, want [fuga zeta]", aliases)
	}

	// Disallowed alias -> CodeInvalidInput.
	if _, err := actions.CreateAndStart(CreateTaskRequest{RepoAlias: "unknown", Goal: "hi"}); err == nil {
		t.Fatalf("expected error for unknown alias")
	} else {
		var ee *engine.EngineError
		if !errors.As(err, &ee) || ee.Code != engine.CodeInvalidInput {
			t.Errorf("unknown alias error = %v, want CodeInvalidInput", err)
		}
	}

	// bug + enable_design -> CodeInvalidInput.
	if _, err := actions.CreateAndStart(CreateTaskRequest{RepoAlias: "fuga", Template: "bug", EnableDesign: true, Goal: "hi"}); err == nil {
		t.Fatalf("expected error for bug + enable_design")
	} else {
		var ee *engine.EngineError
		if !errors.As(err, &ee) || ee.Code != engine.CodeInvalidInput {
			t.Errorf("bug+design error = %v, want CodeInvalidInput", err)
		}
	}

	// Valid CreateAndStart initializes under runsRoot, inherits repo .fuga.json, and launches Run async.
	st, err := actions.CreateAndStart(CreateTaskRequest{
		RepoAlias: "fuga",
		Goal:      "implement mobile form",
		HookEnv:   map[string]string{"FUGA_TARGET_FILES": "internal/serve/**"},
	})
	if err != nil {
		t.Fatalf("CreateAndStart: %v", err)
	}
	if !strings.HasPrefix(st.TaskID, "fuga-") {
		t.Errorf("TaskID = %q, want prefix fuga-", st.TaskID)
	}
	if st.Template != "feature" {
		t.Errorf("Template = %q, want default feature", st.Template)
	}
	if st.HookEnv["FUGA_TARGET_FILES"] != "internal/serve/**" {
		t.Errorf("HookEnv = %+v", st.HookEnv)
	}

	// Verify task directory is inside serve's runsRoot (not repo's otherRuns) and task.md inherited default_test_cmd.
	taskDir := filepath.Join(runsRoot, st.TaskID)
	taskMD, err := os.ReadFile(filepath.Join(taskDir, "task.md"))
	if err != nil {
		t.Fatalf("read task.md in serve runsRoot: %v", err)
	}
	if !strings.Contains(string(taskMD), "go test ./internal/serve/...") {
		t.Errorf("task.md did not inherit repo default_test_cmd: %s", string(taskMD))
	}

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("CreateAndStart did not invoke provider.Run asynchronously")
	}

	gotCfg, ok := seenCfg.Load().(config.Config)
	if !ok {
		t.Fatalf("engineFactory was not called")
	}
	if gotCfg.RunsRoot != runsRoot {
		t.Errorf("taskCfg.RunsRoot = %q, want locked %q", gotCfg.RunsRoot, runsRoot)
	}
	if len(gotCfg.Hooks.PreContext) != 1 || gotCfg.Hooks.PreContext[0].Name != "ctx" {
		t.Errorf("repo hooks not inherited: %+v", gotCfg.Hooks)
	}
	if gotCfg.DevProvider.Model != "repo-dev-m" {
		t.Errorf("repo dev_provider.model not inherited: %q", gotCfg.DevProvider.Model)
	}

	// Graceful shutdown cancels async Run and waits cleanly.
	if err := actions.Jobs().CancelAllAndWait(5 * time.Second); err != nil {
		t.Fatalf("CancelAllAndWait: %v", err)
	}
	select {
	case <-exitedCh:
	default:
		t.Fatalf("CancelAllAndWait returned before provider exited")
	}

	// Subsequent CreateAndStart while shutting down -> ErrShuttingDown.
	if _, err := actions.CreateAndStart(CreateTaskRequest{RepoAlias: "fuga", Goal: "late"}); !errors.Is(err, ErrShuttingDown) {
		t.Errorf("CreateAndStart after shutdown = %v, want ErrShuttingDown", err)
	}
}
