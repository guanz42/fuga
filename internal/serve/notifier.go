package serve

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"fuga/internal/presentation"
	"fuga/internal/report"
	"fuga/internal/state"
	"fuga/internal/validator"
)

const (
	DeliveryModeProgress = "progress"
	DeliveryModeAlert    = "alert"
)

// BlockingItem describes one currently-blocking finding surfaced to a notification.
type BlockingItem struct {
	Stage     string `json:"stage"`
	FindingID string `json:"finding_id"`
	AttemptID string `json:"attempt_id"` // report attempt_id used to disambiguate ignore --report
	Severity  string `json:"severity"`
	Claim     string `json:"claim"`
}

// StageTimelineItem summarizes one required workflow stage for progress card rendering.
type StageTimelineItem struct {
	Stage      string
	Status     string // "done" | "running" | "needs_fix" | "blocked" | "pending"
	Executor   string
	DurationMS int64
}

// Notification is the structured payload handed to a Notifier when a task undergoes a real
// state transition worth telling a human about (docs/TECH_DESIGN.md §8.1).
type Notification struct {
	TaskID                 string
	TaskTitle              string
	TransitionSeq          int64
	Stage                  string
	Event                  string
	DeliveryMode           string // DeliveryModeProgress | DeliveryModeAlert
	TargetChatID           string // optional per-task override chat_id (empty -> notifier default)
	TaskStatus             string
	QualityStatus          string
	Summary                string
	ReasonCode             string
	StageExecutor          string
	StageDurationMS        int64
	DesignModel            string
	DesignReviewModel      string
	DevModel               string
	ReviewModel            string
	DesignRevision         int
	CodeRevision           int
	MaxRevisions           int
	AgentCallsUsed         int
	MaxAgentCalls          int
	TokensUsed             *int64
	CostUSD                *float64
	StageTimeline          []StageTimelineItem
	VerificationConclusion VerificationConclusion
	VerificationHistorical bool
	DesignReviewSummary    string
	DesignPreview          string
	IsDesignConfirm        bool
	DesignChat             bool
	ProcessState           string
	HasDesign              bool
	DeliveryModeLabel      string
	DeliveryBranch         string
	DeliveryCommitSHA      string
	Blocking               []BlockingItem
	ConsoleURL             string
	CandidateAvailable     bool
	CanCancel              bool
	Stale                  bool
}

// Notifier is a pluggable outbound notification sink (Feishu in production, FakeNotifier in tests).
type Notifier interface {
	Name() string
	Notify(ctx context.Context, n Notification) error
}

// ProgressNotifier is an optional Notifier extension supporting message-ID tracking and in-place
// progress card patching (Scheme A: live-updated main progress card + fresh alert cards).
type ProgressNotifier interface {
	Notifier
	SendAndTrack(ctx context.Context, n Notification) (messageID string, err error)
	PatchProgress(ctx context.Context, messageID string, n Notification) error
}

// TaskChatRegistrar allows inbound adapters (e.g. Feishu create-task card) to bind a task's
// originating chat_id and initial progress card message_id to Watcher persistence.
type TaskChatRegistrar interface {
	RegisterTaskChat(taskID, chatID, progressMsgID string)
	// Finish with (0, "") when no receipt reached the originating chat.
	BeginDelivery(taskID, chatID, openID string) func(seq int64, sha string)
}

// alertEvents always trigger a fresh alert card regardless of prior status delta.
var alertEvents = map[string]struct{}{
	"stage_blocked":                {},
	"stage_failed":                 {},
	"probe_failed":                 {},
	"admission_rejected":           {},
	"rebind_rejected":              {},
	"revision_exhausted":           {},
	"budget_exhausted":             {},
	"awaiting_design_confirmation": {},
	"verification_failed":          {},
	"verification_tamper":          {},
	"tamper_detected":              {},
	"workspace_dirty":              {},
	"validation_failed":            {},
	"model_identity_violation":     {},
	"hook_blocked":                 {},
	"checkpoint_failed":            {},
	"process_unknown":              {},
	"patch_verify_failed":          {},
	"task_waiting":                 {},
	"task_completed":               {},
	"task_cancelled":               {},
	"local_committed":              {},
	"branch_committed":             {},
}

// progressEvents refresh the task's live progress card without spamming fresh alert messages.
var progressEvents = map[string]struct{}{
	"models_admitted": {},
	"models_rebound":  {},
	"resume_started":  {},
	"stage_started":   {},
	"stage_completed": {},
	"stage_needs_fix": {},
	"finding_ignored": {},
}

// terminalTaskStatuses trigger an alert notification when a task transitions into them.
var terminalTaskStatuses = map[string]struct{}{
	state.TaskWaitingUser: {},
	state.TaskCompleted:   {},
	state.TaskFailed:      {},
}

// notableQualityStatuses trigger an alert notification when the quality status changes into them.
var notableQualityStatuses = map[string]struct{}{
	state.QualityPassed:            {},
	state.QualityAcceptedWithRisks: {},
	state.QualityFailed:            {},
}

// classifyNotification classifies ev relative to prev into DeliveryModeAlert, DeliveryModeProgress,
// or "" (skip). task_initialized is explicitly skipped so creating and immediately running a task
// never emits a misleading WAITING_USER alert card.
func classifyNotification(ev state.Event, prev TaskCursor) string {
	if ev.Event == "task_initialized" {
		return ""
	}
	if _, ok := alertEvents[ev.Event]; ok {
		return DeliveryModeAlert
	}
	if _, ok := terminalTaskStatuses[ev.TaskStatus]; ok && ev.TaskStatus != prev.LastTaskStatus {
		return DeliveryModeAlert
	}
	if _, ok := notableQualityStatuses[ev.QualityStatus]; ok && ev.QualityStatus != prev.LastQualityStatus {
		return DeliveryModeAlert
	}
	if _, ok := progressEvents[ev.Event]; ok {
		return DeliveryModeProgress
	}
	return ""
}

// isNotifiableTransition reports whether ev (relative to prev) produces either a progress update
// or an alert notification.
func isNotifiableTransition(ev state.Event, prev TaskCursor) bool {
	return classifyNotification(ev, prev) != ""
}

// NotificationForEvent decides whether ev (relative to the prior cursor) is a real transition worth
// notifying, and if so builds its Notification. It returns (zero, false) when ev should be skipped.
func (w *Watcher) notificationForEvent(taskDir string, ev state.Event, prev TaskCursor) (Notification, bool) {
	mode := classifyNotification(ev, prev)
	if mode == "" {
		return Notification{}, false
	}
	return w.buildNotification(taskDir, ev, mode), true
}

func (w *Watcher) buildNotification(taskDir string, ev state.Event, mode string) Notification {
	n := Notification{
		TaskID:        ev.TaskID,
		TransitionSeq: ev.TransitionSeq,
		Stage:         ev.Stage,
		Event:         ev.Event,
		DeliveryMode:  mode,
		TargetChatID:  w.taskChatID(ev.TaskID),
		TaskStatus:    ev.TaskStatus,
		QualityStatus: ev.QualityStatus,
		Summary:       ev.Summary,
		ReasonCode:    ev.ReasonCode,
		ConsoleURL:    w.consoleURL(ev.TaskID),
	}
	n.DesignChat = w.feishu.Discussion.Enabled && n.TargetChatID != ""
	var st state.TaskState
	if taskDir != "" {
		if loaded, err := state.Load(taskDir); err == nil && loaded.TaskID == ev.TaskID {
			st = loaded
			PopulateNotificationFromState(taskDir, st, &n, w.jobActive)
		}
	}
	n.VerificationHistorical = st.TaskID == "" || ev.TransitionSeq == 0 || st.TransitionSeq != ev.TransitionSeq
	n.VerificationConclusion = n.verificationForEvent(st)
	return n
}

// FormatModelBinding formats a frozen model binding as "cli / actual_model".
func FormatModelBinding(mb *state.ModelBinding) string {
	if mb == nil {
		return ""
	}
	cli := strings.TrimSpace(mb.CLI)
	model := strings.TrimSpace(mb.ActualModel)
	switch {
	case cli != "" && model != "":
		return cli + " / " + model
	case model != "":
		return model
	default:
		return cli
	}
}

func formatRoleExecutor(stage, providerName, model string, st state.TaskState) string {
	p := strings.TrimSpace(providerName)
	m := strings.TrimSpace(model)
	pair := ""
	switch {
	case p != "" && m != "":
		pair = p + " / " + m
	case m != "":
		pair = m
	case p != "":
		pair = p
	}
	stage = strings.TrimPrefix(stage, "probe-")
	switch stage {
	case state.StageDesign, state.StageDev, state.StageDesignReview, state.StageReview:
		if pair == "" {
			pair = FormatModelBinding(st.Models.ForStage(stage))
		}
		label := presentation.StageLabel(stage) + " Agent"
		if pair != "" {
			return label + "（" + pair + "）"
		}
		return label
	case state.StageTest:
		return "本地验证命令"
	case "delivery", "patch":
		return "本地 Git 交付"
	case "probe":
		return "模型准入探测"
	default:
		return pair
	}
}

func resolveStageExecutor(st state.TaskState, stage, eventName string, seq int64) (string, int64) {
	if eventName == "stage_started" {
		return formatRoleExecutor(stage, "", "", st), 0
	}
	for i := len(st.StageHistory) - 1; i >= 0; i-- {
		rec := st.StageHistory[i]
		if rec.TransitionSeq == seq && rec.Stage == stage {
			return formatRoleExecutor(stage, rec.Provider, rec.Model, st), rec.DurationMS
		}
	}
	for i := len(st.StageHistory) - 1; i >= 0; i-- {
		rec := st.StageHistory[i]
		if rec.Stage == stage {
			return formatRoleExecutor(stage, rec.Provider, rec.Model, st), rec.DurationMS
		}
	}
	return formatRoleExecutor(stage, "", "", st), 0
}

func buildStageTimeline(st state.TaskState) []StageTimelineItem {
	stages := st.RequiredStages()
	items := make([]StageTimelineItem, 0, len(stages)+1)
	if src := st.DiscussionSource; src != nil {
		items = append(items, StageTimelineItem{Stage: state.StageDiscussion, Status: "done", Executor: fmt.Sprintf("已确认 v%d", src.Version)})
	}
	for _, s := range stages {
		var latest *state.StageRecord
		for i := len(st.StageHistory) - 1; i >= 0; i-- {
			if st.StageHistory[i].Stage == s {
				latest = &st.StageHistory[i]
				break
			}
		}
		item := StageTimelineItem{Stage: s, Status: "pending"}
		if latest != nil {
			item.DurationMS = latest.DurationMS
			item.Executor = shortStageExecutor(s, latest.Provider, latest.Model, st)
		} else {
			item.Executor = shortStageExecutor(s, "", "", st)
		}
		switch {
		case st.IsStageValidlyCompleted(s):
			item.Status = "done"
		case st.CurrentStage == s && st.TaskStatus == state.TaskRunning:
			item.Status = "running"
		case latest != nil && latest.Result == state.StageResultNeedsFix:
			item.Status = "needs_fix"
		case st.CurrentStage == s && (st.TaskStatus == state.TaskWaitingUser || st.TaskStatus == state.TaskFailed):
			item.Status = "blocked"
		}
		items = append(items, item)
	}
	return items
}

func shortStageExecutor(stage, providerName, model string, st state.TaskState) string {
	p := strings.TrimSpace(providerName)
	m := strings.TrimSpace(model)
	switch stage {
	case state.StageDesign, state.StageDev, state.StageDesignReview, state.StageReview:
		if p == "" && m == "" {
			return FormatModelBinding(st.Models.ForStage(stage))
		}
	case state.StageTest:
		return "本地命令"
	}
	if p != "" && m != "" {
		return p + " / " + m
	}
	if m != "" {
		return m
	}
	return p
}

// PopulateNotificationFromState fills Notification fields from a live TaskState (shared by Watcher
// and Feishu CardActionHandler so cards rendered by callbacks carry the same rich metadata).
func PopulateNotificationFromState(taskDir string, st state.TaskState, n *Notification, active jobActive) {
	n.TaskTitle = strings.TrimSpace(st.Title)
	n.ProcessState = st.ProcessState
	n.HasDesign = st.ActiveDesignPath != ""
	n.CandidateAvailable = st.CandidateAvailable && st.CheckpointSHA != ""
	if st.EnableDesignStage {
		n.DesignModel = FormatModelBinding(st.Models.ForStage(state.StageDesign))
		n.DesignReviewModel = FormatModelBinding(st.Models.ForStage(state.StageDesignReview))
	}
	n.DevModel = FormatModelBinding(st.Models.Dev)
	n.ReviewModel = FormatModelBinding(st.Models.Review)
	n.DesignRevision = st.DesignRevisionCount
	n.CodeRevision = st.CodeRevisionCount
	n.MaxRevisions = st.MaxRevisions
	n.AgentCallsUsed = st.AgentCallsUsed
	n.MaxAgentCalls = st.MaxAgentCalls
	n.StageExecutor, n.StageDurationMS = resolveStageExecutor(st, n.Stage, n.Event, n.TransitionSeq)
	n.StageTimeline = buildStageTimeline(st)
	n.Stale = n.TransitionSeq != 0 && n.TransitionSeq != st.TransitionSeq
	n.IsDesignConfirm = n.Event == "awaiting_design_confirmation" ||
		(st.PauseAfterDesign && st.TaskStatus == state.TaskWaitingUser &&
			st.IsStageValidlyCompleted(state.StageDesignReview) && !st.IsStageValidlyCompleted(state.StageDev))
	if active != nil {
		n.CanCancel = st.TaskStatus == state.TaskRunning && active(st.TaskID)
	}
	if del := st.Evidence.Delivery; del != nil && del.CommitSHA != "" {
		n.DeliveryModeLabel = del.Mode
		n.DeliveryBranch = del.Branch
		n.DeliveryCommitSHA = del.CommitSHA
	}

	var totalTokens int64
	var hasTokens bool
	var totalCost float64
	var hasCost bool
	for _, rec := range st.StageHistory {
		if rec.TokensUsed != nil {
			totalTokens += *rec.TokensUsed
			hasTokens = true
		}
		if rec.CostUSD != nil {
			totalCost += *rec.CostUSD
			hasCost = true
		}
	}
	if hasTokens {
		n.TokensUsed = &totalTokens
	}
	if hasCost {
		n.CostUSD = &totalCost
	}

	if taskDir != "" {
		n.Blocking = openBlockingItems(buildReviewViews(taskDir, st))

		if n.IsDesignConfirm {
			if rev := st.Evidence.DesignReview; rev != nil && rev.ReportPath != "" {
				if raw, rerr := report.ReadReview(taskDir, rev.ReportPath); rerr == nil {
					counts := raw.SeverityCounts()
					var notes []string
					if counts[validator.SeverityMedium] > 0 {
						notes = append(notes, fmt.Sprintf("中 %d", counts[validator.SeverityMedium]))
					}
					if counts[validator.SeverityLow] > 0 {
						notes = append(notes, fmt.Sprintf("低 %d", counts[validator.SeverityLow]))
					}
					sum := strings.TrimSpace(raw.Summary)
					if len(notes) > 0 {
						sum += "（非阻塞建议：" + strings.Join(notes, " · ") + "）"
					}
					n.DesignReviewSummary = strings.TrimSpace(sum)
				}
			}
			if design, err := loadActiveDesign(taskDir, st); err == nil {
				n.DesignPreview = truncateDesign(design, 550, "\n…（点击下方「查看完整设计稿」阅读全文）")
			}
		}
	}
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

type classifiedEvent struct {
	ev   state.Event
	mode string
}

// collapseBatchEvents removes redundant stage_completed notifications that immediately precede a
// terminal or design-confirmation event in the same poll batch.
func collapseBatchEvents(items []classifiedEvent) []classifiedEvent {
	hasTaskCompleted := false
	hasDesignConfirm := false
	for _, it := range items {
		if it.ev.Event == "task_completed" {
			hasTaskCompleted = true
		}
		if it.ev.Event == "awaiting_design_confirmation" {
			hasDesignConfirm = true
		}
	}
	out := make([]classifiedEvent, 0, len(items))
	for _, it := range items {
		if hasTaskCompleted && it.ev.Event == "stage_completed" && it.ev.Stage == state.StageTest {
			continue
		}
		if hasDesignConfirm && it.ev.Event == "stage_completed" && it.ev.Stage == state.StageDesignReview {
			continue
		}
		out = append(out, it)
	}
	return out
}

// A missing or revoked private route must never fall back to the global chat.
func (w *Watcher) discussionRouteAllowed(taskDir string) bool {
	id := filepath.Base(taskDir)
	if !strings.HasPrefix(id, "disc-") || !validDiscussionID(strings.TrimPrefix(id, "disc-")) {
		return true
	}
	st, err := state.Load(taskDir)
	if err != nil || st.TaskID != id {
		return false
	}
	if st.DiscussionSource == nil {
		return true
	}
	chat := w.taskChatID(id)
	f := w.feishu
	if chat == "" || len(f.AllowedChatIDs) > 0 && !slices.ContainsFunc(f.AllowedChatIDs, func(v string) bool { return strings.TrimSpace(v) == chat }) {
		return false
	}
	for _, user := range f.AllowedOpenIDs {
		if discussionRouteHash(strings.TrimSpace(f.AppID), strings.TrimSpace(user), chat) == st.DiscussionSource.RouteHash {
			return true
		}
	}
	return false
}

// dispatchNotifications sends notifications for the given notifiable events via the notifier with
// bounded retries. When the notifier implements ProgressNotifier (Feishu), routine progress events
// patch the task's live progress card in place while alert/terminal events send fresh cards.
func (w *Watcher) dispatchNotifications(ctx context.Context, taskDir string, events []state.Event, cursor TaskCursor) {
	if w.notifier == nil {
		return
	}
	prev := cursor
	var classified []classifiedEvent
	for _, ev := range events {
		if mode := classifyNotification(ev, prev); mode != "" {
			classified = append(classified, classifiedEvent{ev: ev, mode: mode})
		}
		prev = TaskCursor{
			LastTransitionSeq: ev.TransitionSeq,
			LastTaskStatus:    ev.TaskStatus,
			LastQualityStatus: ev.QualityStatus,
		}
	}
	classified = collapseBatchEvents(classified)
	if len(classified) == 0 || !w.discussionRouteAllowed(taskDir) {
		return
	}

	if pn, ok := w.notifier.(ProgressNotifier); ok {
		w.dispatchWithProgressCard(ctx, pn, taskDir, classified)
		return
	}

	for _, it := range classified {
		if ctx.Err() != nil {
			return
		}
		n := w.buildNotification(taskDir, it.ev, it.mode)
		if !w.deliveryAcknowledged(n) {
			w.sendWithRetry(ctx, n)
		}
	}
}

func (w *Watcher) dispatchWithProgressCard(ctx context.Context, pn ProgressNotifier, taskDir string, items []classifiedEvent) {
	var taskID string
	var latestProgress *state.Event
	var alerts []state.Event
	for i := range items {
		taskID = items[i].ev.TaskID
		if items[i].mode == DeliveryModeAlert {
			alerts = append(alerts, items[i].ev)
		} else {
			evCopy := items[i].ev
			latestProgress = &evCopy
		}
	}

	// 1. Update or create the live main progress card for routine progress (or sync existing main
	// card on alerts so it never stays stale).
	progressMsgID := w.progressCardID(taskID)
	var progressEv *state.Event
	if len(alerts) > 0 && progressMsgID != "" {
		evCopy := alerts[len(alerts)-1]
		progressEv = &evCopy
	} else if latestProgress != nil {
		progressEv = latestProgress
	}

	if progressEv != nil && ctx.Err() == nil {
		pnNotif := w.buildNotification(taskDir, *progressEv, DeliveryModeProgress)
		if progressMsgID != "" {
			if err := w.patchWithRetry(ctx, pn, progressMsgID, pnNotif); err != nil && len(alerts) == 0 {
				if newID, serr := w.sendTrackedWithRetry(ctx, pn, pnNotif); serr == nil && newID != "" {
					w.setProgressCardID(taskID, newID)
				}
			}
		} else if len(alerts) == 0 {
			if newID, serr := w.sendTrackedWithRetry(ctx, pn, pnNotif); serr == nil && newID != "" {
				w.setProgressCardID(taskID, newID)
			}
		}
	}

	// 2. Always send fresh alert cards for blocking, failure, confirmation, and terminal events.
	for _, ev := range alerts {
		if ctx.Err() != nil {
			return
		}
		alertNotif := w.buildNotification(taskDir, ev, DeliveryModeAlert)
		if !w.deliveryAcknowledged(alertNotif) {
			_, _ = w.sendTrackedWithRetry(ctx, pn, alertNotif)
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

func (w *Watcher) sendTrackedWithRetry(ctx context.Context, pn ProgressNotifier, n Notification) (string, error) {
	var lastErr error
	for attempt := 0; attempt <= notificationRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(notificationBackoff):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
		msgID, err := pn.SendAndTrack(attemptCtx, n)
		cancel()
		if err == nil {
			return msgID, nil
		}
		lastErr = err
		slog.Warn("serve: notification delivery failed",
			"notifier", pn.Name(), "task_id", n.TaskID, "transition_seq", n.TransitionSeq,
			"event", n.Event, "mode", n.DeliveryMode, "attempt", attempt, "error", err)
	}
	return "", lastErr
}

func (w *Watcher) patchWithRetry(ctx context.Context, pn ProgressNotifier, messageID string, n Notification) error {
	var lastErr error
	for attempt := 0; attempt <= notificationRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(notificationBackoff):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
		err := pn.PatchProgress(attemptCtx, messageID, n)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		slog.Warn("serve: progress card patch failed",
			"notifier", pn.Name(), "task_id", n.TaskID, "message_id", messageID,
			"event", n.Event, "attempt", attempt, "error", err)
	}
	return lastErr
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
