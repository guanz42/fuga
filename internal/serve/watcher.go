package serve

import (
	"context"
	"errors"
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

// NewTaskEventHub creates an empty hub.
func NewTaskEventHub() *TaskEventHub {
	return &TaskEventHub{subs: make(map[string]map[chan state.Event]struct{})}
}

// Subscribe registers a buffered channel for taskID and returns an unsubscribe func.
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

// publish delivers ev to all subscribers of taskID without blocking; slow subscribers drop events
// (they will catch up via a fresh ReadEventsSince on reconnect).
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

// Watcher periodically scans runsRoot, advances per-task logical cursors persisted in ServeState,
// and (1) publishes new events to the SSE hub and (2) forwards notifiable transitions to a Notifier.
// The first time a task is observed it seeds its cursor baseline without replaying history.
type Watcher struct {
	runsRoot     string
	statePath    string
	pollInterval time.Duration
	now          func() time.Time

	hub       *TaskEventHub
	notifier  Notifier
	feishu    config.FeishuConfig
	jobActive jobActive

	// consoleBaseURL optionally prefixes task deep links in notifications (e.g. a Tailscale URL).
	consoleBaseURL string

	// baselineSeeded is false until the first full scan completes. Only that first scan seeds
	// cursor baselines for pre-existing tasks; tasks that appear afterward are consumed from
	// seq 0 so their very first events (e.g. quick admission_rejected) are still delivered.
	baselineSeeded bool

	mu              sync.Mutex
	state           ServeState
	pendingDelivery map[string]int
}

// NewWatcher constructs a Watcher. A nil hub is replaced with a fresh one. A nil notifier disables
// outbound notifications.
func NewWatcher(runsRoot, statePath string, pollInterval time.Duration, hub *TaskEventHub, notifier Notifier) *Watcher {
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
		notifier:     notifier,
		state:        newServeState(),
	}
}

// SetNotifier installs (or replaces) the outbound notifier.
func (w *Watcher) SetNotifier(n Notifier) { w.notifier = n }

// SetConsoleBaseURL sets the optional prefix used for task deep links in notifications.
func (w *Watcher) SetConsoleBaseURL(u string) { w.consoleBaseURL = u }

// SetJobActive configures the predicate used to determine if a task is actively managed by serve.
func (w *Watcher) SetJobActive(fn func(taskID string) bool) { w.jobActive = fn }

// RegisterTaskChat records the originating chat_id and optional initial progress card message_id
// for taskID so subsequent progress updates patch the card in place and route to the right chat.
func (w *Watcher) RegisterTaskChat(taskID, chatID, progressMsgID string) {
	_ = w.registerTaskChat(taskID, chatID, progressMsgID, false)
}

func (w *Watcher) registerTaskChat(taskID, chatID, progressMsgID string, reserved bool) error {
	if taskID == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.TaskNotifyChats == nil {
		w.state.TaskNotifyChats = make(map[string]string)
	}
	if w.state.TaskProgressCards == nil {
		w.state.TaskProgressCards = make(map[string]string)
	}
	oldChat := w.state.TaskNotifyChats[taskID]
	oldCard := w.state.TaskProgressCards[taskID]
	if reserved && (chatID == "" || oldChat != "" && oldChat != chatID || oldChat == "" && oldCard != "") {
		return errors.New("conflicting discussion task route")
	}
	changed := false
	_, hadCursor := w.state.TaskCursors[taskID]
	if reserved && !hadCursor {
		w.state.TaskCursors[taskID] = TaskCursor{UpdatedAt: w.now().Format(time.RFC3339)}
		changed = true
	}
	if chatID != "" && w.state.TaskNotifyChats[taskID] != chatID {
		w.state.TaskNotifyChats[taskID] = chatID
		changed = true
	}
	if progressMsgID != "" && w.state.TaskProgressCards[taskID] != progressMsgID {
		w.state.TaskProgressCards[taskID] = progressMsgID
		changed = true
	}
	if changed {
		if err := w.persist(); err != nil {
			w.state.TaskNotifyChats[taskID] = oldChat
			w.state.TaskProgressCards[taskID] = oldCard
			if !hadCursor {
				delete(w.state.TaskCursors, taskID)
			}
			return err
		}
	}
	return nil
}

func (w *Watcher) taskChatID(taskID string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.TaskNotifyChats[taskID]
}

func (w *Watcher) progressCardID(taskID string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state.TaskProgressCards[taskID]
}

func (w *Watcher) setProgressCardID(taskID, messageID string) {
	if taskID == "" || messageID == "" {
		return
	}
	w.mu.Lock()
	if w.state.TaskProgressCards == nil {
		w.state.TaskProgressCards = make(map[string]string)
	}
	w.state.TaskProgressCards[taskID] = messageID
	_ = w.persist()
	w.mu.Unlock()
}

// Hub returns the event hub so the HTTP layer can register SSE subscribers.
func (w *Watcher) Hub() *TaskEventHub { return w.hub }

// LoadCursor loads the persisted ServeState (missing file yields an empty state).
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

// Run polls until ctx is cancelled. Each tick scans tasks and advances cursors.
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

// tick performs one scan/advance pass over all tasks.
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

// persist saves the current ServeState. An empty state path is a no-op (state not persisted) rather
// than repeatedly writing a stray .tmp in the working directory.
func (w *Watcher) persist() error {
	if w.statePath == "" {
		return nil
	}
	return SaveServeState(w.statePath, w.state)
}

// advanceTask reads events after the persisted cursor for taskID, publishes new ones, updates the
// cursor, and reports whether the persisted state changed.
func (w *Watcher) advanceTask(ctx context.Context, taskID string) bool {
	taskDir := filepath.Join(w.runsRoot, taskID)

	w.mu.Lock()
	cursor, seen := w.state.TaskCursors[taskID]
	w.mu.Unlock()

	if !seen {
		if !w.baselineSeeded {
			// Only the first launch scan seeds baselines for pre-existing tasks (no history replay).
			w.seedBaseline(taskDir, taskID)
			return true
		}
		// Task appeared after startup: start from seq 0 so its first events are delivered normally.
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
	// Notify before advancing the cursor (bounded retries; never blocks the engine). A send failure
	// must not prevent cursor advancement, so this is fire-and-forget within the retry budget.
	w.dispatchNotifications(ctx, taskDir, events, cursor)

	if ctx.Err() != nil {
		// Local shutdown/cancel raced the batch: do NOT advance the cursor, so the unprocessed events
		// are re-delivered on the next run instead of being silently skipped (§6.2 / R-AC-05).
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
	w.mu.Unlock()
	return true
}

// seedBaseline records the current maximum transition_seq/task/quality status as the starting cursor
// so pre-existing history is not re-notified on first startup (Q-008 baseline seeding).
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

// EventDeduper persists processed inbound Feishu event_ids to prevent replay execution.
type EventDeduper interface {
	HasProcessedEvent(eventID string) bool
	ClaimEvent(eventID string) (alreadyProcessed bool, err error)
}

// HasProcessedEvent reports whether eventID has already been recorded in ServeState.
func (w *Watcher) HasProcessedEvent(eventID string) bool {
	if eventID == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.state.ProcessedEvents[eventID]
	return ok
}

// ClaimEvent atomically checks and records eventID in ServeState and persists serve-state.json.
// It returns (true, nil) if eventID was already processed, or (false, nil) when newly claimed.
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

// CursorFor returns a copy of the current cursor for taskID.
func (w *Watcher) CursorFor(taskID string) (TaskCursor, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ok := w.state.TaskCursors[taskID]
	return c, ok
}
