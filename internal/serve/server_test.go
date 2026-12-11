package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	runsRoot := setupRunsRoot(t)
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(runsRoot, "..", "serve-state.json"),
		PollInterval:   time.Hour, // never auto-tick in HTTP tests
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, runsRoot
}

func TestAPIListAndDetail(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-http", "2026-12-01T10:00:00Z")
	st.StageHistory = []state.StageRecord{{
		Stage: state.StageDesign, Result: state.StageResultFailed, AttemptID: "a1",
		ReasonCode: state.ReasonDesignOutputEmpty, Summary: "design output is empty",
	}}
	taskDir := writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-http", TransitionSeq: 1, Stage: state.StageDev, Event: "stage_started", TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
	)
	const delivery = "# Delivery\nEvidence is available in Web."
	if err := os.WriteFile(filepath.Join(taskDir, "delivery.md"), []byte(delivery), 0o600); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// GET /api/tasks
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tasks status = %d", rec.Code)
	}
	var list []TaskSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list) != 1 || list[0].TaskID != "task-http" {
		t.Fatalf("unexpected list: %+v", list)
	}

	// GET /api/tasks/{id}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/task-http", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET detail status = %d body=%s", rec.Code, rec.Body.String())
	}
	var detail TaskDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.TaskID != "task-http" || detail.State.TaskStatus != state.TaskRunning {
		t.Errorf("unexpected detail: %+v", detail)
	}

	if detail.DeliveryMarkdown != delivery {
		t.Errorf("delivery_markdown = %q, want %q", detail.DeliveryMarkdown, delivery)
	}

	if len(detail.State.StageHistory) != 1 || detail.State.StageHistory[0] != st.StageHistory[0] {
		t.Errorf("detail did not preserve the raw attempt: %+v", detail.State.StageHistory)
	}

	// 404 for unknown.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown task status = %d, want 404", rec.Code)
	}
}

func TestAPIEventsJSONAndAfterSeq(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-ev", "2026-12-01T10:00:00Z")
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-ev", TransitionSeq: 1, Event: "a", TaskStatus: state.TaskRunning},
		state.Event{TS: "t2", TaskID: "task-ev", TransitionSeq: 2, Event: "b", TaskStatus: state.TaskRunning},
		state.Event{TS: "t3", TaskID: "task-ev", TransitionSeq: 3, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser,
			ReasonCode: state.ReasonVerificationCommandMissing, Summary: "verification command is empty"},
	)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/task-ev/events?after_seq=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var events []state.Event
	if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(events) != 2 || events[0].TransitionSeq != 2 || events[1].TransitionSeq != 3 {
		t.Fatalf("unexpected events: %+v", events)
	}
	if events[0].ReasonCode != "" || events[1].TaskStatus != state.TaskWaitingUser ||
		events[1].ReasonCode != state.ReasonVerificationCommandMissing || events[1].Summary != "verification command is empty" ||
		strings.Count(rec.Body.String(), "\"reason_code\"") != 1 {
		t.Errorf("event fields changed: %s", rec.Body.String())
	}
}

func TestSSEStreamReplaysHistory(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-sse", "2026-12-01T10:00:00Z")
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-sse", TransitionSeq: 1, Event: "stage_started", Stage: state.StageDev, TaskStatus: state.TaskRunning},
		state.Event{TS: "t2", TaskID: "task-sse", TransitionSeq: 2, Event: "stage_completed", Stage: state.StageDev, TaskStatus: state.TaskRunning,
			ReasonCode: state.ReasonCheckpointCreated},
	)
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/tasks/task-sse/events?after_seq=0", nil)
	req.Header.Set("Accept", "text/event-stream")
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	rec := &syncRecorder{header: make(http.Header), status: 200}

	done := make(chan struct{})
	go func() {
		h.ServeHTTP(rec, req)
		close(done)
	}()

	// Wait until at least two "id:" lines appear (history replayed), then cancel.
	deadline := time.After(2 * time.Second)
	for {
		if strings.Count(rec.body(), "id: ") >= 2 {
			break
		}
		select {
		case <-deadline:
			cancel()
			t.Fatalf("timed out waiting for SSE history; body=%q", rec.body())
		case <-time.After(10 * time.Millisecond):
		}
	}

	body := rec.body()
	if ct := rec.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("content-type = %q", ct)
	}
	if !strings.Contains(body, "id: 1") || !strings.Contains(body, "id: 2") {
		t.Errorf("expected replayed events 1 and 2, body=%q", body)
	}
	if !strings.Contains(body, "event: stage_completed") {
		t.Errorf("expected named event, body=%q", body)
	}

	if !strings.Contains(body, "\"reason_code\":\"checkpoint_created\"") {
		t.Errorf("SSE did not preserve reason_code: %s", body)
	}

	// Verify each data line is valid JSON with a transition_seq.
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, "data: "); ok {
			var ev state.Event
			if err := json.Unmarshal([]byte(rest), &ev); err != nil {
				t.Errorf("bad data frame %q: %v", rest, err)
			}
		}
	}

	// The request context is not cancellable via httptest here, so we rely on the recorder having
	// captured the replay; signal completion by closing req body isn't needed for this assertion.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("SSE handler did not return after context cancel")
	}
}

// syncRecorder is a thread-safe http.ResponseWriter capturing status, headers and flushed body.
type syncRecorder struct {
	mu     sync.Mutex
	header http.Header
	status int
	buf    strings.Builder
}

func (r *syncRecorder) Header() http.Header { return r.header }
func (r *syncRecorder) WriteHeader(status int) {
	r.mu.Lock()
	r.status = status
	r.mu.Unlock()
}
func (r *syncRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}
func (r *syncRecorder) Flush() {}
func (r *syncRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

func TestAPICreateTaskAuthCSRFAndResponse(t *testing.T) {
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

	cfg := config.Default()
	cfg.RunsRoot = runsRoot
	cfg.Remote.AllowedRepos = map[string]string{"fuga": origRepo}

	factory := func(taskCfg config.Config) (*engine.Engine, error) {
		dev := &blockingFakeProvider{name: "codex", role: provider.RoleDev, model: "dev-m"}
		rev := &blockingFakeProvider{name: "claude", role: provider.RoleReview, model: "rev-m"}
		return engine.New(taskCfg, dev, rev, func(opts *engine.Options) {
			opts.SkipConfigReload = true
		}), nil
	}

	actions := NewActionService(cfg, runsRoot, factory, nil)
	defer func() { _ = actions.Jobs().CancelAllAndWait(3 * time.Second) }()

	// 1. Non-loopback token auth enforcement + 202 Accepted on valid request + 400 on bad alias.
	token := "super-secret-serve-token-1234"
	authPolicy, err := NewAuthPolicy(false, token)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(base, "serve-state.json"),
		PollInterval:   time.Hour,
		Auth:           authPolicy,
		Actions:        actions,
	})
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	h := srv.Handler()

	// Unauthenticated POST /api/tasks -> 401.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"repo_alias":"fuga","goal":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /api/tasks = %d, want 401", rec.Code)
	}

	// Cookie auth without CSRF header -> 403.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"repo_alias":"fuga","goal":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cookie auth missing CSRF POST /api/tasks = %d, want 403", rec.Code)
	}

	// Unknown repo_alias with Bearer auth -> 400 INVALID_INPUT.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"repo_alias":"nope","goal":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown repo_alias status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// Valid POST /api/tasks with Bearer auth -> 202 Accepted + task_id & state.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(`{"repo_alias":"fuga","goal":"ship forms","template":"feature"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid POST /api/tasks status = %d, want 202 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		TaskID string          `json:"task_id"`
		State  state.TaskState `json:"state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode 202 response: %v", err)
	}
	if !strings.HasPrefix(resp.TaskID, "fuga-") || resp.State.TaskID != resp.TaskID {
		t.Errorf("unexpected 202 payload: %+v", resp)
	}

	// 2. Loopback Host/Origin CSRF defense on POST /api/tasks.
	loopAuth, err := NewAuthPolicy(true, "")
	if err != nil {
		t.Fatalf("NewAuthPolicy loopback: %v", err)
	}
	srvLoop, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(base, "serve-state-loop.json"),
		PollInterval:   time.Hour,
		Auth:           loopAuth,
		Actions:        actions,
	})
	if err != nil {
		t.Fatalf("New loopback server: %v", err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7788/api/tasks", strings.NewReader(`{"repo_alias":"fuga","goal":"x"}`))
	req.Host = "evil.example.com"
	srvLoop.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback Host on loopback POST /api/tasks = %d, want 403", rec.Code)
	}
}

func TestServerAttemptStreamJSONAndSSE(t *testing.T) {
	runsRoot := t.TempDir()
	taskDir := filepath.Join(runsRoot, "task-stream-1")
	attemptDir := filepath.Join(taskDir, "v1", "attempts", "review-001")
	if err := os.MkdirAll(attemptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveAtomic(taskDir, state.TaskState{
		TaskID:        "task-stream-1",
		TaskStatus:    state.TaskRunning,
		QualityStatus: state.QualityPending,
		CurrentStage:  state.StageReview,
		Version:       1,
	}); err != nil {
		t.Fatal(err)
	}
	streamPath := filepath.Join(attemptDir, "stream.jsonl")
	if err := os.WriteFile(streamPath, []byte(
		`{"ts":"2026-12-10T08:00:00Z","type":"turn_started","summary":"init"}`+"\n"+
			`{"ts":"2026-12-10T08:00:01Z","type":"tool_start","tool_name":"Read","summary":"Read: a.go"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(t.TempDir(), "serve-state.json"),
		PollInterval:   time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}

	// JSON mode returns parsed stream events.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/tasks/task-stream-1/attempts/review-001/stream", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET attempt stream JSON = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil || len(items) != 2 {
		t.Fatalf("expected 2 stream items, got err=%v items=%+v", err, items)
	}

	// Path traversal attempt_id must be rejected with 404.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/tasks/task-stream-1/attempts/..%2F..%2Fetc/stream", nil)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("traversal attempt_id = %d, want 404", rec.Code)
	}

	// SSE mode replays existing lines cleanly until context cancellation.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/tasks/task-stream-1/attempts/review-001/stream?stream=1", nil).WithContext(ctx)
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "event: stream") || !strings.Contains(rec.Body.String(), "Read: a.go") {
		t.Fatalf("unexpected SSE response: code=%d body=%q", rec.Code, rec.Body.String())
	}
}
