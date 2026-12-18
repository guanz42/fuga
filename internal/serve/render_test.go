package serve

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"fuga/internal/engine"
	"fuga/internal/state"
)

// writeReviewReport writes a findings.json/design-review.json report into taskDir and returns its
// relative path, so review evidence can be validated.
func writeReviewReport(t *testing.T, taskDir, relPath, content string) {
	t.Helper()
	full := filepath.Join(taskDir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir report: %v", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
}

func TestSSRRendersIndexAndDetailAndAuthorize(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-render", "2026-12-01T10:00:00Z")
	st.CheckpointSHA = "checkpoint"
	st.Evidence.Test = &state.TestEvidence{CheckpointSHA: st.CheckpointSHA, AttemptID: "a1", ExitCode: 0, Passed: true, Consistent: true, ExecutedConfirmed: true}
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-render", TransitionSeq: 1, Event: "stage_started", Stage: state.StageDev, TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
	)
	h := srv.Handler()

	// GET / renders the index with the task link.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "task-render") || !strings.Contains(body, "/tasks/task-render") {
		t.Errorf("index missing task link; body=%q", body)
	}

	// GET /tasks/{id} renders the detail page including evidence + timeline container.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/task-render", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tasks status = %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "实时") || !strings.Contains(body, `id="timeline"`) {
		t.Errorf("detail missing timeline container; body=%q", body)
	}
	if !strings.Contains(body, "验证命令退出码") || !strings.Contains(body, `<div class="metric-value mono">0</div>`) {
		t.Errorf("detail missing test evidence; body=%q", body)
	}
	// executed count nil must render honestly as unknown (never 0).
	if st.Evidence.Test.ExecutedCount == nil && !strings.Contains(body, `<div class="metric-value mono">unknown</div>`) {
		t.Errorf("detail should render 'unknown' for nil count; body=%q", body)
	}

	attr := regexp.MustCompile("data-i18n=\"([^\"]+)\"").FindStringSubmatch(body)
	if len(attr) != 2 {
		t.Fatal("missing data-i18n on detail page")
	}
	var payload consoleI18n
	if err := json.Unmarshal([]byte(html.UnescapeString(attr[1])), &payload); err != nil {
		t.Fatalf("cannot decode rendered data-i18n: %v", err)
	}
	if payload.Labels["taskStatus"]["FAILED"] != "任务失败" || payload.Labels["qualityStatus"]["FAILED"] != "质量未通过" ||
		!strings.Contains(payload.Labels["reason"][state.ReasonVerificationCommandMissing], "缺少验证命令") {
		t.Errorf("unexpected label domains: %+v", payload.Labels)
	}
	for _, err := range []error{errNotFound, os.ErrNotExist, ErrAlreadyRunning, ErrShuttingDown, os.ErrPermission} {
		_, code, _ := mapActionError(err)
		if payload.ActionErrors[code] == "" {
			t.Errorf("operation error %s missing from localized payload", code)
		}
	}
	for _, code := range []string{
		engine.CodeInvalidInput, engine.CodeUnsafeConfig, engine.CodeTaskLocked, engine.CodeProcessGuard,
		engine.CodeInvalidResumeFrom, engine.CodeResumeRequired, engine.CodeRoleNotAdmitted, engine.CodeModelNotDistinct,
		engine.CodeModelUnknown, engine.CodeModelDrifted, engine.CodeBudgetExhausted, engine.CodeRevisionExhausted,
		engine.CodeStageBlocked, engine.CodeTestsFailed, engine.CodePatchVerifyFailed, engine.CodeTamperDetected,
		engine.CodeValidationFailed, "ACTIONS_DISABLED",
	} {
		got := code
		if code != "ACTIONS_DISABLED" {
			_, got, _ = mapActionError(&engine.EngineError{Code: code})
		}
		if got != code || payload.ActionErrors[got] == "" {
			t.Errorf("operation error %s mapped to %s without its own localized payload", code, got)
		}
	}
	for _, code := range []int{400, 401, 403, 404, 405, 409, 422, 500, 501, 503} {
		if payload.HTTP[code] == "" {
			t.Errorf("missing HTTP fallback for %d", code)
		}
	}

	zero := 0
	st.Evidence.Test.ExecutedCount = &zero
	writeTask(t, runsRoot, st)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/task-render", nil))
	zeroBody := rec.Body.String()
	if !strings.Contains(zeroBody, `<div class="metric-label">真实执行用例数</div><div class="metric-value mono">0</div>`) ||
		!strings.Contains(zeroBody, `<div class="metric-label">已确认执行 / 通过</div><div class="metric-value">否 / 是</div>`) {
		t.Errorf("explicit zero must be distinguished from unknown: %s", zeroBody)
	}

	// /static/console.js is served; /static/layout.html is not.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/console.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Errorf("static console.js: status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/layout.html", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("static layout.html should be 404, got %d", rec.Code)
	}

	// SetAuthorize returning false yields 401.
	srv.SetAuthorize(func(r *http.Request) bool { return false })
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("SetAuthorize(false) should 401, got %d", rec.Code)
	}
}

func TestLoadTaskDetailWithReviewsAndIgnored(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-rev", "2026-12-01T10:00:00Z")
	st.TaskStatus = state.TaskWaitingUser
	st.CheckpointSHA = "cp123"
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID:          "att-1",
		ReportPath:         "reviews/code-1.json",
		TargetHash:         "cp123",
		ReviewerModel:      "reviewer-x",
		Valid:              true,
		BlockingFindingIDs: []string{"F-001", "F-002"},
	}
	st.IgnoredFindings = []state.IgnoredFinding{{
		Stage:           state.StageReview,
		TargetHash:      "cp123",
		ReportAttemptID: "att-1",
		FindingID:       "F-002",
		Status:          "IGNORED",
		Reason:          "accepted risk",
	}}

	reportJSON := `{
  "reviewer_model": "reviewer-x",
  "checkpoint_sha": "cp123",
  "summary": "two blocking findings",
  "findings": [
    {"id": "F-001", "severity": "HIGH", "location": {"file": "a.go"}, "claim": "boom", "evidence": "e", "suggestion": "s", "status": "OPEN"},
    {"id": "F-002", "severity": "CRITICAL", "location": {"file": "b.go"}, "claim": "bang", "evidence": "e", "suggestion": "s", "status": "OPEN"}
  ]
}`
	taskDir := writeTask(t, runsRoot, st)
	writeReviewReport(t, taskDir, "reviews/code-1.json", reportJSON)

	detail, err := LoadTaskDetail(runsRoot, "task-rev", nil)
	if err != nil {
		t.Fatalf("LoadTaskDetail: %v", err)
	}
	if len(detail.ActiveReviews) != 1 {
		t.Fatalf("expected 1 active review, got %d", len(detail.ActiveReviews))
	}
	rev := detail.ActiveReviews[0]
	if rev.AttemptID != "att-1" || len(rev.Findings) != 2 {
		t.Fatalf("unexpected review view: %+v", rev)
	}
	disp := map[string]string{}
	for _, f := range rev.Findings {
		disp[f.ID] = f.Disposition
	}
	if disp["F-001"] != "OPEN" {
		t.Errorf("F-001 disposition = %q, want OPEN", disp["F-001"])
	}
	if disp["F-002"] != "IGNORED" {
		t.Errorf("F-002 disposition = %q, want IGNORED (has ignored finding)", disp["F-002"])
	}
}

func TestSaveServeStatePermissionsAndPrune(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "serve-state.json")

	now := time.Now()
	st := newServeState()
	st.TaskCursors["t1"] = TaskCursor{LastTransitionSeq: 5}
	st.ProcessedEvents["fresh"] = now.Unix()
	st.ProcessedEvents["stale"] = now.Add(-8 * 24 * time.Hour).Unix()
	st.pruneProcessedEvents(now)

	if err := SaveServeState(path, st); err != nil {
		t.Fatalf("SaveServeState: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("serve-state perm = %o, want 0600", perm)
	}

	loaded, err := LoadServeState(path)
	if err != nil {
		t.Fatalf("LoadServeState: %v", err)
	}
	if _, ok := loaded.ProcessedEvents["stale"]; ok {
		t.Errorf("stale processed event should have been pruned")
	}
	if _, ok := loaded.ProcessedEvents["fresh"]; !ok {
		t.Errorf("fresh processed event must be retained")
	}
	if loaded.TaskCursors["t1"].LastTransitionSeq != 5 {
		t.Errorf("cursor not persisted: %+v", loaded.TaskCursors)
	}
}

func TestStartupVsRuntimeTaskEventDelivery(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")

	// Pre-existing historical task with events 1..2.
	hist := mkState("task-hist", "2026-12-01T10:00:00Z")
	hist.TransitionSeq = 2
	writeTask(t, runsRoot, hist,
		state.Event{TS: "t1", TaskID: "task-hist", TransitionSeq: 1},
		state.Event{TS: "t2", TaskID: "task-hist", TransitionSeq: 2},
	)

	fake := NewFakeRouter(0)
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, fake)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	// First launch scan: seeds baseline, must NOT replay history.
	w.tick(context.Background())
	if len(fake.Received()) != 0 {
		t.Fatalf("startup must not replay history, got %d", len(fake.Received()))
	}

	// A new task appears AFTER startup with an immediately-failing sequence: seq1 initialized,
	// seq2 admission_rejected — all within one poll window.
	late := mkState("task-late", "2026-12-05T10:00:00Z")
	late.TransitionSeq = 2
	writeTask(t, runsRoot, late,
		state.Event{TS: "t1", TaskID: "task-late", TransitionSeq: 1, Event: "task_initialized", TaskStatus: state.TaskRunning},
		state.Event{TS: "t2", TaskID: "task-late", TransitionSeq: 2, Event: "admission_rejected", TaskStatus: state.TaskFailed},
	)

	w.tick(context.Background())
	// The runtime task's seq 1 must NOT be swallowed: the cursor must have advanced to seq 2, and the
	// notifiable admission_rejected (seq 2) must have been delivered.
	cursor, ok := w.CursorFor("task-late")
	if !ok || cursor.LastTransitionSeq != 2 {
		t.Fatalf("runtime task cursor = %+v ok=%v, want seq 2 (events must not be swallowed)", cursor, ok)
	}
	var lateSeqs []int64
	for _, n := range fake.Received() {
		if n.TaskID == "task-late" {
			lateSeqs = append(lateSeqs, n.TransitionSeq)
		}
	}
	if len(lateSeqs) != 1 || lateSeqs[0] != 2 {
		t.Fatalf("runtime-created task must notify its admission_rejected (seq 2), got %+v", lateSeqs)
	}
}

// TestLiveSSEPushAndLastEventID verifies the hub pushes new events to an open stream and that
// reconnecting with Last-Event-ID resumes without duplication.
func TestLiveSSEPushAndLastEventID(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-live", "2026-12-01T10:00:00Z")
	taskDir := writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-live", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
	)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/tasks/task-live/events?stream=1", nil)
	req.Header.Set("Accept", "text/event-stream")
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	rec := &syncRecorder{header: make(http.Header), status: 200}
	done := make(chan struct{})
	go func() { h.ServeHTTP(rec, req); close(done) }()

	// Wait for the replayed history frame.
	waitFor(t, func() bool { return strings.Contains(rec.body(), "id: 1") }, 2*time.Second)

	// Publish a live event through the watcher hub.
	srv.Watcher().Hub().publish("task-live", state.Event{TS: "t2", TaskID: "task-live", TransitionSeq: 2, Event: "stage_completed", TaskStatus: state.TaskRunning})
	waitFor(t, func() bool { return strings.Contains(rec.body(), "id: 2") }, 2*time.Second)

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("handler did not stop after cancel")
	}

	// Reconnect with Last-Event-ID: 2 should replay nothing new (no id:3) and not re-emit id:2.
	_ = taskDir
	req2 := httptest.NewRequest(http.MethodGet, "/api/tasks/task-live/events?stream=1", nil)
	req2.Header.Set("Accept", "text/event-stream")
	req2.Header.Set("Last-Event-ID", "2")
	ctx2, cancel2 := context.WithCancel(req2.Context())
	req2 = req2.WithContext(ctx2)
	rec2 := &syncRecorder{header: make(http.Header), status: 200}
	done2 := make(chan struct{})
	go func() { h.ServeHTTP(rec2, req2); close(done2) }()
	time.Sleep(100 * time.Millisecond)
	cancel2()
	<-done2
	if strings.Contains(rec2.body(), "id: ") {
		t.Errorf("Last-Event-ID=2 should replay no frames, got %q", rec2.body())
	}
}

func waitFor(t *testing.T, cond func() bool, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("condition not met within %s", timeout)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestWebEmptyCorruptAndUnreadableReview(t *testing.T) {
	srv, root := newTestServer(t)
	render := func(path string) string {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	if got := render("/"); !strings.Contains(got, "暂无任务") {
		t.Fatal("empty task list missing explanation")
	}
	st := mkState("task-readable", "2026-12-01T10:00:00Z")
	st.CheckpointSHA = "cp"
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID: "report-1", ReportPath: "review.json", TargetHash: "cp", ReviewerModel: "rev", Valid: true,
	}
	taskDir := writeTask(t, root, st)
	corruptPath := filepath.Join(root, "task-unreadable")
	if err := os.Mkdir(corruptPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state.StatePath(corruptPath), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := render("/"); !strings.Contains(got, "任务状态文件无法读取") || !strings.Contains(got, "/tasks/task-readable") {
		t.Fatal("corrupt task must not hide readable tasks")
	}
	if got := render("/tasks/task-readable"); !strings.Contains(got, "评审报告无法读取") || strings.Contains(got, "本轮评审无问题记录") ||
		!strings.Contains(got, "缺少当前快照验证证据") || !strings.Contains(got, "缺少当前快照补丁证据") {
		t.Fatal("missing review and evidence must have distinct messages")
	}
	writeReviewReport(t, taskDir, "review.json", `{"reviewer_model":"rev","checkpoint_sha":"cp","findings":[]}`)
	if got := render("/tasks/task-readable"); !strings.Contains(got, "本轮评审无问题记录") {
		t.Fatal("a readable report without findings must show the findings empty state")
	}
}

func TestSSRDetailAdaptiveStatesRenderCleanly(t *testing.T) {
	tmpl, err := newConsoleTemplates()
	if err != nil {
		t.Fatalf("newConsoleTemplates: %v", err)
	}

	// 1. Index with ActivityPulse, DiffStat, and WaitingUser verdict.
	recIdx := httptest.NewRecorder()
	tmpl.renderIndex(recIdx, []TaskSummary{
		{
			TaskID:        "t-run",
			Title:         "运行中任务",
			RepoAlias:     "fuga",
			TaskStatus:    state.TaskRunning,
			QualityStatus: state.QualityPending,
			CurrentStage:  state.StageDev,
			ActivityPulse: &ActivityPulse{Stage: state.StageDev, Activity: "编辑文件", ToolCalls: 4, ElapsedSec: 18},
		},
		{
			TaskID:             "t-ready",
			Title:              "待合入任务",
			RepoAlias:          "fuga",
			TaskStatus:         state.TaskCompleted,
			QualityStatus:      state.QualityPassed,
			CandidateAvailable: true,
			DiffStat:           &DiffStat{Files: 2, Added: 30, Deleted: 5},
		},
	}, "csrf1", true)
	if recIdx.Code != http.StatusOK || !strings.Contains(recIdx.Body.String(), "待审阅合入") || !strings.Contains(recIdx.Body.String(), "编辑文件") {
		t.Fatalf("index adaptive render failed: code=%d body=%s", recIdx.Code, recIdx.Body.String())
	}

	// 2. Detail across DesignPause, ReviewBlocked, TestFailed, DeliveryPreflight, and PreEngineDraft.
	states := []struct {
		name   string
		detail TaskDetail
		expect string
	}{
		{
			name: "design pause with copilot",
			detail: TaskDetail{
				TaskID:        "t-dp",
				RepoAlias:     "fuga",
				IsDesignPause: true,
				StageTimeline: []StageTimelineItem{{Stage: state.StageDesign, Status: "done"}, {Stage: state.StageDesignReview, Status: "done"}},
				State: state.TaskState{
					TaskID: "t-dp", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending,
					CurrentStage: state.StageDesignReview, PauseAfterDesign: true,
				},
			},
			expect: "设计副驾驶",
		},
		{
			name: "review blocked with forward-fix steer card",
			detail: TaskDetail{
				TaskID: "t-rb",
				State:  state.TaskState{TaskID: "t-rb", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending, CurrentStage: state.StageReview},
				ActiveReviews: []ReviewView{{
					Stage: state.StageReview, AttemptID: "a1", BlockingIDs: []string{"F-1"},
					Findings: []FindingView{{ID: "F-1", Severity: "HIGH", Disposition: "OPEN", Claim: "race"}},
				}},
			},
			expect: "人工介入指引开发修复",
		},
		{
			name: "test failure rescue card",
			detail: TaskDetail{
				TaskID: "t-tf",
				State: state.TaskState{
					TaskID: "t-tf", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityFailed, CurrentStage: state.StageTest,
					Evidence: state.EvidenceState{Test: &state.TestEvidence{AttemptID: "t1", ExitCode: 1, Passed: false}},
				},
			},
			expect: "附带失败日志交回开发修复",
		},
		{
			name: "pre-engine discussion draft mount",
			detail: TaskDetail{
				TaskID:     "disc-1234",
				Discussion: &DiscussionProgress{Phase: "READY", Repo: "fuga", Inputs: 2, Version: 1},
				State:      state.TaskState{TaskID: "disc-1234", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending},
			},
			expect: "embedded-studio-mount",
		},
	}

	for _, tc := range states {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tmpl.renderDetail(rec, tc.detail, "csrf1", true, true)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.expect) {
				t.Fatalf("%s failed: code=%d missing %q", tc.name, rec.Code, tc.expect)
			}
		})
	}
}
