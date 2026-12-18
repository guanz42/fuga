package serve

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"fuga/internal/gitops"
	"fuga/internal/presentation"
	"fuga/internal/report"
	"fuga/internal/state"
	"fuga/internal/validator"
)

const DeliveryModeAlert = "alert"

// BlockingItem describes one currently-blocking finding surfaced to a notification.
type BlockingItem struct {
	Stage     string `json:"stage"`
	FindingID string `json:"finding_id"`
	AttemptID string `json:"attempt_id"`
	Severity  string `json:"severity"`
	Claim     string `json:"claim"`
	Location  string `json:"location,omitempty"`
}

// StageTimelineItem summarizes one required workflow stage for UI stepper rendering.
type StageTimelineItem struct {
	Stage      string `json:"stage"`
	Status     string `json:"status"` // "done" | "running" | "needs_fix" | "blocked" | "pending"
	Executor   string `json:"executor,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// Notification is the structured payload handed to a NotificationRouter on high-signal human
// checkpoints, failures, or completion (stateless IM Doorbell mode).
type Notification struct {
	TaskID                 string
	TaskTitle              string
	RepoAlias              string
	BaseSHA                string
	CheckpointSHA          string
	TransitionSeq          int64
	Stage                  string
	Event                  string
	DeliveryMode           string
	TargetChannelID        string
	TargetChatID           string
	TargetThreadID         string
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
	DiffStat               *DiffStat
	DeliveryReadiness      *gitops.DeliveryReadiness
	VerificationConclusion VerificationConclusion
	VerificationHistorical bool
	DesignReviewSummary    string
	IsDesignConfirm        bool
	ProcessState           string
	HasDesign              bool
	DeliveryModeLabel      string
	DeliveryBranch         string
	DeliveryCommitSHA      string
	Blocking               []BlockingItem
	IgnoredFindings        []state.IgnoredFinding
	ConsoleURL             string
	ConsoleDiffURL         string
	ConsoleEvidenceURL     string
	CandidateAvailable     bool
	CanCancel              bool
	Stale                  bool
}

// NotificationRouter is the stateless outbound doorbell sink wired into Watcher.
type NotificationRouter interface {
	Name() string
	DispatchAlert(ctx context.Context, n Notification) error
}

// TaskRouteRegistrar coordinates delivery receipt deduplication when a quick local merge is
// triggered directly from an IM doorbell card button.
type TaskRouteRegistrar interface {
	RegisterTaskRoute(taskID, channelID, chatID, threadID string)
	BeginDelivery(taskID, channelID, chatID, userID string) func(seq int64, sha string)
}

// alertEvents trigger an IM doorbell notification (zero progress-card chatter during RUNNING).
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

var terminalTaskStatuses = map[string]struct{}{
	state.TaskWaitingUser: {},
	state.TaskCompleted:   {},
	state.TaskFailed:      {},
}

var notableQualityStatuses = map[string]struct{}{
	state.QualityPassed:            {},
	state.QualityAcceptedWithRisks: {},
	state.QualityFailed:            {},
}

func classifyNotification(ev state.Event, prev TaskCursor) string {
	if ev.Event == "task_initialized" || ev.Event == "human_steered" || ev.Event == "finding_ignored" {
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
	return ""
}

func isNotifiableTransition(ev state.Event, prev TaskCursor) bool {
	return classifyNotification(ev, prev) != ""
}

func (w *Watcher) notificationForEvent(taskDir string, ev state.Event, prev TaskCursor) (Notification, bool) {
	mode := classifyNotification(ev, prev)
	if mode == "" {
		return Notification{}, false
	}
	return w.buildNotification(taskDir, ev, mode), true
}

func (w *Watcher) buildNotification(taskDir string, ev state.Event, mode string) Notification {
	route := w.taskRoute(ev.TaskID)
	n := Notification{
		TaskID:             ev.TaskID,
		TransitionSeq:      ev.TransitionSeq,
		Stage:              ev.Stage,
		Event:              ev.Event,
		DeliveryMode:       mode,
		TargetChannelID:    route.ChannelID,
		TargetChatID:       route.ChatID,
		TargetThreadID:     route.ThreadID,
		TaskStatus:         ev.TaskStatus,
		QualityStatus:      ev.QualityStatus,
		Summary:            ev.Summary,
		ReasonCode:         ev.ReasonCode,
		ConsoleURL:         w.consoleURL(ev.TaskID, "overview", route.ChannelID),
		ConsoleDiffURL:     w.consoleURL(ev.TaskID, "diff", route.ChannelID),
		ConsoleEvidenceURL: w.consoleURL(ev.TaskID, "evidence", route.ChannelID),
	}
	var st state.TaskState
	if taskDir != "" {
		if loaded, err := state.Load(taskDir); err == nil && loaded.TaskID == ev.TaskID {
			st = loaded
			PopulateNotificationFromState(taskDir, st, &n, w.jobActive)
			if alias := w.repoAliasForPath(st.OrigRepo); alias != "" {
				n.RepoAlias = alias
			}
		}
	}
	n.VerificationHistorical = st.TaskID == "" || ev.TransitionSeq == 0 || st.TransitionSeq != ev.TransitionSeq
	n.VerificationConclusion = n.verificationForEvent(st)
	return n
}

func (w *Watcher) repoAliasForPath(origRepo string) string {
	origRepo = filepath.Clean(strings.TrimSpace(origRepo))
	if origRepo == "" {
		return ""
	}
	for alias, p := range w.remote.AllowedRepos {
		if filepath.Clean(strings.TrimSpace(p)) == origRepo {
			return alias
		}
	}
	return filepath.Base(origRepo)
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

// BuildStageTimeline summarizes each required stage's progress and executor for UI rendering.
func BuildStageTimeline(st state.TaskState) []StageTimelineItem {
	stages := st.RequiredStages()
	items := make([]StageTimelineItem, 0, len(stages)+1)
	if src := st.DiscussionSource; src != nil {
		items = append(items, StageTimelineItem{Stage: state.StageDiscussion, Status: "done", Executor: fmt.Sprintf("需求确认 v%d", src.Version)})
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
		return "本地验证"
	}
	if p != "" && m != "" {
		return p + " / " + m
	}
	if m != "" {
		return m
	}
	return p
}

// PopulateNotificationFromState fills Notification fields from a live TaskState.
func PopulateNotificationFromState(taskDir string, st state.TaskState, n *Notification, active jobActive) {
	n.TaskTitle = strings.TrimSpace(st.Title)
	if n.RepoAlias == "" && st.OrigRepo != "" {
		n.RepoAlias = filepath.Base(st.OrigRepo)
	}
	n.BaseSHA = strings.TrimSpace(st.BaseSHA)
	n.CheckpointSHA = strings.TrimSpace(st.CheckpointSHA)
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
	n.StageTimeline = BuildStageTimeline(st)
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
	if len(st.IgnoredFindings) > 0 {
		n.IgnoredFindings = append([]state.IgnoredFinding(nil), st.IgnoredFindings...)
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
		if n.CandidateAvailable || n.TaskStatus == state.TaskCompleted {
			n.DiffStat = ComputeDiffStat(taskDir, st)
		}
		if st.TaskStatus == state.TaskCompleted &&
			(st.QualityStatus == state.QualityPassed || st.QualityStatus == state.QualityAcceptedWithRisks) &&
			n.DeliveryBranch == "" && n.CandidateAvailable {
			rd := inspectTaskDeliveryReadiness(taskDir, st)
			n.DeliveryReadiness = &rd
		}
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
		}
	}
}

func inspectTaskDeliveryReadiness(taskDir string, st state.TaskState) gitops.DeliveryReadiness {
	patchRel := "candidate.patch"
	if st.Evidence.Patch != nil && st.Evidence.Patch.PatchPath != "" && filepath.IsLocal(st.Evidence.Patch.PatchPath) {
		patchRel = st.Evidence.Patch.PatchPath
	}
	return gitops.InspectDeliveryTarget(st.OrigRepo, filepath.Join(taskDir, patchRel))
}

func (w *Watcher) consoleURL(taskID, tab, channelID string) string {
	base := strings.TrimRight(strings.TrimSpace(w.consoleBaseURL), "/")
	if base == "" {
		return ""
	}
	if w.handoff != nil {
		return w.handoff.BuildTaskURL(base, taskID, tab, channelID, "")
	}
	target := base + "/tasks/" + taskID
	if tab != "" && tab != "overview" {
		target += "#" + tab
	}
	return target
}

var (
	notificationRetries = 2
	notificationBackoff = 200 * time.Millisecond
	notificationTimeout = 10 * time.Second
)

func (w *Watcher) dispatchNotifications(ctx context.Context, taskDir string, events []state.Event, cursor TaskCursor) {
	if w.router == nil {
		return
	}
	prev := cursor
	var alerts []state.Event
	for _, ev := range events {
		if classifyNotification(ev, prev) == DeliveryModeAlert {
			alerts = append(alerts, ev)
		}
		prev = TaskCursor{
			LastTransitionSeq: ev.TransitionSeq,
			LastTaskStatus:    ev.TaskStatus,
			LastQualityStatus: ev.QualityStatus,
		}
	}
	for _, ev := range alerts {
		if ctx.Err() != nil {
			return
		}
		alertNotif := w.buildNotification(taskDir, ev, DeliveryModeAlert)
		if !w.deliveryAcknowledged(alertNotif) {
			w.dispatchAlertWithRetry(ctx, alertNotif)
		}
	}
}

func (w *Watcher) dispatchAlertWithRetry(ctx context.Context, n Notification) {
	for attempt := 0; attempt <= notificationRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(notificationBackoff):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
		err := w.router.DispatchAlert(attemptCtx, n)
		cancel()
		if err == nil {
			return
		}
		slog.Warn("serve: doorbell alert delivery failed",
			"router", w.router.Name(), "task_id", n.TaskID, "transition_seq", n.TransitionSeq,
			"event", n.Event, "attempt", attempt, "error", err)
	}
}

// FakeRouter is an in-memory NotificationRouter for unit tests.
type FakeRouter struct {
	mu       sync.Mutex
	alerts   []Notification
	failNext int
	name     string
}

func NewFakeRouter(failNext int) *FakeRouter {
	return &FakeRouter{failNext: failNext, name: "fake"}
}

func (f *FakeRouter) Name() string {
	if f.name == "" {
		return "fake"
	}
	return f.name
}

func (f *FakeRouter) DispatchAlert(_ context.Context, n Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return fmt.Errorf("fake router: simulated failure")
	}
	f.alerts = append(f.alerts, n)
	return nil
}

func (f *FakeRouter) Received() []Notification {
	return f.Alerts()
}

func (f *FakeRouter) Alerts() []Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Notification, len(f.alerts))
	copy(out, f.alerts)
	return out
}
