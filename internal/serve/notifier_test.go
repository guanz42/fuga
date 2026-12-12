package serve

import (
	"context"
	"path/filepath"
	"sync"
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
		{"stage_started progress", evFor(2, "stage_started", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, true},
		{"stage_needs_fix progress", evFor(2, "stage_needs_fix", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, true},
		{"task_initialized suppressed", evFor(1, "task_initialized", state.TaskWaitingUser, state.QualityPending), TaskCursor{}, false},
		{"probe_failed after init never dropped", evFor(2, "probe_failed", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"stage_failed after resume never dropped", evFor(4, "stage_failed", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"validation_failed after resume never dropped", evFor(4, "validation_failed", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"hook_blocked after resume never dropped", evFor(4, "hook_blocked", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"verification_tamper after resume never dropped", evFor(4, "verification_tamper", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"workspace_dirty after resume never dropped", evFor(4, "workspace_dirty", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"model_identity_violation after resume never dropped", evFor(4, "model_identity_violation", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"checkpoint_failed after resume never dropped", evFor(4, "checkpoint_failed", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"rebind_rejected after resume never dropped", evFor(4, "rebind_rejected", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"task_waiting never dropped", evFor(4, "task_waiting", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"task_cancelled always alert", evFor(4, "task_cancelled", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, true},
		{"local_committed always alert", evFor(5, "local_committed", state.TaskCompleted, state.QualityPassed), TaskCursor{LastTaskStatus: state.TaskCompleted, LastQualityStatus: state.QualityPassed}, true},
		{"blocking event regardless", evFor(2, "revision_exhausted", state.TaskRunning, state.QualityPending), TaskCursor{}, true},
		{"patch_verify_failed", evFor(2, "patch_verify_failed", state.TaskRunning, state.QualityPending), TaskCursor{}, true},
		{"ordinary internal event skipped", evFor(2, "pre_context_saved", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, false},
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

type fakeProgressNotifier struct {
	mu      sync.Mutex
	sent    []Notification
	patched []struct {
		msgID string
		n     Notification
	}
	nextID int
}

func (f *fakeProgressNotifier) Name() string                                   { return "fake-progress" }
func (f *fakeProgressNotifier) Notify(_ context.Context, _ Notification) error { return nil }
func (f *fakeProgressNotifier) SendAndTrack(_ context.Context, n Notification) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.sent = append(f.sent, n)
	return "om_msg_" + string(rune('0'+f.nextID)), nil
}
func (f *fakeProgressNotifier) PatchProgress(_ context.Context, messageID string, n Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patched = append(f.patched, struct {
		msgID string
		n     Notification
	}{msgID: messageID, n: n})
	return nil
}

func TestProgressNotifierSchemeACollapseAndRouting(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-prog", "2026-12-01T10:00:00Z")
	st.Title = "飞书主进度卡验证"
	st.TransitionSeq = 4
	st.TaskStatus = state.TaskCompleted
	st.QualityStatus = state.QualityPassed
	setPassingVerification(&st)
	st.Models.Dev = &state.ModelBinding{CLI: "codex", ActualModel: "gpt-5.3-codex"}
	st.Models.Review = &state.ModelBinding{CLI: "claude", ActualModel: "claude-sonnet-4-6"}
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-prog", TransitionSeq: 1, Stage: state.StageDev, Event: "task_initialized", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending},
	)

	pn := &fakeProgressNotifier{}
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, pn)
	w.baselineSeeded = true // treat task-prog as a newly created runtime task
	w.RegisterTaskChat("task-prog", "oc_origin_chat", "om_init_card")

	// Batch 1: task_initialized (suppressed) + stage_started (progress -> patches om_init_card).
	if err := state.AppendEvent(filepath.Join(runsRoot, "task-prog"), state.Event{
		TS: "t2", TaskID: "task-prog", TransitionSeq: 2, Stage: state.StageDev, Event: "stage_started",
		TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending, Summary: "starting dev (v1)",
	}); err != nil {
		t.Fatal(err)
	}
	w.tick(context.Background())

	if len(pn.sent) != 0 {
		t.Fatalf("progress update with existing card must not send a fresh card, got sent=%d", len(pn.sent))
	}
	if len(pn.patched) != 1 || pn.patched[0].msgID != "om_init_card" {
		t.Fatalf("expected 1 patch to om_init_card, got %+v", pn.patched)
	}
	got := pn.patched[0].n
	if got.TaskTitle != "飞书主进度卡验证" || got.TargetChatID != "oc_origin_chat" || got.DevModel != "codex / gpt-5.3-codex" {
		t.Fatalf("unexpected progress notification metadata: %+v", got)
	}
	if got.StageExecutor != "开发 Agent（codex / gpt-5.3-codex）" {
		t.Errorf("StageExecutor = %q", got.StageExecutor)
	}

	// Batch 2: test stage_completed + task_completed -> collapses test stage_completed, patches main card, sends 1 alert card.
	for _, ev := range []state.Event{
		{TS: "t3", TaskID: "task-prog", TransitionSeq: 3, Stage: state.StageTest, Event: "stage_completed", TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
		{TS: "t4", TaskID: "task-prog", TransitionSeq: 4, Stage: "delivery", Event: "task_completed", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed},
	} {
		if err := state.AppendEvent(filepath.Join(runsRoot, "task-prog"), ev); err != nil {
			t.Fatal(err)
		}
	}
	w.tick(context.Background())

	if len(pn.sent) != 1 || pn.sent[0].Event != "task_completed" || pn.sent[0].DeliveryMode != DeliveryModeAlert {
		t.Fatalf("expected exactly 1 fresh alert card for task_completed, got %+v", pn.sent)
	}
	if len(pn.patched) != 2 || pn.patched[1].n.Event != "task_completed" {
		t.Fatalf("expected main progress card synced on terminal alert, got %+v", pn.patched)
	}
	if pn.sent[0].VerificationConclusion != VerificationPassed || pn.patched[1].n.VerificationConclusion != VerificationPassed {
		t.Fatalf("collapsed verification result was lost: alert=%q, progress=%q",
			pn.sent[0].VerificationConclusion, pn.patched[1].n.VerificationConclusion)
	}
}

func TestDeliveryReceiptAndRecovery(t *testing.T) {
	root := setupRunsRoot(t)
	path := filepath.Join(filepath.Dir(root), "serve-state.json")
	st := mkState("task-n", "2026-12-01T10:00:00Z")
	st.TaskStatus, st.QualityStatus = state.TaskCompleted, state.QualityPassed
	st.Evidence.Delivery = &state.DeliveryEvidence{CommitSHA: "commit-1", Branch: "main"}
	event := func(seq int64, name string) state.Event { return evFor(seq, name, st.TaskStatus, st.QualityStatus) }
	dir := writeTask(t, root, st, event(1, "task_completed"))
	pn := &fakeProgressNotifier{}
	w := NewWatcher(root, path, time.Hour, nil, pn)
	ctx := context.Background()
	w.tick(ctx)
	w.RegisterTaskChat(st.TaskID, "oc_a", "om_origin")
	finish := w.BeginDelivery(st.TaskID, "oc_a", "ou_a")
	appendEvent := func(seq int64, name string) {
		t.Helper()
		if err := state.AppendEvent(dir, event(seq, name)); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(2, "local_committed")
	w.tick(ctx)
	if c, _ := w.CursorFor(st.TaskID); c.LastTransitionSeq != 1 || len(pn.sent) != 0 {
		t.Fatal("advanced before the button response")
	}
	finish(2, "commit-1")
	// A crash between returning the card and polling the delivery event must
	// preserve both the receipt and the pending cursor.
	w = NewWatcher(root, path, time.Hour, nil, pn)
	if err := w.LoadCursor(); err != nil {
		t.Fatal(err)
	}
	w.tick(ctx)
	if len(pn.sent) != 0 || len(pn.patched) != 1 || pn.patched[0].msgID != "om_origin" {
		t.Fatal("receipt must suppress only the extra alert")
	}
	for _, n := range []Notification{
		{TaskID: st.TaskID, Event: "branch_committed", TransitionSeq: 2, DeliveryCommitSHA: "other", TargetChatID: "oc_a"},
		{TaskID: st.TaskID, Event: "local_committed", TransitionSeq: 2, DeliveryCommitSHA: "commit-1", TargetChatID: "oc_b"},
		{TaskID: st.TaskID, Event: "stage_failed", TransitionSeq: 2, DeliveryCommitSHA: "commit-1", TargetChatID: "oc_a"},
	} {
		if w.deliveryAcknowledged(n) {
			t.Fatalf("overbroad receipt: %+v", n)
		}
	}
	appendEvent(3, "branch_committed")
	w.BeginDelivery(st.TaskID, "oc_b", "ou_b")(3, "commit-1")
	appendEvent(4, "local_committed")
	w.BeginDelivery(st.TaskID, "oc_a", "ou_a")(0, "")
	appendEvent(5, "stage_failed")
	w.tick(ctx)
	if len(pn.sent) != 3 || pn.sent[0].Event != "branch_committed" || pn.sent[2].Event != "stage_failed" {
		t.Fatalf("missing independent or failed delivery: %+v", pn.sent)
	}
}
