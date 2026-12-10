package serve

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"fuga/internal/report"
	"fuga/internal/state"
)

// BlockingItem describes one currently-blocking finding surfaced to a notification.
type BlockingItem struct {
	Stage      string `json:"stage"`
	FindingID  string `json:"finding_id"`
	AttemptID  string `json:"attempt_id"` // report attempt_id used to disambiguate ignore --report
	ReportPath string `json:"report_path,omitempty"`
	Severity   string `json:"severity"`
	Claim      string `json:"claim"`
}

// Notification is the structured payload handed to a Notifier when a task undergoes a real
// state transition worth telling a human about (docs/TECH_DESIGN.md §8.1).
type Notification struct {
	TaskID             string
	TransitionSeq      int64
	Stage              string
	Event              string
	TaskStatus         string
	QualityStatus      string
	Summary            string
	ReasonCode         string
	Blocking           []BlockingItem
	ConsoleURL         string
	CandidateAvailable bool
}

// Notifier is a pluggable outbound notification sink (Feishu in production, FakeNotifier in tests).
type Notifier interface {
	Name() string
	Notify(ctx context.Context, n Notification) error
}

// blockingEvents are event kinds that always warrant a notification regardless of status delta.
var blockingEvents = map[string]struct{}{
	"stage_blocked":                {},
	"revision_exhausted":           {},
	"budget_exhausted":             {},
	"awaiting_design_confirmation": {},
	"verification_failed":          {},
	"tamper_detected":              {},
	"process_unknown":              {},
	"patch_verify_failed":          {},
	"admission_rejected":           {},
	"tests_failed":                 {},
}

// terminalTaskStatuses trigger a notification when a task enters them.
var terminalTaskStatuses = map[string]struct{}{
	state.TaskWaitingUser: {},
	state.TaskCompleted:   {},
	state.TaskFailed:      {},
}

// notableQualityStatuses trigger a notification when the quality status changes into them.
var notableQualityStatuses = map[string]struct{}{
	state.QualityPassed:            {},
	state.QualityAcceptedWithRisks: {},
	state.QualityFailed:            {},
}

// NotificationForEvent decides whether ev (relative to the prior cursor) is a real transition worth
// notifying, and if so builds its Notification. It returns (zero, false) when ev should be skipped.
func (w *Watcher) notificationForEvent(taskDir string, ev state.Event, prev TaskCursor) (Notification, bool) {
	if !isNotifiableTransition(ev, prev) {
		return Notification{}, false
	}
	candidateAvailable, blocking := loadTaskNotificationFacts(taskDir)
	n := Notification{
		TaskID:             ev.TaskID,
		TransitionSeq:      ev.TransitionSeq,
		Stage:              ev.Stage,
		Event:              ev.Event,
		TaskStatus:         ev.TaskStatus,
		QualityStatus:      ev.QualityStatus,
		Summary:            ev.Summary,
		ReasonCode:         ev.ReasonCode,
		Blocking:           blocking,
		ConsoleURL:         w.consoleURL(ev.TaskID),
		CandidateAvailable: candidateAvailable,
	}
	return n, true
}

// isNotifiableTransition applies docs/TECH_DESIGN.md §8.1 trigger rules.
func isNotifiableTransition(ev state.Event, prev TaskCursor) bool {
	if _, ok := blockingEvents[ev.Event]; ok {
		return true
	}
	if ev.Event == "stage_completed" {
		return true
	}
	if _, ok := terminalTaskStatuses[ev.TaskStatus]; ok && ev.TaskStatus != prev.LastTaskStatus {
		return true
	}
	if _, ok := notableQualityStatuses[ev.QualityStatus]; ok && ev.QualityStatus != prev.LastQualityStatus {
		return true
	}
	return false
}

// loadTaskNotificationFacts reads state.json once to gather CandidateAvailable and currently OPEN
// blocking findings (with attempt_id) for outbound notifications. Best-effort: read errors yield zero values.
func loadTaskNotificationFacts(taskDir string) (bool, []BlockingItem) {
	st, err := state.Load(taskDir)
	if err != nil {
		return false, nil
	}
	candidateAvailable := st.CandidateAvailable && st.CheckpointSHA != ""
	var items []BlockingItem
	for _, rev := range report.CurrentReviews(st) {
		raw, rerr := rev.Read(taskDir)
		if rerr != nil {
			continue
		}
		for _, id := range rev.BlockingFindingIDs {
			if st.HasIgnoredFinding(rev.Stage, rev.TargetHash, rev.AttemptID, id) {
				continue // ignored in state.json: no longer blocking
			}
			item := BlockingItem{Stage: rev.Stage, FindingID: id, AttemptID: rev.AttemptID, ReportPath: rev.ReportPath}
			for _, f := range raw.Findings {
				if f.ID == id {
					item.Severity = f.Severity
					item.Claim = f.Claim
					break
				}
			}
			items = append(items, item)
		}
	}
	return candidateAvailable, items
}

// consoleURL returns the deep link for a task. It requires a configured console base URL: external
// notifications (e.g. Feishu) have no request context, so a bare relative path would be invalid.
// Returns "" when no base URL is configured.
func (w *Watcher) consoleURL(taskID string) string {
	base := strings.TrimRight(strings.TrimSpace(w.consoleBaseURL), "/")
	if base == "" {
		return ""
	}
	return base + "/tasks/" + taskID
}

// notificationRetries and notificationBackoff bound the non-blocking retry policy (§6.2). A failing
// Notify is retried at most twice with a short backoff; it never blocks the engine or crashes serve.
// notificationTimeout caps each individual Notify attempt so a half-open connection can never stall
// the watcher (旁路降级 / R-AC-06).
var (
	notificationRetries = 2
	notificationBackoff = 200 * time.Millisecond
	notificationTimeout = 10 * time.Second
)

// dispatchNotifications sends notifications for the given notifiable events via the notifier with
// bounded retries. It never blocks the caller beyond the retry budget and never panics the watcher.
// Cursor advancement is the caller's responsibility and must happen regardless of send outcome.
func (w *Watcher) dispatchNotifications(ctx context.Context, taskDir string, events []state.Event, cursor TaskCursor) {
	if w.notifier == nil {
		return
	}
	prev := cursor
	for _, ev := range events {
		if ctx.Err() != nil {
			// Local shutdown/cancel: do not burn events against a dead context; leave them unprocessed
			// so the next run re-delivers them (advanceTask will not advance the cursor either).
			return
		}
		n, ok := w.notificationForEvent(taskDir, ev, prev)
		if ok {
			w.sendWithRetry(ctx, n)
		}
		prev = TaskCursor{
			LastTransitionSeq: ev.TransitionSeq,
			LastTaskStatus:    ev.TaskStatus,
			LastQualityStatus: ev.QualityStatus,
		}
	}
}

// sendWithRetry attempts Notify up to 1+notificationRetries times, logging structured warnings on
// failure. Each attempt is bounded by notificationTimeout so a network black hole cannot stall the
// watcher. Send errors are swallowed (旁路降级): the engine and serve keep running.
func (w *Watcher) sendWithRetry(ctx context.Context, n Notification) {
	for attempt := 0; attempt <= notificationRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(notificationBackoff):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
		err := w.notifier.Notify(attemptCtx, n)
		cancel()
		if err == nil {
			return
		}
		slog.Warn("serve: notification delivery failed",
			"notifier", w.notifier.Name(), "task_id", n.TaskID, "transition_seq", n.TransitionSeq,
			"event", n.Event, "attempt", attempt, "error", err)
	}
}

// FakeNotifier is an in-memory Notifier for unit tests. It records every delivered Notification and
// can be configured to fail its first N calls to exercise the retry/旁路降级 path.
type FakeNotifier struct {
	mu       sync.Mutex
	received []Notification
	failNext int
	name     string
}

// NewFakeNotifier returns a FakeNotifier that fails the first failNext deliveries.
func NewFakeNotifier(failNext int) *FakeNotifier {
	return &FakeNotifier{failNext: failNext, name: "fake"}
}

// Name implements Notifier.
func (f *FakeNotifier) Name() string {
	if f.name == "" {
		return "fake"
	}
	return f.name
}

// Notify records the notification (or simulates a failure) per the configured failNext budget.
func (f *FakeNotifier) Notify(_ context.Context, n Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return fmt.Errorf("fake notifier: simulated failure")
	}
	f.received = append(f.received, n)
	return nil
}

// Received returns a copy of the notifications delivered so far.
func (f *FakeNotifier) Received() []Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Notification, len(f.received))
	copy(out, f.received)
	return out
}
