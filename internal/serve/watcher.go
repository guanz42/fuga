package serve

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/state"
)

// TaskEventHub fans out live event notifications to SSE subscribers, keyed by task_id.
type TaskEventHub struct {
	mu   sync.Mutex
	subs map[string]map[chan state.Event]struct{}
}

func NewTaskEventHub() *TaskEventHub {
	return &TaskEventHub{subs: make(map[string]map[chan state.Event]struct{})}
}

func (h *TaskEventHub) Subscribe(taskID string) (<-chan state.Event, func()) {
	ch := make(chan state.Event, 64)
	h.mu.Lock()
	if h.subs[taskID] == nil {
		h.subs[taskID] = make(map[chan state.Event]struct{})
	}
	h.subs[taskID][ch] = struct{}{}
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		if set, ok := h.subs[taskID]; ok {
			if _, exists := set[ch]; exists {
				delete(set, ch)
				close(ch)
			}
			if len(set) == 0 {
				delete(h.subs, taskID)
			}
		}
		h.mu.Unlock()
	}
}

func (h *TaskEventHub) publish(taskID string, ev state.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[taskID] {
		select {
		case ch <- ev:
		default:
		}
	}
}

type pulseRecord struct {
	sentAt   time.Time
	stage    string
	activity string
	tools    int
}

// Watcher periodically scans runsRoot, advances per-task logical cursors persisted in ServeState,
// publishes new events to the SSE hub, forwards notifiable transitions to the multi-channel
// NotificationRouter, and emits throttled live ActivityPulse progress updates for running tasks.
type Watcher struct {
	runsRoot     string
	statePath    string
	pollInterval time.Duration
	now          func() time.Time

	hub            *TaskEventHub
	router         NotificationRouter
	remote         config.RemoteConfig
	jobActive      jobActive
	handoff        HandoffIssuer
	consoleBaseURL string

	baselineSeeded bool

	mu              sync.Mutex
	state           ServeState
	pendingDelivery map[string]int
	lastPulse       map[string]pulseRecord
}

func NewWatcher(runsRoot, statePath string, pollInterval time.Duration, hub *TaskEventHub, router NotificationRouter) *Watcher {
	if pollInterval <= 0 {
		pollInterval = 1000 * time.Millisecond
	}
	if hub == nil {
		hub = NewTaskEventHub()
	}
	return &Watcher{
		runsRoot:     runsRoot,
		statePath:    statePath,
		pollInterval: pollInterval,
		now:          time.Now,
		hub:          hub,
		router:       router,
		state:        newServeState(),
		lastPulse:    make(map[string]pulseRecord),
	}
}

func (w *Watcher) SetRouter(r NotificationRouter)        { w.router = r }
func (w *Watcher) SetRemoteConfig(rc config.RemoteConfig) { w.remote = rc }
func (w *Watcher) SetConsoleBaseURL(u string)            { w.consoleBaseURL = u }
func (w *Watcher) SetHandoffIssuer(h HandoffIssuer)      { w.handoff = h }
func (w *Watcher) SetJobActive(fn func(taskID string) bool) { w.jobActive = fn }

// RegisterTaskRoute records the originating channel/chat/thread and optional initial progress
// message ID for taskID so subsequent progress updates patch in place and route accurately.
func (w *Watcher) RegisterTaskRoute(taskID, channelID, chatID, threadID, progressMsgID string) {
	_ = w.registerTaskRoute(taskID, channelID, chatID, threadID, progressMsgID, false)
}

func (w *Watcher) registerTaskRoute(taskID, channelID, chatID, threadID, progressMsgID string, reserved bool) error {
	if taskID == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.TaskRoutes == nil {
		w.state.TaskRoutes = make(map[string]TaskRoute)
	}
	old := w.state.TaskRoutes[taskID]
	oldCopy := old
	if old.ProgressMessages != nil {
		oldCopy.ProgressMessages = maps.Clone(old.ProgressMessages)
	}
	if reserved {
		if channelID == "" || chatID == "" {
			return errors.New("conflicting discussion task route")
		}
		if (old.ChannelID != "" && old.ChannelID != channelID) ||
			(old.ChatID != "" && old.ChatID != chatID) ||
			(old.ChatID == "" && len(old.ProgressMessages) > 0) {
			return errors.New("conflicting discussion task route")
		}
	}
	changed := false
	_, hadCursor := w.state.TaskCursors[taskID]
	if reserved && !hadCursor {
		w.state.TaskCursors[taskID] = TaskCursor{UpdatedAt: w.now().Format(time.RFC3339)}
		changed = true
	}
	cur := old
	if cur.ProgressMessages == nil {
		cur.ProgressMessages = make(map[string]string)
	}
	if channelID != "" && cur.ChannelID != channelID {
		cur.ChannelID = channelID
		changed = true
	}
	if chatID != "" && cur.ChatID != chatID {
		cur.ChatID = chatID
		changed = true
	}
	if threadID != "" && cur.ThreadID != threadID {
		cur.ThreadID = threadID
		changed = true
	}
	if progressMsgID != "" && channelID != "" && cur.ProgressMessages[channelID] != progressMsgID {
		cur.ProgressMessages[channelID] = progressMsgID
		changed = true
	}
	if changed {
		w.state.TaskRoutes[taskID] = cur
		if err := w.persist(); err != nil {
			w.state.TaskRoutes[taskID] = oldCopy
			if !hadCursor {
				delete(w.state.TaskCursors, taskID)
			}
			return err
		}
	}
	return nil
}

func (w *Watcher) taskRoute(taskID string) TaskRoute {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.state.TaskRoutes[taskID]
	if r.ProgressMessages != nil {
		r.ProgressMessages = maps.Clone(r.ProgressMessages)
	}
	return r
}

func (w *Watcher) progressMessageIDs(taskID string) map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.state.TaskRoutes[taskID]
	if len(r.ProgressMessages) == 0 {
		return nil
	}
	return maps.Clone(r.ProgressMessages)
}

func (w *Watcher) mergeProgressMessageIDs(taskID string, updates map[string]string) {
	if taskID == "" || len(updates) == 0 {
		return
	}
	w.mu.Lock()
	if w.state.TaskRoutes == nil {
		w.state.TaskRoutes = make(map[string]TaskRoute)
	}
	r := w.state.TaskRoutes[taskID]
	if r.ProgressMessages == nil {
		r.ProgressMessages = make(map[string]string)
	}
	changed := false
	for chID, msgID := range updates {
		if chID != "" && msgID != "" && r.ProgressMessages[chID] != msgID {
			r.ProgressMessages[chID] = msgID
			changed = true
		}
	}
	if changed {
		w.state.TaskRoutes[taskID] = r
		_ = w.persist()
	}
	w.mu.Unlock()
}

// SaveActionToken atomically persists an opaque callback action token into ServeState.
func (w *Watcher) SaveActionToken(token string, rec ActionTokenRecord) error {
	if token == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.ActionTokens == nil {
		w.state.ActionTokens = make(map[string]ActionTokenRecord)
	}
	w.state.pruneProcessedEvents(w.now())
	w.state.ActionTokens[token] = rec
	if err := w.persist(); err != nil {
		delete(w.state.ActionTokens, token)
		return err
	}
	return nil
}

// LookupActionToken returns a stored action token record if present and unexpired.
func (w *Watcher) LookupActionToken(token string) (ActionTokenRecord, bool) {
	if token == "" {
		return ActionTokenRecord{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	rec, ok := w.state.ActionTokens[token]
	if !ok {
		return ActionTokenRecord{}, false
	}
	if rec.ExpiresAt > 0 && rec.ExpiresAt <= w.now().Unix() {
		return ActionTokenRecord{}, false
	}
	return rec, true
}

// DeleteActionToken removes a consumed action token.
func (w *Watcher) DeleteActionToken(token string) error {
	if token == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.state.ActionTokens[token]; !ok {
		return nil
	}
	delete(w.state.ActionTokens, token)
	return w.persist()
}

func (w *Watcher) Hub() *TaskEventHub { return w.hub }

func (w *Watcher) LoadCursor() error {
	st, err := LoadServeState(w.statePath)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.state = st
	w.mu.Unlock()
	return nil
}

func (w *Watcher) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	w.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

func (w *Watcher) tick(ctx context.Context) {
	tasks, err := ListTasks(w.runsRoot)
	if err != nil {
		return
	}
	changed := false
	for _, t := range tasks {
		if t.Corrupt {
			continue
		}
		if w.advanceTask(ctx, t.TaskID) {
			changed = true
		} else if t.TaskStatus == state.TaskRunning {
			w.maybeEmitPulse(ctx, t.TaskID)
		}
	}
	w.baselineSeeded = true
	if changed {
		w.mu.Lock()
		w.state.pruneProcessedEvents(w.now())
		err := w.persist()
		w.mu.Unlock()
		_ = err
	}
}

// maybeEmitPulse throttles live activity updates (every 20s) to the existing main progress card
// for tasks actively executing under this serve process.
func (w *Watcher) maybeEmitPulse(ctx context.Context, taskID string) {
	if w.router == nil || w.jobActive == nil || !w.jobActive(taskID) {
		return
	}
	existing := w.progressMessageIDs(taskID)
	if len(existing) == 0 {
		return
	}
	now := w.now()
	w.mu.Lock()
	prev := w.lastPulse[taskID]
	w.mu.Unlock()
	if !prev.sentAt.IsZero() && now.Sub(prev.sentAt) < pulseMinInterval {
		return
	}
	taskDir := filepath.Join(w.runsRoot, taskID)
	if !w.discussionRouteAllowed(taskDir) {
		return
	}
	st, err := state.Load(taskDir)
	if err != nil || st.TaskStatus != state.TaskRunning {
		return
	}
	pulse := ReadActivityPulse(taskDir, st, now)
	if pulse == nil {
		return
	}
	route := w.taskRoute(taskID)
	n := Notification{
		TaskID:             st.TaskID,
		TransitionSeq:      st.TransitionSeq,
		Stage:              pulse.Stage,
		Event:              "stage_pulse",
		DeliveryMode:       DeliveryModeProgress,
		TargetChannelID:    route.ChannelID,
		TargetChatID:       route.ChatID,
		TargetThreadID:     route.ThreadID,
		TaskStatus:         st.TaskStatus,
		QualityStatus:      st.QualityStatus,
		ActivityPulse:      pulse,
		ConsoleURL:         w.consoleURL(st.TaskID, "stream", route.ChannelID),
		ConsoleDiffURL:     w.consoleURL(st.TaskID, "diff", route.ChannelID),
		ConsoleEvidenceURL: w.consoleURL(st.TaskID, "evidence", route.ChannelID),
	}
	PopulateNotificationFromState(taskDir, st, &n, w.jobActive)
	n.RepoAlias = w.repoAliasForPath(st.OrigRepo)
	n.VerificationConclusion = VerificationConclusionForState(st)

	attemptCtx, cancel := context.WithTimeout(ctx, notificationTimeout)
	updated := w.router.DispatchProgress(attemptCtx, n, existing)
	cancel()
	if len(updated) > 0 {
		w.mergeProgressMessageIDs(taskID, updated)
	}
	w.mu.Lock()
	w.lastPulse[taskID] = pulseRecord{
		sentAt:   now,
		stage:    pulse.Stage,
		activity: pulse.Activity,
		tools:    pulse.ToolCalls,
	}
	w.mu.Unlock()
}

func (w *Watcher) persist() error {
	if w.statePath == "" {
		return nil
	}
	return SaveServeState(w.statePath, w.state)
}

func (w *Watcher) advanceTask(ctx context.Context, taskID string) bool {
	taskDir := filepath.Join(w.runsRoot, taskID)

	w.mu.Lock()
	cursor, seen := w.state.TaskCursors[taskID]
	w.mu.Unlock()

	if !seen {
		if !w.baselineSeeded {
			w.seedBaseline(taskDir, taskID)
			return true
		}
		w.mu.Lock()
		w.state.TaskCursors[taskID] = TaskCursor{UpdatedAt: w.now().Format(time.RFC3339)}
		w.mu.Unlock()
		cursor = TaskCursor{}
	}

	events, err := state.ReadEventsSince(taskDir, cursor.LastTransitionSeq)
	if err != nil || len(events) == 0 {
		return false
	}

	w.mu.Lock()
	pending := w.pendingDelivery[taskID] > 0
	w.mu.Unlock()
	if pending {
		for i, ev := range events {
			if isDeliveryEvent(ev.Event) {
				events = events[:i]
				break
			}
		}
		if len(events) == 0 {
			return false
		}
	}
	for _, ev := range events {
		w.hub.publish(taskID, ev)
	}
	w.dispatchNotifications(ctx, taskDir, events, cursor)

	if ctx.Err() != nil {
		return false
	}

	last := events[len(events)-1]
	w.mu.Lock()
	w.state.TaskCursors[taskID] = TaskCursor{
		LastTransitionSeq: last.TransitionSeq,
		LastTaskStatus:    last.TaskStatus,
		LastQualityStatus: last.QualityStatus,
		UpdatedAt:         w.now().Format(time.RFC3339),
	}
	if last.TaskStatus != state.TaskRunning {
		delete(w.lastPulse, taskID)
	}
	w.mu.Unlock()
	return true
}

func (w *Watcher) seedBaseline(taskDir, taskID string) {
	st, err := state.Load(taskDir)
	if err != nil {
		return
	}
	maxSeq := st.TransitionSeq
	if events, eerr := state.ReadEventsSince(taskDir, 0); eerr == nil && len(events) > 0 {
		if last := events[len(events)-1].TransitionSeq; last > maxSeq {
			maxSeq = last
		}
	}
	w.mu.Lock()
	w.state.TaskCursors[taskID] = TaskCursor{
		LastTransitionSeq: maxSeq,
		LastTaskStatus:    st.TaskStatus,
		LastQualityStatus: st.QualityStatus,
		UpdatedAt:         w.now().Format(time.RFC3339),
	}
	w.mu.Unlock()
}

// EventDeduper persists processed inbound IM event_ids (namespaced by channel_id) to prevent replay.
type EventDeduper interface {
	HasProcessedEvent(eventID string) bool
	ClaimEvent(eventID string) (alreadyProcessed bool, err error)
}

func (w *Watcher) HasProcessedEvent(eventID string) bool {
	if eventID == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.state.ProcessedEvents[eventID]
	return ok
}

func (w *Watcher) ClaimEvent(eventID string) (bool, error) {
	if eventID == "" {
		return false, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.state.ProcessedEvents[eventID]; exists {
		return true, nil
	}
	now := w.now()
	w.state.pruneProcessedEvents(now)
	w.state.ProcessedEvents[eventID] = now.Unix()
	if err := w.persist(); err != nil {
		delete(w.state.ProcessedEvents, eventID)
		return false, err
	}
	return false, nil
}

func (w *Watcher) CursorFor(taskID string) (TaskCursor, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ok := w.state.TaskCursors[taskID]
	return c, ok
}
