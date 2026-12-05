package serve

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fuga/internal/state"
)

// Server is the read-only Fuga remote control console plus its JSON/SSE API. Write actions
// (ignore/export/resume) and Feishu integration are layered on in later milestones; this file
// focuses on T4.3's task enumeration, detail views, and event streaming.
type Server struct {
	RunsRoot string

	tmpl    *consoleTemplates
	watcher *Watcher
	hub     *TaskEventHub

	// jobActive reports whether an in-process resume is running for a task (wired in M-C).
	jobActive func(taskID string) bool

	// authorize guards non-loopback access (wired in M-C auth middleware). A nil authorize
	// allows all requests (loopback/default console usage).
	authorize func(r *http.Request) bool
}

// Options configures a Server.
type Options struct {
	RunsRoot       string
	ServeStatePath string
	PollInterval   time.Duration
	Notifier       EventNotifier
}

// New constructs a Server and its watcher.
func New(opts Options) (*Server, error) {
	tmpl, err := newConsoleTemplates()
	if err != nil {
		return nil, err
	}
	statePath := opts.ServeStatePath
	if statePath == "" {
		statePath, err = DefaultServeStatePath()
		if err != nil {
			return nil, err
		}
	}
	hub := NewTaskEventHub()
	watcher := NewWatcher(opts.RunsRoot, statePath, opts.PollInterval, hub, opts.Notifier)
	if err := watcher.LoadCursor(); err != nil {
		return nil, err
	}
	return &Server{
		RunsRoot: opts.RunsRoot,
		tmpl:     tmpl,
		watcher:  watcher,
		hub:      hub,
	}, nil
}

// SetJobActive wires the in-process resume liveness predicate.
func (s *Server) SetJobActive(fn func(taskID string) bool) { s.jobActive = fn }

// SetAuthorize wires the request authorization gate (non-loopback token/Host/CSRF checks).
func (s *Server) SetAuthorize(fn func(r *http.Request) bool) { s.authorize = fn }

// Watcher returns the underlying watcher (for tests and lifecycle management).
func (s *Server) Watcher() *Watcher { return s.watcher }

// Handler returns the root HTTP handler with all routes registered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/tasks/", s.handleTaskPage)
	mux.HandleFunc("/api/tasks", s.handleAPITasks)
	mux.HandleFunc("/api/tasks/", s.handleAPITaskSubtree)
	mux.Handle("/static/", staticHandler())
	return s.withAuth(mux)
}

// withAuth applies the authorize gate to every request when one is configured.
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.authorize != nil && !s.authorize(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tasks, err := ListTasks(s.RunsRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.tmpl.renderIndex(w, tasks)
}

func (s *Server) handleTaskPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	taskID := trimTaskID(strings.TrimPrefix(r.URL.Path, "/tasks/"))
	if taskID == "" || strings.Contains(taskID, "/") {
		http.NotFound(w, r)
		return
	}
	detail, err := LoadTaskDetail(s.RunsRoot, taskID, s.jobActive)
	if err != nil {
		if isNotFound(err) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.tmpl.renderDetail(w, detail)
}

func (s *Server) handleAPITasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	tasks, err := ListTasks(s.RunsRoot)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, tasks)
}

// handleAPITaskSubtree routes /api/tasks/{id}, /api/tasks/{id}/events, and (in M-C)
// /api/tasks/{id}/{action}.
func (s *Server) handleAPITaskSubtree(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	parts := strings.SplitN(rest, "/", 2)
	taskID := trimTaskID(parts[0])
	if taskID == "" {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 1 || parts[1] == "" {
		s.handleAPITaskDetail(w, r, taskID)
		return
	}

	switch parts[1] {
	case "events":
		s.handleEvents(w, r, taskID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleAPITaskDetail(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	detail, err := LoadTaskDetail(s.RunsRoot, taskID, s.jobActive)
	if err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "task not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// handleEvents supports both JSON (?after_seq=N) and SSE (Accept: text/event-stream or ?stream=1).
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !safeTaskIDRe.MatchString(taskID) {
		writeJSONError(w, http.StatusNotFound, "task not found")
		return
	}
	taskDir, err := resolveTaskDir(s.RunsRoot, taskID)
	if err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "task not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	afterSeq := s.resolveAfterSeq(r)

	if wantsSSE(r) {
		s.streamSSE(w, r, taskID, taskDir, afterSeq)
		return
	}

	events, err := state.ReadEventsSince(taskDir, afterSeq)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []state.Event{}
	}
	writeJSON(w, http.StatusOK, events)
}

// resolveAfterSeq determines the starting cursor: explicit ?after_seq wins, else Last-Event-ID.
func (s *Server) resolveAfterSeq(r *http.Request) int64 {
	if q := r.URL.Query().Get("after_seq"); q != "" {
		if v, err := strconv.ParseInt(q, 10, 64); err == nil && v >= 0 {
			return v
		}
	}
	if lei := r.Header.Get("Last-Event-ID"); lei != "" {
		if v, err := strconv.ParseInt(strings.TrimSpace(lei), 10, 64); err == nil && v >= 0 {
			return v
		}
	}
	return 0
}

func wantsSSE(r *http.Request) bool {
	if r.URL.Query().Get("stream") == "1" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

// streamSSE streams events as text/event-stream: replays history after afterSeq, then tails the hub.
func (s *Server) streamSSE(w http.ResponseWriter, r *http.Request, taskID, taskDir string, afterSeq int64) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	sub, unsubscribe := s.hub.Subscribe(taskID)
	defer unsubscribe()

	last := afterSeq
	writeEvent := func(ev state.Event) {
		data, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = w.Write([]byte("id: " + eventID(ev) + "\n"))
		_, _ = w.Write([]byte("event: " + sseEventName(ev) + "\n"))
		_, _ = w.Write([]byte("data: " + string(data) + "\n\n"))
		flusher.Flush()
		last = ev.TransitionSeq
	}

	// Replay history after afterSeq.
	if past, err := state.ReadEventsSince(taskDir, afterSeq); err == nil {
		for _, ev := range past {
			writeEvent(ev)
		}
	}

	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-sub:
			if !ok {
				return
			}
			if ev.TransitionSeq <= last {
				continue
			}
			writeEvent(ev)
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		}
	}
}

// sseEventName derives the SSE "event:" field from an event's Event name, defaulting to "message".
func sseEventName(ev state.Event) string {
	if ev.Event == "" {
		return "message"
	}
	return ev.Event
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// itoa converts an int64 to its base-10 string form.
func itoa(v int64) string { return strconv.FormatInt(v, 10) }
