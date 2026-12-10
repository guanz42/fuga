package provider

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

// EventType classifies normalized streaming progress events emitted by providers during Run.
type EventType string

const (
	EventTurnStarted   EventType = "turn_started"
	EventModelResolved EventType = "model_resolved"
	EventTextDelta     EventType = "text_delta"
	EventToolStart     EventType = "tool_start"
	EventToolEnd       EventType = "tool_end"
	EventUsageUpdate   EventType = "usage_update"
	EventResult        EventType = "result"
	EventWarning       EventType = "warning"
	EventError         EventType = "error"
)

// StreamEvent is a normalized, provider-agnostic progress event recorded into <attempt-dir>/stream.jsonl
// and optionally forwarded to CLI stderr or Web SSE viewers.
type StreamEvent struct {
	Timestamp  time.Time `json:"ts"`
	Type       EventType `json:"type"`
	ToolName   string    `json:"tool_name,omitempty"`
	Summary    string    `json:"summary,omitempty"`
	RawModel   string    `json:"raw_model,omitempty"`
	TokensUsed *int64    `json:"tokens_used,omitempty"`
	CostUSD    *float64  `json:"cost_usd,omitempty"`
}

const maxStreamSummaryRunes = 240

func emitEvent(fn func(StreamEvent), ev StreamEvent) {
	if fn == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if ev.Summary != "" {
		ev.Summary = truncateSummary(ev.Summary, maxStreamSummaryRunes)
	}
	fn(ev)
}

func truncateSummary(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// StreamLogWriter appends normalized StreamEvent records as NDJSON to a file (typically stream.jsonl).
type StreamLogWriter struct {
	mu   sync.Mutex
	file *os.File
}

// NewStreamLogWriter creates or truncates path for appending NDJSON StreamEvents.
func NewStreamLogWriter(path string) (*StreamLogWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	return &StreamLogWriter{file: f}, nil
}

// WriteEvent serializes ev as a single JSON line and writes it to the underlying file.
func (w *StreamLogWriter) WriteEvent(ev StreamEvent) error {
	if w == nil || w.file == nil {
		return nil
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	_, err = w.file.Write(raw)
	return err
}

// Close closes the underlying stream log file.
func (w *StreamLogWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

// fileLineTailer tails a file by byte offset and invokes cb for every completed line without
// introducing OS pipes (preserving file-backed grandchild safety) and without bufio.Scanner's
// 64KiB line limit.
type fileLineTailer struct {
	path    string
	cb      func(line []byte)
	stopCh  chan struct{}
	doneCh  chan struct{}
	offset  int64
	pending []byte
}

func startFileLineTailer(path string, cb func(line []byte)) *fileLineTailer {
	if cb == nil {
		return nil
	}
	t := &fileLineTailer{
		path:   path,
		cb:     cb,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	go t.loop()
	return t
}

func (t *fileLineTailer) loop() {
	defer close(t.doneCh)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			t.drain(true)
			return
		case <-ticker.C:
			t.drain(false)
		}
	}
}

func (t *fileLineTailer) Stop() {
	if t == nil {
		return
	}
	close(t.stopCh)
	<-t.doneCh
}

func (t *fileLineTailer) drain(final bool) {
	f, err := os.Open(t.path)
	if err != nil {
		if final && len(t.pending) > 0 {
			line := bytes.TrimRight(t.pending, "\r\n")
			t.pending = nil
			t.cb(line)
		}
		return
	}
	defer f.Close()

	if _, err := f.Seek(t.offset, 0); err != nil {
		return
	}
	buf := make([]byte, 32*1024)
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			t.offset += int64(n)
			t.pending = append(t.pending, buf[:n]...)
			t.flushCompleteLines()
		}
		if readErr != nil {
			break
		}
	}
	if final && len(t.pending) > 0 {
		line := bytes.TrimRight(t.pending, "\r\n")
		t.pending = nil
		if len(line) > 0 {
			t.cb(line)
		}
	}
}

func (t *fileLineTailer) flushCompleteLines() {
	for {
		idx := bytes.IndexByte(t.pending, '\n')
		if idx < 0 {
			return
		}
		line := make([]byte, idx)
		copy(line, t.pending[:idx])
		line = bytes.TrimRight(line, "\r")
		t.pending = t.pending[idx+1:]
		t.cb(line)
	}
}
