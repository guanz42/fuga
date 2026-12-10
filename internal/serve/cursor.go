package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ServeStateVersion is the schema version persisted in serve-state.json.
const ServeStateVersion = 1

// processedEventTTL bounds how long Feishu event_id dedupe entries are retained.
const processedEventTTL = 7 * 24 * time.Hour

// TaskCursor is the logical cursor for a single task's event stream, keyed by transition_seq.
type TaskCursor struct {
	LastTransitionSeq int64  `json:"last_transition_seq"`
	LastTaskStatus    string `json:"last_task_status"`
	LastQualityStatus string `json:"last_quality_status"`
	UpdatedAt         string `json:"updated_at"`
}

// ServeState is the durable serve-side cursor and dedupe state, persisted separately from
// task directories in ~/.fuga/serve-state.json (Q-008).
type ServeState struct {
	Version           int                   `json:"version"`
	TaskCursors       map[string]TaskCursor `json:"task_cursors"`
	ProcessedEvents   map[string]int64      `json:"processed_events"`
	TaskNotifyChats   map[string]string     `json:"task_notify_chats,omitempty"`
	TaskProgressCards map[string]string     `json:"task_progress_cards,omitempty"`
}

// newServeState returns an initialized empty ServeState.
func newServeState() ServeState {
	return ServeState{
		Version:           ServeStateVersion,
		TaskCursors:       make(map[string]TaskCursor),
		ProcessedEvents:   make(map[string]int64),
		TaskNotifyChats:   make(map[string]string),
		TaskProgressCards: make(map[string]string),
	}
}

// LoadServeState reads serve-state.json. A missing file yields an initialized empty state.
func LoadServeState(path string) (ServeState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return newServeState(), nil
		}
		return ServeState{}, fmt.Errorf("read serve-state %s: %w", path, err)
	}
	var st ServeState
	if len(data) > 0 {
		if err := json.Unmarshal(data, &st); err != nil {
			return ServeState{}, fmt.Errorf("parse serve-state %s: %w", path, err)
		}
	}
	if st.Version == 0 {
		st.Version = ServeStateVersion
	}
	if st.TaskCursors == nil {
		st.TaskCursors = make(map[string]TaskCursor)
	}
	if st.ProcessedEvents == nil {
		st.ProcessedEvents = make(map[string]int64)
	}
	if st.TaskNotifyChats == nil {
		st.TaskNotifyChats = make(map[string]string)
	}
	if st.TaskProgressCards == nil {
		st.TaskProgressCards = make(map[string]string)
	}
	return st, nil
}

// SaveServeState atomically writes serve-state.json via .tmp -> Sync -> Close -> Rename with mode 0600.
func SaveServeState(path string, st ServeState) error {
	if st.Version == 0 {
		st.Version = ServeStateVersion
	}
	if st.TaskCursors == nil {
		st.TaskCursors = make(map[string]TaskCursor)
	}
	if st.ProcessedEvents == nil {
		st.ProcessedEvents = make(map[string]int64)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal serve-state: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create serve-state dir %s: %w", dir, err)
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp serve-state: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write temp serve-state: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync temp serve-state: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close temp serve-state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp serve-state: %w", err)
	}
	return nil
}

// pruneProcessedEvents drops dedupe entries older than processedEventTTL (by stored unix ts).
func (s *ServeState) pruneProcessedEvents(now time.Time) {
	if len(s.ProcessedEvents) == 0 {
		return
	}
	cutoff := now.Add(-processedEventTTL).Unix()
	for id, ts := range s.ProcessedEvents {
		if ts < cutoff {
			delete(s.ProcessedEvents, id)
		}
	}
}

// DefaultServeStatePath returns ~/.fuga/serve-state.json.
func DefaultServeStatePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".fuga", "serve-state.json"), nil
}
