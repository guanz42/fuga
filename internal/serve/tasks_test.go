package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fuga/internal/state"
)

// writeTask persists a state.json + events under runsRoot/<id>, returning the task dir.
func writeTask(t *testing.T, runsRoot string, st state.TaskState, events ...state.Event) string {
	t.Helper()
	taskDir := filepath.Join(runsRoot, st.TaskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("mkdir task: %v", err)
	}
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	for _, ev := range events {
		if err := state.AppendEvent(taskDir, ev); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	return taskDir
}

func mkState(id, updated string) state.TaskState {
	return state.TaskState{
		TaskID:        id,
		OrigRepo:      "/tmp-not-used",
		Template:      "bug",
		TaskStatus:    state.TaskRunning,
		QualityStatus: state.QualityPending,
		CurrentStage:  state.StageDev,
		ProcessState:  state.ProcessIdle,
		TransitionSeq: 1,
		CreatedAt:     updated,
		UpdatedAt:     updated,
		MaxRevisions:  2,
		MaxAgentCalls: 16,
	}
}

// setupRunsRoot returns a fresh runs_root that ValidateRunsRoot accepts, by moving $TMPDIR off the
// base temp tree so runs_root is not considered "inside $TMPDIR".
func setupRunsRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	sysTmp := filepath.Join(base, "systmp")
	if err := os.MkdirAll(sysTmp, 0o755); err != nil {
		t.Fatalf("mkdir systmp: %v", err)
	}
	t.Setenv("TMPDIR", sysTmp)
	runsRoot := filepath.Join(base, "runs")
	if err := os.MkdirAll(runsRoot, 0o755); err != nil {
		t.Fatalf("mkdir runs: %v", err)
	}
	return runsRoot
}

func TestListTasksEnumerationAndFaultTolerance(t *testing.T) {
	// Use a workspace-local runsRoot so ValidateRunsRoot does not reject /tmp.
	runsRoot := setupRunsRoot(t)

	writeTask(t, runsRoot, mkState("task-a", "2026-12-01T10:00:00Z"))
	writeTask(t, runsRoot, mkState("task-b", "2026-12-03T10:00:00Z"))
	writeTask(t, runsRoot, mkState("task-c", "2026-12-02T10:00:00Z"))

	// Corrupt task: state.json with broken JSON.
	badDir := filepath.Join(runsRoot, "task-bad")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatalf("mkdir bad: %v", err)
	}
	if err := os.WriteFile(state.StatePath(badDir), []byte("{ not-json"), 0o644); err != nil {
		t.Fatalf("write bad state: %v", err)
	}

	// Non-task dir (no state.json) must be skipped.
	if err := os.MkdirAll(filepath.Join(runsRoot, "not-a-task"), 0o755); err != nil {
		t.Fatalf("mkdir not-a-task: %v", err)
	}

	// Invalid name dir with state.json still skipped by safeTaskIDRe.
	if err := os.MkdirAll(filepath.Join(runsRoot, "bad name!"), 0o755); err != nil {
		t.Fatalf("mkdir bad name: %v", err)
	}

	// Symlink to a task dir must be skipped.
	symlink := filepath.Join(runsRoot, "task-symlink")
	if err := os.Symlink(filepath.Join(runsRoot, "task-a"), symlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	tasks, err := ListTasks(runsRoot)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}

	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.TaskID)
	}
	// Expect: valid tasks sorted by UpdatedAt desc (b, c, a), then corrupt last.
	want := []string{"task-b", "task-c", "task-a", "task-bad"}
	if len(ids) != len(want) {
		t.Fatalf("got ids %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids[%d] = %q, want %q (full: %v)", i, ids[i], want[i], ids)
		}
	}
	for _, task := range tasks {
		if task.TaskID == "task-bad" && (!task.Corrupt || task.Error == "") {
			t.Errorf("task-bad should be Corrupt with an error, got %+v", task)
		}
	}
}

func TestListTasksMissingRoot(t *testing.T) {
	tasks, err := ListTasks(filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatalf("ListTasks on missing root should not error: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected empty list, got %+v", tasks)
	}
}

func TestLoadTaskDetail(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-x", "2026-12-01T10:00:00Z")
	taskDir := writeTask(t, runsRoot, st,
		state.Event{TS: "t", TaskID: "task-x", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
	)
	if err := os.WriteFile(filepath.Join(taskDir, "delivery.md"), []byte("# Delivery\nok\n"), 0o644); err != nil {
		t.Fatalf("write delivery: %v", err)
	}

	detail, err := LoadTaskDetail(runsRoot, "task-x", func(string) bool { return true })
	if err != nil {
		t.Fatalf("LoadTaskDetail: %v", err)
	}
	if detail.TaskID != "task-x" || detail.State.TaskID != "task-x" {
		t.Errorf("unexpected detail: %+v", detail)
	}
	if detail.DeliveryMarkdown == "" {
		t.Errorf("expected delivery markdown to be read")
	}
	if !detail.ActiveJob {
		t.Errorf("expected ActiveJob=true from predicate")
	}

	if _, err := LoadTaskDetail(runsRoot, "missing", nil); !isNotFound(err) {
		t.Errorf("expected not-found for missing task, got %v", err)
	}
	if _, err := LoadTaskDetail(runsRoot, "../escape", nil); !isNotFound(err) {
		t.Errorf("expected not-found for unsafe id, got %v", err)
	}
}

func TestDesignPreviewUsesActiveSafePathAndBounds(t *testing.T) {
	runsRoot := t.TempDir()
	st := mkState("task-design", "2026-12-01T10:00:00Z")
	st.ActiveDesignPath = "v2/design.md"
	taskDir := writeTask(t, runsRoot, st)

	if got, err := buildDesignPreview(runsRoot, st.TaskID, false); err != nil || got != noDesignPreview {
		t.Fatalf("missing design preview = %q, %v", got, err)
	}
	if _, err := buildDesignPreview(runsRoot, "../task-design", false); !isNotFound(err) {
		t.Fatalf("unsafe task ID accepted: %v", err)
	}

	versionDir := filepath.Join(taskDir, "v2")
	if err := os.Mkdir(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("当前设计", maxFullDesignRunes)
	if err := os.WriteFile(filepath.Join(versionDir, "design.md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, full := range []bool{false, true} {
		want := DesignPreviewPageRunes
		if full {
			want = maxFullDesignRunes
		}
		got, err := buildDesignPreview(runsRoot, st.TaskID, full)
		if err != nil || utf8.RuneCountInString(got) != want || !strings.Contains(got, "内容已截断") ||
			!strings.HasPrefix(got, "当前设计") {
			t.Fatalf("full=%t preview runes=%d, want %d with truncation note, err=%v",
				full, utf8.RuneCountInString(got), want, err)
		}
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "design.md"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(taskDir, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "design.md"), filepath.Join(taskDir, "escape.md")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../outside/design.md", "escape/design.md", "escape.md", "v2"} {
		st.ActiveDesignPath = path
		if err := state.SaveAtomic(taskDir, st); err != nil {
			t.Fatal(err)
		}
		if _, err := buildDesignPreview(runsRoot, st.TaskID, true); !isNotFound(err) {
			t.Fatalf("unsafe design path %q accepted: %v", path, err)
		}
	}
	taskID := st.TaskID
	st.TaskID, st.ActiveDesignPath = "other-task", "v2/design.md"
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatal(err)
	}
	if _, err := buildDesignPreview(runsRoot, taskID, false); !isNotFound(err) {
		t.Fatalf("mismatched task ID accepted: %v", err)
	}
}

func TestWatcherSeedsBaselineThenAdvances(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-w", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 3
	taskDir := writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-w", TransitionSeq: 1},
		state.Event{TS: "t2", TaskID: "task-w", TransitionSeq: 2},
		state.Event{TS: "t3", TaskID: "task-w", TransitionSeq: 3},
	)

	hub := NewTaskEventHub()
	fake := NewFakeNotifier(0)
	w := NewWatcher(runsRoot, statePath, 50*time.Millisecond, hub, fake)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	// First tick seeds baseline; must NOT notify historical events.
	w.tick(context.Background())
	if len(fake.Received()) != 0 {
		t.Fatalf("first tick must not replay history, got %d notified", len(fake.Received()))
	}
	cursor, ok := w.CursorFor("task-w")
	if !ok || cursor.LastTransitionSeq != 3 {
		t.Fatalf("baseline cursor = %+v ok=%v, want seq 3", cursor, ok)
	}

	// Persisted baseline must survive a reload.
	if err := SaveServeState(statePath, w.state); err != nil {
		t.Fatalf("save state: %v", err)
	}

	// Append a notifiable transition (→ WAITING_USER); next tick should notify exactly it.
	if err := state.AppendEvent(taskDir, state.Event{TS: "t4", TaskID: "task-w", TransitionSeq: 4, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}
	w.tick(context.Background())
	got := fake.Received()
	if len(got) != 1 || got[0].TransitionSeq != 4 {
		t.Fatalf("expected only the new event notified, got %+v", got)
	}
	cursor, _ = w.CursorFor("task-w")
	if cursor.LastTransitionSeq != 4 || cursor.LastTaskStatus != state.TaskWaitingUser {
		t.Errorf("cursor after advance = %+v", cursor)
	}
}

func TestWatcherRestartContinuesFromPersistedCursor(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-r", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 2
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-r", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
		state.Event{TS: "t2", TaskID: "task-r", TransitionSeq: 2, Event: "stage_completed", TaskStatus: state.TaskRunning},
	)

	// Pre-persist a cursor at seq 1 as if a previous run had consumed up to it.
	pre := newServeState()
	pre.TaskCursors["task-r"] = TaskCursor{LastTransitionSeq: 1, LastTaskStatus: state.TaskRunning}
	if err := SaveServeState(statePath, pre); err != nil {
		t.Fatalf("save: %v", err)
	}

	fake := NewFakeNotifier(0)
	w := NewWatcher(runsRoot, statePath, time.Second, nil, fake)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}
	w.tick(context.Background())
	// Should resume from seq 1 and notify only seq 2 (no dup, no miss). seq 2 is stage_completed.
	got := fake.Received()
	if len(got) != 1 || got[0].TransitionSeq != 2 {
		t.Fatalf("expected only seq 2 notified after restart, got %+v", got)
	}
}
