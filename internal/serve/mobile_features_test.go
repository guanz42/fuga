package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fuga/internal/state"
)

func TestHandoffTicketSingleUseExpiryAndCookieFlow(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-ho", "2026-12-01T10:00:00Z")
	writeTask(t, runsRoot, st)

	auth, err := NewAuthPolicy(false, "0123456789abcdef-secret-token")
	if err != nil {
		t.Fatal(err)
	}
	hm := NewHandoffManager(auth.Token, true)
	now := time.Now()
	hm.now = func() time.Time { return now }

	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
		Auth:           auth,
		Handoff:        hm,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Mint URL and verify first consumption establishes SameSite=Strict session + CSRF cookies.
	jumpURL := hm.BuildTaskURL("https://fuga.local", "task-ho", "diff", "feishu", "ou_1")
	if !strings.Contains(jumpURL, "/auth/handoff?t=") {
		t.Fatalf("expected signed handoff URL, got %q", jumpURL)
	}
	reqPath := strings.TrimPrefix(jumpURL, "https://fuga.local")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("handoff status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}
	if !strings.Contains(rec.Body.String(), "/tasks/task-ho#diff") {
		t.Fatalf("handoff transition page missing target URL: %s", rec.Body.String())
	}
	var hasSession, hasCSRF bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.Value == auth.Token && c.HttpOnly && c.SameSite == http.SameSiteStrictMode {
			hasSession = true
		}
		if c.Name == csrfCookieName && c.HttpOnly && c.SameSite == http.SameSiteStrictMode {
			hasCSRF = true
		}
	}
	if !hasSession || !hasCSRF {
		t.Fatalf("expected HttpOnly SameSite=Strict session and csrf cookies, got %+v", rec.Result().Cookies())
	}

	// Second use (replay) without cookie must NOT grant a session and redirects to /login?next=...
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, reqPath, nil))
	if rec2.Code != http.StatusSeeOther || !strings.HasPrefix(rec2.Header().Get("Location"), "/login?next=") {
		t.Fatalf("replayed ticket should redirect to /login?next=, got %d loc=%q", rec2.Code, rec2.Header().Get("Location"))
	}
	if len(rec2.Result().Cookies()) != 0 {
		t.Fatalf("replayed ticket must not issue cookies")
	}

	// Replay WITH valid session cookie redirects straight to target task.
	reqWithCookie := httptest.NewRequest(http.MethodGet, reqPath, nil)
	reqWithCookie.AddCookie(&http.Cookie{Name: sessionCookieName, Value: auth.Token})
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, reqWithCookie)
	if rec3.Code != http.StatusSeeOther || rec3.Header().Get("Location") != "/tasks/task-ho#diff" {
		t.Fatalf("authenticated replay should land on task, got %d loc=%q", rec3.Code, rec3.Header().Get("Location"))
	}

	// Expired ticket is rejected.
	tok := hm.Issue("task-ho", "evidence", "feishu", "ou_1")
	now = now.Add(handoffTicketTTL + time.Second)
	if _, ok := hm.Consume(tok); ok {
		t.Fatal("expired handoff ticket must not validate")
	}

	// Disabled manager falls back to plain URL.
	disabled := NewHandoffManager(auth.Token, false)
	if plain := disabled.BuildTaskURL("https://fuga.local", "task-ho", "diff", "feishu", "ou_1"); plain != "https://fuga.local/tasks/task-ho#diff" {
		t.Fatalf("disabled handoff URL = %q", plain)
	}
}

func TestEvidenceAPIsDiffDesignTestLogAndPulse(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-ev", "2026-12-01T10:00:00Z")
	st.TaskStatus = state.TaskRunning
	st.ActiveStage = state.StageDev
	st.ActiveAttemptID = "att-1"
	st.ActiveDesignPath = "v1/design.md"
	st.CandidateAvailable = true
	st.CheckpointSHA = "abc12345"
	st.Evidence.Patch = &state.PatchEvidence{PatchPath: "candidate.patch", CheckpointTree: "tree999", Verified: true, Attempted: true}
	st.Evidence.Test = &state.TestEvidence{AttemptID: "att-test", LogPath: "v1/test.log", ExitCode: 0, Passed: true, ExecutedConfirmed: true, Consistent: true}
	taskDir := writeTask(t, runsRoot, st)

	patch := "diff --git a/foo.go b/foo.go\n--- a/foo.go\n+++ b/foo.go\n@@ -1,2 +1,3 @@\n package main\n-var old = 1\n+var next = 2\n+var extra = 3\n"
	if err := os.WriteFile(filepath.Join(taskDir, "candidate.patch"), []byte(patch), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(taskDir, "v1", "attempts", "att-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "v1", "design.md"), []byte("# Architecture\nDetails"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "v1", "test.log"), []byte("PASS ok fuga/internal/serve 0.2s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	streamJSONL := "{\"type\":\"tool_use\",\"tool\":\"edit_file\",\"ts\":\"2026-12-01T10:00:10Z\"}\n{\"type\":\"tool_use\",\"tool\":\"run_command\",\"ts\":\"2026-12-01T10:00:40Z\"}\n"
	if err := os.WriteFile(filepath.Join(taskDir, "v1", "attempts", "att-1", "stream.jsonl"), []byte(streamJSONL), 0o600); err != nil {
		t.Fatal(err)
	}

	// ActivityPulse extracts sanitized telemetry without leaking raw content.
	pulse := ReadActivityPulse(taskDir, st, time.Date(2026, 12, 1, 10, 1, 30, 0, time.UTC))
	if pulse == nil || pulse.ToolCalls != 2 || pulse.ElapsedSec < 80 || !strings.Contains(pulse.Activity, "命令") {
		t.Fatalf("unexpected pulse: %+v", pulse)
	}

	srv, err := New(Options{
		RunsRoot:       runsRoot,
		ServeStatePath: filepath.Join(filepath.Dir(runsRoot), "serve-state.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Diff endpoint
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/task-ev/diff", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("diff status = %d", rec.Code)
	}
	var diff DiffView
	if err := json.Unmarshal(rec.Body.Bytes(), &diff); err != nil {
		t.Fatal(err)
	}
	if !diff.Available || diff.Stat.Files != 1 || diff.Stat.Added != 2 || diff.Stat.Deleted != 1 || diff.Files[0].Path != "foo.go" {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// Design endpoint
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/task-ev/design", nil))
	var design DesignDocView
	if err := json.Unmarshal(rec.Body.Bytes(), &design); err != nil || !design.Available || !strings.Contains(design.Content, "Architecture") {
		t.Fatalf("unexpected design: %+v err=%v", design, err)
	}

	// Test log endpoint
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/task-ev/test-log", nil))
	var tlog TestLogView
	if err := json.Unmarshal(rec.Body.Bytes(), &tlog); err != nil || !tlog.Available || !strings.Contains(tlog.LogContent, "PASS") {
		t.Fatalf("unexpected test log: %+v err=%v", tlog, err)
	}

	// Static CSS asset served cleanly
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static/app.css", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("static app.css failed: %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
