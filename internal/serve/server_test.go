package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-http", TransitionSeq: 1, Stage: state.StageDev, Event: "stage_started", TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
	)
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
		state.Event{TS: "t3", TaskID: "task-ev", TransitionSeq: 3, Event: "c", TaskStatus: state.TaskWaitingUser},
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
	if events[1].TaskStatus != state.TaskWaitingUser {
		t.Errorf("task_status not serialized: %+v", events[1])
	}
}

func TestSSEStreamReplaysHistory(t *testing.T) {
	srv, runsRoot := newTestServer(t)
	st := mkState("task-sse", "2026-12-01T10:00:00Z")
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-sse", TransitionSeq: 1, Event: "stage_started", Stage: state.StageDev, TaskStatus: state.TaskRunning},
		state.Event{TS: "t2", TaskID: "task-sse", TransitionSeq: 2, Event: "stage_completed", Stage: state.StageDev, TaskStatus: state.TaskRunning},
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
