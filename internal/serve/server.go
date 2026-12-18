package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fuga/internal/engine"
	"fuga/internal/state"
)

// Server is the Fuga remote control console plus its JSON/SSE/write API.
type Server struct {
	RunsRoot string

	tmpl       *consoleTemplates
	watcher    *Watcher
	hub        *TaskEventHub
	actions    *ActionService
	discussion *DiscussionService
	auth       *AuthPolicy
	handoff    *HandoffManager
	pairing    *PairingManager

	// jobActive reports whether an in-process resume is running for a task.
	jobActive func(taskID string) bool

	// authorize guards custom/test request authorization when auth policy is not installed.
	authorize func(r *http.Request) bool
}

// Options configures a Server.
type Options struct {
	RunsRoot       string
	ServeStatePath string
	PollInterval   time.Duration
	Router         NotificationRouter
	Auth           *AuthPolicy
	Actions        *ActionService
	Handoff        *HandoffManager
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
	watcher := NewWatcher(opts.RunsRoot, statePath, opts.PollInterval, hub, opts.Router)
	if err := watcher.LoadCursor(); err != nil {
		return nil, err
	}
	handoff := opts.Handoff
	if handoff == nil {
		secret := ""
		if opts.Auth != nil {
			secret = opts.Auth.Token
		}
		enabled := true
		if opts.Actions != nil {
			enabled = opts.Actions.baseCfg.Remote.HandoffTicketsEnabled()
		}
		handoff = NewHandoffManager(secret, enabled)
	}
	watcher.SetHandoffIssuer(handoff)
	srv := &Server{
		RunsRoot: opts.RunsRoot,
		tmpl:     tmpl,
		watcher:  watcher,
		hub:      hub,
		actions:  opts.Actions,
		auth:     opts.Auth,
		handoff:  handoff,
		pairing:  NewPairingManager(),
	}
	if opts.Actions != nil {
		srv.jobActive = opts.Actions.Jobs().IsActive
		watcher.SetJobActive(opts.Actions.Jobs().IsActive)
		watcher.SetRemoteConfig(opts.Actions.baseCfg.Remote)
		if baseURL := strings.TrimSpace(opts.Actions.baseCfg.Remote.ConsoleBaseURL); baseURL != "" {
			watcher.SetConsoleBaseURL(baseURL)
		}
	}
	return srv, nil
}

// Handoff returns the server's IM -> Mobile Web handoff ticket manager.
func (s *Server) Handoff() *HandoffManager { return s.handoff }

// Pairing returns the server's 6-digit PIN pairing manager for mobile / standalone PWA installation.
func (s *Server) Pairing() *PairingManager { return s.pairing }

// SetDiscussion enables read-only lifecycle views before the server starts.
func (s *Server) SetDiscussion(d *DiscussionService) { s.discussion = d }

// SetJobActive wires the in-process resume liveness predicate.
func (s *Server) SetJobActive(fn func(taskID string) bool) {
	s.jobActive = fn
	if s.watcher != nil {
		s.watcher.SetJobActive(fn)
	}
}

// SetAuthorize wires a custom request authorization predicate.
func (s *Server) SetAuthorize(fn func(r *http.Request) bool) { s.authorize = fn }

// SetAuthPolicy installs the loopback/non-loopback authentication and write CSRF middleware.
func (s *Server) SetAuthPolicy(p *AuthPolicy) { s.auth = p }

// SetActions wires the controlled write action service (ignore/export/async resume).
func (s *Server) SetActions(a *ActionService) {
	s.actions = a
	if a != nil && s.jobActive == nil {
		s.jobActive = a.Jobs().IsActive
	}
}

// Actions returns the configured ActionService (may be nil in read-only mode).
func (s *Server) Actions() *ActionService { return s.actions }

// Watcher returns the underlying watcher (for tests and lifecycle management).
func (s *Server) Watcher() *Watcher { return s.watcher }

// Handler returns the root HTTP handler with all routes registered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/new", s.handleNewTaskPage)
	mux.HandleFunc("/manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("/login", s.handleLogin)
	mux.HandleFunc("/logout", s.handleLogout)
	mux.HandleFunc("/auth/handoff", s.handleAuthHandoff)
	mux.HandleFunc("/tasks/", s.handleTaskPage)
	mux.HandleFunc("/api/bootstrap", s.handleAPIBootstrap)
	mux.HandleFunc("/api/auth/pair-pin", s.handleAPIPairPIN)
	mux.HandleFunc("/api/events/stream", s.handleAPIGlobalStream)
	mux.HandleFunc("/api/discussions", s.handleAPIDiscussions)
	mux.HandleFunc("/api/discussions/", s.handleAPIDiscussionSubtree)
	mux.HandleFunc("/api/tasks", s.handleAPITasks)
	mux.HandleFunc("/api/tasks/", s.handleAPITaskSubtree)
	mux.Handle("/static/", staticHandler())
	var h http.Handler = mux
	if s.auth != nil {
		h = s.auth.Wrap(h)
	}
	return s.withAuth(h)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil || s.auth.Loopback {
		http.Redirect(w, r, safeNextPath(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	switch r.Method {
	case http.MethodGet:
		nextPath := safeNextPath(r.URL.Query().Get("next"))
		if ok, _ := s.auth.checkToken(r); ok {
			http.Redirect(w, r, nextPath, http.StatusSeeOther)
			return
		}
		s.auth.setCSRFCookie(w, r)
		s.tmpl.renderLogin(w, http.StatusOK, nextPath, s.auth.CSRFToken, "")
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			s.tmpl.renderLogin(w, http.StatusBadRequest, "/", s.auth.CSRFToken, "提交的表单无效。")
			return
		}
		nextPath := safeNextPath(r.PostFormValue("next"))
		cand := strings.TrimSpace(r.PostFormValue("token"))
		authed := subtleEqual(cand, s.auth.Token) || (s.pairing != nil && s.pairing.Consume(cand))
		if !authed {
			s.auth.setCSRFCookie(w, r)
			s.tmpl.renderLogin(w, http.StatusUnauthorized, nextPath, s.auth.CSRFToken, "令牌无效（或 6 位配对码已失效/过期）。")
			return
		}
		s.auth.setSessionCookie(w, r)
		s.auth.setCSRFCookie(w, r)
		http.Redirect(w, r, nextPath, http.StatusSeeOther)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auth != nil && !s.auth.Loopback {
		s.auth.clearSessionCookie(w, r)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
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
		http.Error(w, "页面或任务不存在", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "请求方式不受支持", http.StatusMethodNotAllowed)
		return
	}
	tasks, err := s.listTasks()
	if err != nil {
		http.Error(w, "任务列表无法读取", http.StatusInternalServerError)
		return
	}
	if s.auth != nil && !s.auth.Loopback {
		s.auth.setSessionCookie(w, r)
	}
	s.auth.setCSRFCookie(w, r)
	csrf, showLogout := s.pageAuthView()
	s.tmpl.renderIndex(w, tasks, csrf, showLogout)
}

func (s *Server) handleNewTaskPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "请求方式不受支持", http.StatusMethodNotAllowed)
		return
	}
	if s.auth != nil && !s.auth.Loopback {
		s.auth.setSessionCookie(w, r)
	}
	s.auth.setCSRFCookie(w, r)
	csrf, showLogout := s.pageAuthView()
	s.tmpl.renderNew(w, csrf, showLogout)
}

func (s *Server) handleTaskPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "请求方式不受支持", http.StatusMethodNotAllowed)
		return
	}
	taskID := trimTaskID(strings.TrimPrefix(r.URL.Path, "/tasks/"))
	if taskID == "" || strings.Contains(taskID, "/") {
		http.Error(w, "页面或任务不存在", http.StatusNotFound)
		return
	}
	detail, err := s.taskDetail(taskID)
	if err != nil {
		if isNotFound(err) {
			http.Error(w, "页面或任务不存在", http.StatusNotFound)
			return
		}
		http.Error(w, "任务状态无法读取", http.StatusInternalServerError)
		return
	}
	if s.auth != nil && !s.auth.Loopback {
		s.auth.setSessionCookie(w, r)
	}
	s.auth.setCSRFCookie(w, r)
	csrf, showLogout := s.pageAuthView()
	s.tmpl.renderDetail(w, detail, csrf, s.actions != nil, showLogout)
}

func (s *Server) pageAuthView() (csrf string, showLogout bool) {
	if s.auth == nil {
		return "", false
	}
	return s.auth.CSRFToken, !s.auth.Loopback
}

func (s *Server) handleAPITasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tasks, err := s.listTasks()
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, tasks)
	case http.MethodPost:
		s.handleCreateTask(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req CreateTaskRequest
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.RepoAlias = r.PostFormValue("repo_alias")
		req.Title = r.PostFormValue("title")
		req.BaseRef = r.PostFormValue("base_ref")
		req.Template = r.PostFormValue("template")
		req.Goal = r.PostFormValue("goal")
		req.TestCmd = r.PostFormValue("test_cmd")
		ed := strings.ToLower(strings.TrimSpace(r.PostFormValue("enable_design")))
		req.EnableDesign = ed == "true" || ed == "1" || ed == "on" || ed == "yes"
		pd := strings.ToLower(strings.TrimSpace(r.PostFormValue("pause_after_design")))
		req.PauseAfterDesign = pd == "true" || pd == "1" || pd == "on" || pd == "yes"
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	st, err := s.actions.CreateAndStart(req)
	if err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"task_id": st.TaskID,
		"state":   st,
	})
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
	case "diff":
		s.handleAPITaskDiff(w, r, taskID)
	case "design":
		s.handleAPITaskDesign(w, r, taskID)
	case "test-log":
		s.handleAPITaskTestLog(w, r, taskID)
	case "ignore":
		s.handleIgnore(w, r, taskID)
	case "export":
		s.handleExport(w, r, taskID)
	case "resume":
		s.handleResume(w, r, taskID)
	case "cancel":
		s.handleCancel(w, r, taskID)
	case "commit":
		s.handleCommit(w, r, taskID)
	case "decision":
		s.handleDecision(w, r, taskID)
	case "steer":
		s.handleSteer(w, r, taskID)
	case "design-copilot":
		s.handleDesignCopilot(w, r, taskID, "")
	default:
		if strings.HasPrefix(parts[1], "design-copilot/") {
			s.handleDesignCopilot(w, r, taskID, strings.TrimPrefix(parts[1], "design-copilot/"))
			return
		}
		if strings.HasPrefix(parts[1], "attempts/") {
			s.handleAttemptSubtree(w, r, taskID, strings.TrimPrefix(parts[1], "attempts/"))
			return
		}
		http.NotFound(w, r)
	}
}

func (s *Server) handleIgnore(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req struct {
		FindingID string `json:"finding_id"`
		Reason    string `json:"reason"`
		Report    string `json:"report"`
	}
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.FindingID = r.PostFormValue("finding_id")
		req.Reason = r.PostFormValue("reason")
		req.Report = r.PostFormValue("report")
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	st, err := s.actions.Ignore(taskID, req.Report, req.FindingID, req.Reason)
	if err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":        st.TaskID,
		"finding_id":     strings.TrimSpace(req.FindingID),
		"task_status":    st.TaskStatus,
		"quality_status": st.QualityStatus,
		"state":          st,
	})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		v := strings.ToLower(strings.TrimSpace(r.PostFormValue("force")))
		req.Force = v == "true" || v == "1" || v == "on" || v == "yes"
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	res, err := s.actions.Export(taskID, req.Force)
	if err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":        res.State.TaskID,
		"patch_path":     res.PatchPath,
		"delivery_path":  res.DeliveryPath,
		"task_status":    res.State.TaskStatus,
		"quality_status": res.State.QualityStatus,
		"state":          res.State,
	})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req struct {
		From         string `json:"from"`
		RebindModels bool   `json:"rebind_models"`
	}
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.From = r.PostFormValue("from")
		rb := strings.ToLower(strings.TrimSpace(r.PostFormValue("rebind_models")))
		req.RebindModels = rb == "true" || rb == "1" || rb == "on"
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	if err := s.actions.StartResumeWithOptions(taskID, engine.ResumeOptions{
		FromStage:    req.From,
		RebindModels: req.RebindModels,
	}); err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":        "accepted",
		"task_id":       taskID,
		"from":          strings.TrimSpace(req.From),
		"rebind_models": req.RebindModels,
	})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	if err := s.actions.Cancel(taskID); err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":  "cancelling",
		"task_id": taskID,
	})
}

func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req struct {
		Branch    string `json:"branch"`
		Message   string `json:"message"`
		NewBranch bool   `json:"new_branch"`
	}
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.Branch = r.PostFormValue("branch")
		req.Message = r.PostFormValue("message")
		nb := strings.ToLower(strings.TrimSpace(r.PostFormValue("new_branch")))
		req.NewBranch = nb == "true" || nb == "1" || nb == "on" || nb == "yes"
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	res, err := s.actions.CommitLocal(taskID, engine.CommitOptions{
		Branch:    req.Branch,
		Message:   req.Message,
		NewBranch: req.NewBranch,
	})
	if err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":           res.State.TaskID,
		"mode":              res.Mode,
		"branch":            res.Branch,
		"commit_sha":        res.CommitSHA,
		"commit_message":    res.CommitMessage,
		"already_committed": res.AlreadyCommitted,
		"state":             res.State,
	})
}

func (s *Server) handleDecision(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.actions == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "write actions are not enabled")
		return
	}
	var req struct {
		Feedback string `json:"feedback"`
	}
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.Feedback = r.PostFormValue("feedback")
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	if err := s.actions.SubmitDecisionAndResume(taskID, req.Feedback); err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":  "accepted",
		"task_id": taskID,
	})
}

func decodeActionPayload(r *http.Request, dst any, fromForm func(*http.Request)) error {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err != nil {
			return err
		}
		fromForm(r)
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	return json.Unmarshal(body, dst)
}

func (s *Server) handleAPITaskDetail(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	detail, err := s.taskDetail(taskID)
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

func (s *Server) handleAttemptSubtree(w http.ResponseWriter, r *http.Request, taskID, rest string) {
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "stream" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	attemptID := strings.TrimSpace(parts[0])
	if !safeTaskIDRe.MatchString(taskID) || !safeTaskIDRe.MatchString(attemptID) {
		writeJSONError(w, http.StatusNotFound, "attempt not found")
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
	streamPath, err := resolveAttemptStreamPath(taskDir, attemptID)
	if err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "attempt stream not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if wantsSSE(r) {
		s.streamAttemptSSE(w, r, streamPath)
		return
	}
	raw, err := os.ReadFile(streamPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, []json.RawMessage{})
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := parseStreamLines(raw)
	writeJSON(w, http.StatusOK, items)
}

func resolveAttemptStreamPath(taskDir, attemptID string) (string, error) {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || len(name) < 2 || name[0] != 'v' {
			continue
		}
		if _, err := strconv.Atoi(name[1:]); err != nil {
			continue
		}
		vDir := filepath.Join(taskDir, name)
		if info, err := os.Lstat(vDir); err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		attemptDir := filepath.Join(vDir, "attempts", attemptID)
		info, err := os.Lstat(attemptDir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		streamPath := filepath.Join(attemptDir, "stream.jsonl")
		if fi, err := os.Lstat(streamPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", os.ErrNotExist
		}
		return streamPath, nil
	}
	return "", os.ErrNotExist
}

func parseStreamLines(raw []byte) []json.RawMessage {
	lines := bytes.Split(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), []byte("\n"))
	out := make([]json.RawMessage, 0, len(lines))
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			continue
		}
		cp := make([]byte, len(trimmed))
		copy(cp, trimmed)
		out = append(out, json.RawMessage(cp))
	}
	return out
}

func (s *Server) streamAttemptSSE(w http.ResponseWriter, r *http.Request, streamPath string) {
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

	var offset int64
	var seq int64
	var pending []byte

	drain := func() {
		f, err := os.Open(streamPath)
		if err != nil {
			return
		}
		defer f.Close()
		if _, err := f.Seek(offset, 0); err != nil {
			return
		}
		buf := make([]byte, 32*1024)
		for {
			n, rerr := f.Read(buf)
			if n > 0 {
				offset += int64(n)
				pending = append(pending, buf[:n]...)
				for {
					idx := bytes.IndexByte(pending, '\n')
					if idx < 0 {
						break
					}
					line := bytes.TrimSpace(pending[:idx])
					pending = pending[idx+1:]
					if len(line) == 0 || !json.Valid(line) {
						continue
					}
					seq++
					_, _ = w.Write([]byte("id: " + strconv.FormatInt(seq, 10) + "\n"))
					_, _ = w.Write([]byte("event: stream\n"))
					_, _ = w.Write([]byte("data: " + string(line) + "\n\n"))
					flusher.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
	}

	drain()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-poll.C:
			drain()
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		}
	}
}

func writeJSONErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// itoa converts an int64 to its base-10 string form.
func itoa(v int64) string { return strconv.FormatInt(v, 10) }
