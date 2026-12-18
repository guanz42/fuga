package serve

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/state"
)

const webPulseInterval = 5 * time.Second

// GlobalEvent is broadcast over GET /api/events/stream to hydrate the Mobile PWA Workbench in real time.
type GlobalEvent struct {
	Kind         string         `json:"kind"` // "task_event" | "task_pulse" | "studio_updated" | "copilot_updated"
	TaskID       string         `json:"task_id,omitempty"`
	DiscussionID string         `json:"discussion_id,omitempty"`
	Event        *state.Event   `json:"event,omitempty"`
	Pulse        *ActivityPulse `json:"pulse,omitempty"`
	TS           string         `json:"ts"`
}

// TaskEventHub fans out live event notifications to per-task and global SSE subscribers.
type TaskEventHub struct {
	mu     sync.Mutex
	subs   map[string]map[chan state.Event]struct{}
	global map[chan GlobalEvent]struct{}
}

func NewTaskEventHub() *TaskEventHub {
	return &TaskEventHub{
		subs:   make(map[string]map[chan state.Event]struct{}),
		global: make(map[chan GlobalEvent]struct{}),
	}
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

func (h *TaskEventHub) SubscribeGlobal() (<-chan GlobalEvent, func()) {
	ch := make(chan GlobalEvent, 64)
	h.mu.Lock()
	h.global[ch] = struct{}{}
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		if _, exists := h.global[ch]; exists {
			delete(h.global, ch)
			close(ch)
		}
		h.mu.Unlock()
	}
}

func (h *TaskEventHub) PublishGlobal(ev GlobalEvent) {
	if ev.TS == "" {
		ev.TS = time.Now().Format(time.RFC3339)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.global {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *TaskEventHub) publish(taskID string, ev state.Event) {
	evCopy := ev
	gev := GlobalEvent{
		Kind:   "task_event",
		TaskID: taskID,
		Event:  &evCopy,
		TS:     ev.TS,
	}
	if gev.TS == "" {
		gev.TS = time.Now().Format(time.RFC3339)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[taskID] {
		select {
		case ch <- ev:
		default:
		}
	}
	for ch := range h.global {
		select {
		case ch <- gev:
		default:
		}
	}
}

// Watcher periodically scans runsRoot, advances per-task logical cursors persisted in ServeState,
// publishes new events and live Web pulses to the SSE hub, and dispatches high-signal doorbell
// alerts to configured IM channels.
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
	lastWebPulse    map[string]time.Time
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
		lastWebPulse: make(map[string]time.Time),
	}
}

func (w *Watcher) SetRouter(r NotificationRouter)           { w.router = r }
func (w *Watcher) SetRemoteConfig(rc config.RemoteConfig)   { w.remote = rc }
func (w *Watcher) SetConsoleBaseURL(u string)               { w.consoleBaseURL = u }
func (w *Watcher) ConsoleBaseURL() string                   { return w.consoleBaseURL }
func (w *Watcher) SetHandoffIssuer(h HandoffIssuer)         { w.handoff = h }
func (w *Watcher) SetJobActive(fn func(taskID string) bool) { w.jobActive = fn }

// RegisterTaskRoute records an optional originating channel/chat/thread for taskID.
func (w *Watcher) RegisterTaskRoute(taskID, channelID, chatID, threadID string) {
	if taskID == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.TaskRoutes == nil {
		w.state.TaskRoutes = make(map[string]TaskRoute)
	}
	cur := w.state.TaskRoutes[taskID]
	changed := false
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
	if changed {
		w.state.TaskRoutes[taskID] = cur
		_ = w.persist()
	}
}

func (w *Watcher) taskRoute(taskID string) TaskRoute {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.TaskRoutes[taskID]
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
			w.maybeEmitWebPulse(t.TaskID)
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

func (w *Watcher) maybeEmitWebPulse(taskID string) {
	if w.hub == nil {
		return
	}
	now := w.now()
	w.mu.Lock()
	prev := w.lastWebPulse[taskID]
	hasSubs := len(w.hub.global) > 0
	w.mu.Unlock()
	if !hasSubs || (!prev.IsZero() && now.Sub(prev) < webPulseInterval) {
		return
	}
	taskDir := filepath.Join(w.runsRoot, taskID)
	st, err := state.Load(taskDir)
	if err != nil || st.TaskStatus != state.TaskRunning {
		return
	}
	pulse := ReadActivityPulse(taskDir, st, now)
	if pulse == nil {
		return
	}
	w.mu.Lock()
	w.lastWebPulse[taskID] = now
	w.mu.Unlock()
	w.hub.PublishGlobal(GlobalEvent{
		Kind:   "task_pulse",
		TaskID: taskID,
		Pulse:  pulse,
		TS:     now.Format(time.RFC3339),
	})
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
		delete(w.lastWebPulse, taskID)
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
