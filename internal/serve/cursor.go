package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ServeStateVersion is the schema version persisted in serve-state.json.
const ServeStateVersion = 2

// processedEventTTL bounds how long inbound event dedupe entries and action tokens are retained.
const processedEventTTL = 7 * 24 * time.Hour

const maxActionTokens = 4096

// TaskCursor is the logical cursor for a single task's event stream, keyed by transition_seq.
type TaskCursor struct {
	LastTransitionSeq int64  `json:"last_transition_seq"`
	LastTaskStatus    string `json:"last_task_status"`
	LastQualityStatus string `json:"last_quality_status"`
	UpdatedAt         string `json:"updated_at"`
}

// TaskRoute binds a task to its originating IM channel/chat and tracks per-channel live progress
// card message IDs for in-place patching.
type TaskRoute struct {
	ChannelID        string            `json:"channel_id,omitempty"`
	ChatID           string            `json:"chat_id,omitempty"`
	ThreadID         string            `json:"thread_id,omitempty"`
	ProgressMessages map[string]string `json:"progress_messages,omitempty"`
}

// ActionTokenRecord stores a compact server-side callback payload bound to an opaque short token
// so platforms with strict callback byte limits (e.g. Telegram 64B, WeCom 128B) remain tamper-proof.
type ActionTokenRecord struct {
	ChannelID     string            `json:"channel_id"`
	UserID        string            `json:"user_id,omitempty"`
	ChatID        string            `json:"chat_id,omitempty"`
	TaskID        string            `json:"task_id,omitempty"`
	TransitionSeq int64             `json:"transition_seq,omitempty"`
	Action        string            `json:"action"`
	Params        map[string]string `json:"params,omitempty"`
	ExpiresAt     int64             `json:"expires_at"`
}

// ServeState is the durable serve-side cursor, route, action token, and dedupe state,
// persisted separately from task directories in ~/.fuga/serve-state.json.
type ServeState struct {
	Version         int                          `json:"version"`
	TaskCursors     map[string]TaskCursor        `json:"task_cursors"`
	ProcessedEvents map[string]int64             `json:"processed_events"`
	TaskRoutes      map[string]TaskRoute         `json:"task_routes,omitempty"`
	ActionTokens    map[string]ActionTokenRecord `json:"action_tokens,omitempty"`
}

func newServeState() ServeState {
	return ServeState{
		Version:         ServeStateVersion,
		TaskCursors:     make(map[string]TaskCursor),
		ProcessedEvents: make(map[string]int64),
		TaskRoutes:      make(map[string]TaskRoute),
		ActionTokens:    make(map[string]ActionTokenRecord),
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
	if st.Version != 0 && st.Version != ServeStateVersion {
		return ServeState{}, fmt.Errorf("unsupported serve-state version %d (expected %d)", st.Version, ServeStateVersion)
	}
	st.Version = ServeStateVersion
	if st.TaskCursors == nil {
		st.TaskCursors = make(map[string]TaskCursor)
	}
	if st.ProcessedEvents == nil {
		st.ProcessedEvents = make(map[string]int64)
	}
	if st.TaskRoutes == nil {
		st.TaskRoutes = make(map[string]TaskRoute)
	}
	if st.ActionTokens == nil {
		st.ActionTokens = make(map[string]ActionTokenRecord)
	}
	return st, nil
}

// SaveServeState atomically writes serve-state.json via .tmp -> Sync -> Close -> Rename with mode 0600.
func SaveServeState(path string, st ServeState) error {
	st.Version = ServeStateVersion
	if st.TaskCursors == nil {
		st.TaskCursors = make(map[string]TaskCursor)
	}
	if st.ProcessedEvents == nil {
		st.ProcessedEvents = make(map[string]int64)
	}
	if st.TaskRoutes == nil {
		st.TaskRoutes = make(map[string]TaskRoute)
	}
	if st.ActionTokens == nil {
		st.ActionTokens = make(map[string]ActionTokenRecord)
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

func (s *ServeState) pruneProcessedEvents(now time.Time) {
	cutoff := now.Add(-processedEventTTL).Unix()
	for id, ts := range s.ProcessedEvents {
		if ts < cutoff {
			delete(s.ProcessedEvents, id)
		}
	}
	nowUnix := now.Unix()
	for tok, rec := range s.ActionTokens {
		if rec.ExpiresAt > 0 && rec.ExpiresAt <= nowUnix {
			delete(s.ActionTokens, tok)
		}
	}
	if len(s.ActionTokens) > maxActionTokens {
		type pair struct {
			tok string
			exp int64
		}
		all := make([]pair, 0, len(s.ActionTokens))
		for tok, rec := range s.ActionTokens {
			all = append(all, pair{tok: tok, exp: rec.ExpiresAt})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].exp < all[j].exp })
		for _, p := range all[:len(all)-maxActionTokens] {
			delete(s.ActionTokens, p.tok)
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
