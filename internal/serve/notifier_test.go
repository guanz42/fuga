package serve

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"fuga/internal/state"
)

func evFor(seq int64, event, taskStatus, quality string) state.Event {
	return state.Event{TS: "t", TaskID: "task-n", TransitionSeq: seq, Stage: state.StageDev, Event: event, TaskStatus: taskStatus, QualityStatus: quality}
}

func TestNotificationTriggerRules(t *testing.T) {
	cases := []struct {
		name string
		ev   state.Event
		prev TaskCursor
		want bool
	}{
		{"terminal WAITING_USER transition", evFor(2, "run_paused", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, true},
		{"terminal COMPLETED transition", evFor(2, "run_done", state.TaskCompleted, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, true},
		{"terminal FAILED transition", evFor(2, "run_fail", state.TaskFailed, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, true},
		{"WAITING_USER but unchanged status", evFor(2, "noop", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, false},
		{"quality PASSED change", evFor(2, "ev", state.TaskRunning, state.QualityPassed), TaskCursor{LastTaskStatus: state.TaskRunning, LastQualityStatus: state.QualityPending}, true},
		{"quality PASSED unchanged", evFor(2, "ev", state.TaskRunning, state.QualityPassed), TaskCursor{LastTaskStatus: state.TaskRunning, LastQualityStatus: state.QualityPassed}, false},
		{"stage_completed always", evFor(2, "stage_completed", state.TaskRunning, state.QualityPending), TaskCursor{}, true},
		{"blocking event regardless", evFor(2, "revision_exhausted", state.TaskRunning, state.QualityPending), TaskCursor{}, true},
		{"patch_verify_failed", evFor(2, "patch_verify_failed", state.TaskRunning, state.QualityPending), TaskCursor{}, true},
		{"ordinary running event skipped", evFor(2, "stage_started", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNotifiableTransition(tc.ev, tc.prev); got != tc.want {
				t.Errorf("isNotifiableTransition = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNotificationIncludesBlockingItemAndConsoleURL(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-n", "2026-12-01T10:00:00Z")
	st.TaskStatus = state.TaskWaitingUser
	st.CheckpointSHA = "cp"
	st.Evidence.CodeReview = &state.ReviewEvidence{
		AttemptID: "att-9", ReportPath: "reviews/code.json", TargetHash: "cp",
		ReviewerModel: "rev", Valid: true, BlockingFindingIDs: []string{"F-1"},
	}
	reportJSON := `{"reviewer_model":"rev","checkpoint_sha":"cp","summary":"s","findings":[{"id":"F-1","severity":"HIGH","location":{"file":"a.go"},"claim":"kaboom","evidence":"e","suggestion":"s","status":"OPEN"}]}`
	taskDir := writeTask(t, runsRoot, st)
	writeReviewReport(t, taskDir, "reviews/code.json", reportJSON)

	fake := NewFakeNotifier(0)
	w := NewWatcher(runsRoot, filepath.Join(runsRoot, "..", "st.json"), 0, nil, fake)
	w.SetConsoleBaseURL("https://box.tailnet.ts.net/")

	ev := evFor(5, "stage_blocked", state.TaskWaitingUser, state.QualityPending)
	ev.ReasonCode = state.ReasonVerificationCommandMissing
	ev.Summary = "original diagnostic"
	n, ok := w.notificationForEvent(taskDir, ev, TaskCursor{LastTaskStatus: state.TaskRunning})
	if n.ReasonCode != ev.ReasonCode || n.Summary != ev.Summary {
		t.Errorf("notification lost event diagnostic: %+v", n)
	}
	if !ok {
		t.Fatalf("expected notifiable")
	}
	if len(n.Blocking) != 1 {
		t.Fatalf("expected 1 blocking item, got %+v", n.Blocking)
	}
	b := n.Blocking[0]
	if b.FindingID != "F-1" || b.AttemptID != "att-9" || b.Severity != "HIGH" || b.Claim != "kaboom" {
		t.Errorf("unexpected blocking item: %+v", b)
	}
	if n.ConsoleURL != "https://box.tailnet.ts.net/tasks/task-n" {
		t.Errorf("console URL = %q", n.ConsoleURL)
	}
}

func TestNotificationExcludesIgnoredFindings(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	st := mkState("task-ign", "2026-12-01T10:00:00Z")
	st.CheckpointSHA = "cp"
	st.Evidence.CodeReview = &state.ReviewEvidence{AttemptID: "att", ReportPath: "reviews/code.json", TargetHash: "cp", ReviewerModel: "rev", Valid: true, BlockingFindingIDs: []string{"F-1"}}
	st.IgnoredFindings = []state.IgnoredFinding{{Stage: state.StageReview, TargetHash: "cp", ReportAttemptID: "att", FindingID: "F-1", Status: "IGNORED", Reason: "ok"}}
	reportJSON := `{"reviewer_model":"rev","checkpoint_sha":"cp","summary":"s","findings":[{"id":"F-1","severity":"HIGH","location":{"file":"a.go"},"claim":"x","evidence":"e","suggestion":"s","status":"OPEN"}]}`
	taskDir := writeTask(t, runsRoot, st)
	writeReviewReport(t, taskDir, "reviews/code.json", reportJSON)

	w := NewWatcher(runsRoot, "", 0, nil, nil)
	n, ok := w.notificationForEvent(taskDir, evFor(5, "stage_blocked", state.TaskWaitingUser, state.QualityPending), TaskCursor{})
	if !ok {
		t.Fatalf("expected notifiable")
	}
	if len(n.Blocking) != 0 {
		t.Fatalf("ignored finding must not be reported as blocking, got %+v", n.Blocking)
	}
}

func TestSendWithRetryRecoversAfterTransientFailure(t *testing.T) {
	saved := notificationBackoff
	notificationBackoff = 0
	defer func() { notificationBackoff = saved }()

	// FakeNotifier fails the first call, then succeeds → exactly one delivery recorded.
	fake := NewFakeNotifier(1)
	w := NewWatcher("", "", 0, nil, fake)
	w.sendWithRetry(context.Background(), Notification{TaskID: "t", TransitionSeq: 1})

	got := fake.Received()
	if len(got) != 1 {
		t.Fatalf("expected 1 delivery after retry, got %d", len(got))
	}
}

func TestSendWithRetryGivesUpWithoutPanic(t *testing.T) {
	saved := notificationBackoff
	notificationBackoff = 0
	defer func() { notificationBackoff = saved }()

	// Fail all attempts (more than retry budget): must not panic, must not deliver.
	fake := NewFakeNotifier(99)
	w := NewWatcher("", "", 0, nil, fake)
	w.sendWithRetry(context.Background(), Notification{TaskID: "t", TransitionSeq: 1})
	if len(fake.Received()) != 0 {
		t.Fatalf("no delivery expected when all retries fail")
	}
	if fake.failNext != 99-(1+notificationRetries) {
		t.Errorf("expected %d attempts consumed, failNext=%d", 1+notificationRetries, fake.failNext)
	}
}

func TestDispatchAdvancesCursorRegardlessOfFailure(t *testing.T) {
	// A real task with a notifiable event (stage_blocked seq 2). Even when the notifier always fails,
	// the watcher must advance the cursor to seq 2 and persist it (旁路降级 / no duplicate storm).
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-fail", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 1
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-fail", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
	)

	failing := NewFakeNotifier(999)
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, failing)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}
	savedBackoff := notificationBackoff
	notificationBackoff = 0
	defer func() { notificationBackoff = savedBackoff }()

	// Seed baseline first so task-fail is treated as pre-existing.
	w.tick(context.Background())

	if err := state.AppendEvent(filepath.Join(runsRoot, "task-fail"), state.Event{TS: "t2", TaskID: "task-fail", TransitionSeq: 2, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}
	w.tick(context.Background())

	if len(failing.Received()) != 0 {
		t.Fatalf("expected zero deliveries (all attempts fail), got %d", len(failing.Received()))
	}
	cursor, ok := w.CursorFor("task-fail")
	if !ok || cursor.LastTransitionSeq != 2 {
		t.Fatalf("cursor must advance to seq 2 despite send failure, got %+v ok=%v", cursor, ok)
	}
	persisted, err := LoadServeState(statePath)
	if err != nil {
		t.Fatalf("LoadServeState: %v", err)
	}
	if persisted.TaskCursors["task-fail"].LastTransitionSeq != 2 {
		t.Errorf("persisted cursor = %+v, want seq 2", persisted.TaskCursors["task-fail"])
	}
}

// TestDispatchStopsOnContextCancel verifies that cancelling ctx mid-batch stops dispatch and does not
// advance the cursor past unprocessed events (graceful-shutdown no-swallow guarantee).
func TestDispatchStopsOnContextCancel(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-cancel", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 1
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-cancel", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
	)

	// Notifier that cancels ctx on first delivery attempt.
	ctx, cancel := context.WithCancel(context.Background())
	cancelling := &cancelOnNotify{failNext: 0, cancel: cancel}
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, cancelling)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}
	w.tick(context.Background()) // seed baseline

	// Two notifiable events in one batch: stage_completed (seq 2) then stage_blocked (seq 3).
	if err := state.AppendEvent(filepath.Join(runsRoot, "task-cancel"), state.Event{TS: "t2", TaskID: "task-cancel", TransitionSeq: 2, Event: "stage_completed", TaskStatus: state.TaskRunning}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := state.AppendEvent(filepath.Join(runsRoot, "task-cancel"), state.Event{TS: "t3", TaskID: "task-cancel", TransitionSeq: 3, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}

	w.tick(ctx) // ctx gets cancelled during dispatch of seq 2

	// Cursor must NOT have advanced to 3 (unprocessed due to shutdown).
	cursor, ok := w.CursorFor("task-cancel")
	if ok && cursor.LastTransitionSeq >= 3 {
		t.Fatalf("cursor advanced to %d during cancel; unprocessed events would be swallowed", cursor.LastTransitionSeq)
	}
}

// cancelOnNotify is a Notifier that cancels the supplied cancel func on the first Notify call.
type cancelOnNotify struct {
	failNext int
	cancel   context.CancelFunc
}

func (c *cancelOnNotify) Name() string { return "cancel-on-notify" }
func (c *cancelOnNotify) Notify(ctx context.Context, n Notification) error {
	c.cancel()
	return nil
}
