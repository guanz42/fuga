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
		// Stateless IM Doorbell (ADR-010): zero progress chatter while RUNNING.
		{"stage_completed while RUNNING is silent on IM", evFor(2, "stage_completed", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, false},
		{"stage_started while RUNNING is silent on IM", evFor(2, "stage_started", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, false},
		{"stage_needs_fix while RUNNING is silent on IM", evFor(2, "stage_needs_fix", state.TaskRunning, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskRunning}, false},
		{"task_initialized suppressed", evFor(1, "task_initialized", state.TaskWaitingUser, state.QualityPending), TaskCursor{}, false},
		{"human_steered suppressed", evFor(3, "human_steered", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, false},
		{"finding_ignored suppressed", evFor(3, "finding_ignored", state.TaskWaitingUser, state.QualityPending), TaskCursor{LastTaskStatus: state.TaskWaitingUser}, false},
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
	reportJSON := `{"reviewer_model":"rev","checkpoint_sha":"cp","summary":"s","findings":[{"id":"F-1","severity":"HIGH","location":{"file":"a.go","line":42},"claim":"kaboom","evidence":"e","suggestion":"s","status":"OPEN"}]}`
	taskDir := writeTask(t, runsRoot, st)
	writeReviewReport(t, taskDir, "reviews/code.json", reportJSON)

	fake := NewFakeRouter(0)
	w := NewWatcher(runsRoot, filepath.Join(runsRoot, "..", "st.json"), 0, nil, fake)
	w.SetConsoleBaseURL("https://box.tailnet.ts.net/")

	ev := evFor(5, "stage_blocked", state.TaskWaitingUser, state.QualityPending)
	ev.ReasonCode = state.ReasonVerificationCommandMissing
	ev.Summary = "original diagnostic"
	n, ok := w.notificationForEvent(taskDir, ev, TaskCursor{LastTaskStatus: state.TaskRunning})
	if !ok {
		t.Fatalf("expected notifiable")
	}
	if n.ReasonCode != ev.ReasonCode || n.Summary != ev.Summary {
		t.Errorf("notification lost event diagnostic: %+v", n)
	}
	if len(n.Blocking) != 1 {
		t.Fatalf("expected 1 blocking item, got %+v", n.Blocking)
	}
	b := n.Blocking[0]
	if b.FindingID != "F-1" || b.AttemptID != "att-9" || b.Severity != "HIGH" || b.Claim != "kaboom" || b.Location != "a.go:42" {
		t.Errorf("unexpected blocking item: %+v", b)
	}
	if n.ConsoleURL != "https://box.tailnet.ts.net/tasks/task-n" {
		t.Errorf("console URL = %q", n.ConsoleURL)
	}
	if n.ConsoleDiffURL != "https://box.tailnet.ts.net/tasks/task-n#diff" {
		t.Errorf("console diff URL = %q", n.ConsoleDiffURL)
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

func TestDispatchAlertRetryRecoversAndGivesUpCleanly(t *testing.T) {
	saved := notificationBackoff
	notificationBackoff = 0
	defer func() { notificationBackoff = saved }()

	fake := NewFakeRouter(1)
	w := NewWatcher("", "", 0, nil, fake)
	w.dispatchAlertWithRetry(context.Background(), Notification{TaskID: "t", TransitionSeq: 1})
	if len(fake.Alerts()) != 1 {
		t.Fatalf("expected 1 alert after transient retry, got %d", len(fake.Alerts()))
	}

	failing := NewFakeRouter(99)
	w2 := NewWatcher("", "", 0, nil, failing)
	w2.dispatchAlertWithRetry(context.Background(), Notification{TaskID: "t", TransitionSeq: 1})
	if len(failing.Alerts()) != 0 {
		t.Fatalf("no delivery expected when all retries fail")
	}
	if failing.failNext != 99-(1+notificationRetries) {
		t.Errorf("expected %d attempts consumed, failNext=%d", 1+notificationRetries, failing.failNext)
	}
}

func TestDispatchAdvancesCursorRegardlessOfFailure(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-fail", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 1
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-fail", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
	)

	failing := NewFakeRouter(999)
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, failing)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}
	savedBackoff := notificationBackoff
	notificationBackoff = 0
	defer func() { notificationBackoff = savedBackoff }()

	w.tick(context.Background())

	if err := state.AppendEvent(filepath.Join(runsRoot, "task-fail"), state.Event{TS: "t2", TaskID: "task-fail", TransitionSeq: 2, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}
	w.tick(context.Background())

	if len(failing.Alerts()) != 0 {
		t.Fatalf("expected zero alert deliveries, got %d", len(failing.Alerts()))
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

func TestDispatchStopsOnContextCancel(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-cancel", "2026-12-01T10:00:00Z")
	st.TransitionSeq = 1
	writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-cancel", TransitionSeq: 1, Event: "stage_started", TaskStatus: state.TaskRunning},
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancelling := &cancelOnRouter{cancel: cancel}
	w := NewWatcher(runsRoot, statePath, time.Hour, nil, cancelling)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}
	w.tick(context.Background())

	if err := state.AppendEvent(filepath.Join(runsRoot, "task-cancel"), state.Event{TS: "t2", TaskID: "task-cancel", TransitionSeq: 2, Event: "stage_blocked", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := state.AppendEvent(filepath.Join(runsRoot, "task-cancel"), state.Event{TS: "t3", TaskID: "task-cancel", TransitionSeq: 3, Event: "task_cancelled", TaskStatus: state.TaskWaitingUser}); err != nil {
		t.Fatalf("append: %v", err)
	}

	w.tick(ctx)
	cursor, ok := w.CursorFor("task-cancel")
	if ok && cursor.LastTransitionSeq >= 3 {
		t.Fatalf("cursor advanced to %d during cancel", cursor.LastTransitionSeq)
	}
}

type cancelOnRouter struct {
	cancel context.CancelFunc
}

func (c *cancelOnRouter) Name() string { return "cancel-router" }
func (c *cancelOnRouter) DispatchAlert(_ context.Context, _ Notification) error {
	c.cancel()
	return nil
}

type recordingRouter struct {
	mu     sync.Mutex
	alerts []Notification
}

func (r *recordingRouter) Name() string { return "recording" }
func (r *recordingRouter) DispatchAlert(_ context.Context, n Notification) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, n)
	return nil
}

func TestStatelessDoorbellSilencesRunningAndRoutesAlertsAndGlobalSSE(t *testing.T) {
	runsRoot := setupRunsRoot(t)
	statePath := filepath.Join(filepath.Dir(runsRoot), "serve-state.json")
	st := mkState("task-prog", "2026-12-01T10:00:00Z")
	st.Title = "静默门铃与SSE广播验证"
	st.TransitionSeq = 1
	st.Models.Dev = &state.ModelBinding{CLI: "codex", ActualModel: "gpt-5.3-codex"}
	st.Models.Review = &state.ModelBinding{CLI: "claude", ActualModel: "claude-sonnet-4-6"}
	taskDir := writeTask(t, runsRoot, st,
		state.Event{TS: "t1", TaskID: "task-prog", TransitionSeq: 1, Stage: state.StageDev, Event: "task_initialized", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending},
	)

	hub := NewTaskEventHub()
	rr := &recordingRouter{}
	w := NewWatcher(runsRoot, statePath, time.Hour, hub, rr)
	// Seed baseline cursor (seq 1) before subscribing to live global SSE stream.
	w.tick(context.Background())
	w.RegisterTaskRoute("task-prog", "feishu-main", "oc_origin_chat", "")

	globalCh, unsub := hub.SubscribeGlobal()
	defer unsub()

	// RUNNING stage progress must NOT ring the IM doorbell, while still fanning out to Web SSE.
	if err := state.AppendEvent(filepath.Join(runsRoot, "task-prog"), state.Event{
		TS: "t2", TaskID: "task-prog", TransitionSeq: 2, Stage: state.StageDev, Event: "stage_started",
		TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending, Summary: "starting dev (v1)",
	}); err != nil {
		t.Fatal(err)
	}
	w.tick(context.Background())

	if len(rr.alerts) != 0 {
		t.Fatalf("RUNNING progress must keep IM doorbell silent, got %d alerts", len(rr.alerts))
	}
	select {
	case gev := <-globalCh:
		if gev.TaskID != "task-prog" || gev.Event == nil || gev.Event.TransitionSeq != 2 {
			t.Fatalf("unexpected global SSE event: %+v", gev)
		}
	default:
		t.Fatal("expected Web SSE global hub to receive RUNNING transition")
	}

	// Terminal completion rings the IM doorbell once with full verification & route metadata.
	st.TransitionSeq = 4
	st.TaskStatus = state.TaskCompleted
	st.QualityStatus = state.QualityPassed
	setPassingVerification(&st)
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatal(err)
	}
	for _, ev := range []state.Event{
		{TS: "t3", TaskID: "task-prog", TransitionSeq: 3, Stage: state.StageTest, Event: "stage_completed", TaskStatus: state.TaskRunning, QualityStatus: state.QualityPending},
		{TS: "t4", TaskID: "task-prog", TransitionSeq: 4, Stage: "delivery", Event: "task_completed", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed},
	} {
		if err := state.AppendEvent(filepath.Join(runsRoot, "task-prog"), ev); err != nil {
			t.Fatal(err)
		}
	}
	w.tick(context.Background())

	if len(rr.alerts) != 1 || rr.alerts[0].Event != "task_completed" || rr.alerts[0].DeliveryMode != DeliveryModeAlert {
		t.Fatalf("expected 1 doorbell alert for task_completed, got %+v", rr.alerts)
	}
	got := rr.alerts[0]
	if got.TaskTitle != "静默门铃与SSE广播验证" || got.TargetChannelID != "feishu-main" || got.TargetChatID != "oc_origin_chat" || got.DevModel != "codex / gpt-5.3-codex" {
		t.Fatalf("unexpected doorbell metadata: %+v", got)
	}
	if got.VerificationConclusion != VerificationPassed {
		t.Fatalf("verification conclusion = %q, want %q", got.VerificationConclusion, VerificationPassed)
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
	rr := &recordingRouter{}
	w := NewWatcher(root, path, time.Hour, nil, rr)
	ctx := context.Background()
	w.tick(ctx)
	w.RegisterTaskRoute(st.TaskID, "feishu", "oc_a", "")
	finish := w.BeginDelivery(st.TaskID, "feishu", "oc_a", "ou_a")
	appendEvent := func(seq int64, name string) {
		t.Helper()
		if err := state.AppendEvent(dir, event(seq, name)); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent(2, "local_committed")
	w.tick(ctx)
	if c, _ := w.CursorFor(st.TaskID); c.LastTransitionSeq != 1 || len(rr.alerts) != 0 {
		t.Fatal("advanced before the button response")
	}
	finish(2, "commit-1")

	w = NewWatcher(root, path, time.Hour, nil, rr)
	if err := w.LoadCursor(); err != nil {
		t.Fatal(err)
	}
	w.tick(ctx)
	if len(rr.alerts) != 0 {
		t.Fatalf("receipt must suppress duplicate doorbell alert after callback response: alerts=%d", len(rr.alerts))
	}
	for _, n := range []Notification{
		{TaskID: st.TaskID, Event: "branch_committed", TransitionSeq: 2, DeliveryCommitSHA: "other", TargetChannelID: "feishu", TargetChatID: "oc_a"},
		{TaskID: st.TaskID, Event: "local_committed", TransitionSeq: 2, DeliveryCommitSHA: "commit-1", TargetChannelID: "feishu", TargetChatID: "oc_b"},
		{TaskID: st.TaskID, Event: "local_committed", TransitionSeq: 2, DeliveryCommitSHA: "commit-1", TargetChannelID: "telegram", TargetChatID: "oc_a"},
		{TaskID: st.TaskID, Event: "stage_failed", TransitionSeq: 2, DeliveryCommitSHA: "commit-1", TargetChannelID: "feishu", TargetChatID: "oc_a"},
	} {
		if w.deliveryAcknowledged(n) {
			t.Fatalf("overbroad receipt: %+v", n)
		}
	}
	appendEvent(3, "branch_committed")
	w.BeginDelivery(st.TaskID, "feishu", "oc_b", "ou_b")(3, "commit-1")
	appendEvent(4, "local_committed")
	w.BeginDelivery(st.TaskID, "feishu", "oc_a", "ou_a")(0, "")
	appendEvent(5, "stage_failed")
	w.tick(ctx)
	if len(rr.alerts) != 3 || rr.alerts[0].Event != "branch_committed" || rr.alerts[2].Event != "stage_failed" {
		t.Fatalf("missing independent or failed delivery: %+v", rr.alerts)
	}
}
