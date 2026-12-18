package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/gitops"
	"fuga/internal/state"
)

type RepoBootstrapView struct {
	Alias          string `json:"alias"`
	Branch         string `json:"branch,omitempty"`
	DefaultTestCmd string `json:"default_test_cmd,omitempty"`
}

func (s *Server) handleAPIBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var repos []RepoBootstrapView
	if s.actions != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for _, alias := range s.actions.AllowedRepoAliases() {
			info := RepoBootstrapView{Alias: alias}
			if raw := s.actions.baseCfg.Remote.AllowedRepos[alias]; raw != "" {
				if repoPath, err := config.ExpandPath(raw); err == nil {
					if br, berr := gitops.CurrentBranch(repoPath); berr == nil {
						info.Branch = br
					}
					if rcfg, cerr := config.Load(repoPath); cerr == nil {
						info.DefaultTestCmd = strings.TrimSpace(rcfg.DefaultTestCmd)
					}
					if info.DefaultTestCmd == "" {
						info.DefaultTestCmd = gitops.DetectDefaultTestCmd(ctx, repoPath, "HEAD")
					}
				}
			}
			repos = append(repos, info)
		}
	}
	if repos == nil {
		repos = []RepoBootstrapView{}
	}
	csrf, showLogout := s.pageAuthView()
	writeJSON(w, http.StatusOK, map[string]any{
		"repos":              repos,
		"actions_enabled":    s.actions != nil,
		"discussion_enabled": s.discussion != nil && s.discussion.Enabled(),
		"show_logout":        showLogout,
		"csrf_token":         csrf,
		"console_base_url":   s.watcher.ConsoleBaseURL(),
	})
}

func (s *Server) handleAPIPairPIN(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auth == nil || s.auth.Loopback || s.pairing == nil {
		writeJSON(w, http.StatusOK, map[string]any{"loopback": true})
		return
	}
	pin, exp, err := s.pairing.Issue(5 * time.Minute)
	if err != nil {
		writeJSONErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pin":        pin,
		"expires_at": exp.Format(time.RFC3339),
		"ttl_sec":    int(time.Until(exp).Seconds()),
	})
}

func (s *Server) handleAPIGlobalStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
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

	sub, unsub := s.hub.SubscribeGlobal()
	defer unsub()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-sub:
			if !ok {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			_, _ = w.Write([]byte("event: " + ev.Kind + "\n"))
			_, _ = w.Write([]byte("data: " + string(data) + "\n\n"))
			flusher.Flush()
		case <-ping.C:
			_, _ = w.Write([]byte(": ping\n\n"))
			flusher.Flush()
		}
	}
}

func (s *Server) writeStudioErr(w http.ResponseWriter, err error) {
	if isNotFound(err) || errors.Is(err, os.ErrNotExist) {
		writeJSONErrorCode(w, http.StatusNotFound, "NOT_FOUND", "discussion or task not found")
		return
	}
	var se *StudioError
	if errors.As(err, &se) {
		writeJSONErrorCode(w, se.Status, se.Code, se.Msg)
		return
	}
	status, code, msg := mapActionError(err)
	writeJSONErrorCode(w, status, code, msg)
}

func (s *Server) handleAPIDiscussions(w http.ResponseWriter, r *http.Request) {
	if s.discussion == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "requirement studio is not enabled")
		return
	}
	switch r.Method {
	case http.MethodGet:
		list := s.discussion.ListDrafts()
		if list == nil {
			list = []*StudioDraft{}
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req struct {
			RepoAlias   string `json:"repo_alias"`
			InitialText string `json:"initial_text"`
			Message     string `json:"message"`
			SourceTask  string `json:"source_task"`
		}
		if err := decodeActionPayload(r, &req, func(r *http.Request) {
			req.RepoAlias = r.PostFormValue("repo_alias")
			req.InitialText = r.PostFormValue("initial_text")
			req.Message = r.PostFormValue("message")
			req.SourceTask = r.PostFormValue("source_task")
		}); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		if strings.TrimSpace(req.InitialText) == "" {
			req.InitialText = req.Message
		}
		draft, err := s.discussion.CreateDraft(req.RepoAlias, req.InitialText, req.SourceTask)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, draft)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAPIDiscussionSubtree(w http.ResponseWriter, r *http.Request) {
	if s.discussion == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "requirement studio is not enabled")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/discussions/")
	parts := strings.SplitN(rest, "/", 2)
	id := normalizeDraftID(parts[0])
	if !validDiscussionID(id) {
		http.NotFound(w, r)
		return
	}

	if len(parts) == 1 || parts[1] == "" {
		switch r.Method {
		case http.MethodGet:
			draft, err := s.discussion.GetDraft(id)
			if err != nil {
				s.writeStudioErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, draft)
		case http.MethodPatch:
			var patch StudioDraftPatch
			if err := decodeActionPayload(r, &patch, func(*http.Request) {}); err != nil {
				writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
				return
			}
			draft, err := s.discussion.PatchDraft(id, patch)
			if err != nil {
				s.writeStudioErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, draft)
		case http.MethodDelete:
			if err := s.discussion.DiscardDraft(id); err != nil {
				s.writeStudioErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "discarded", "id": id})
		default:
			w.Header().Set("Allow", "GET, PATCH, DELETE")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	switch parts[1] {
	case "messages":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Text           string `json:"text"`
			DraftRequested bool   `json:"draft_requested"`
		}
		if err := decodeActionPayload(r, &req, func(r *http.Request) {
			req.Text = r.PostFormValue("text")
			req.DraftRequested = r.PostFormValue("draft_requested") == "true" || r.PostFormValue("draft_requested") == "1"
		}); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		draft, err := s.discussion.AddDraftMessage(id, req.Text, req.DraftRequested)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, draft)

	case "confirm":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Digest string `json:"digest"`
		}
		if err := decodeActionPayload(r, &req, func(r *http.Request) {
			req.Digest = r.PostFormValue("digest")
		}); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		draft, err := s.discussion.ConfirmDraft(id, req.Digest)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, draft)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSteer(w http.ResponseWriter, r *http.Request, taskID string) {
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
		Guidance           string `json:"guidance"`
		IncludeTestFailure bool   `json:"include_test_failure"`
		GrantRevision      bool   `json:"grant_revision"`
	}
	req.GrantRevision = true
	if err := decodeActionPayload(r, &req, func(r *http.Request) {
		req.Guidance = r.PostFormValue("guidance")
		req.IncludeTestFailure = r.PostFormValue("include_test_failure") == "true" || r.PostFormValue("include_test_failure") == "1"
		if gr := strings.TrimSpace(r.PostFormValue("grant_revision")); gr != "" {
			req.GrantRevision = gr == "true" || gr == "1" || gr == "on"
		}
	}); err != nil {
		writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	if err := s.actions.SteerAndResume(taskID, engine.SteerOptions{
		Guidance:           req.Guidance,
		IncludeTestFailure: req.IncludeTestFailure,
		GrantRevision:      req.GrantRevision,
	}); err != nil {
		status, code, msg := mapActionError(err)
		writeJSONErrorCode(w, status, code, msg)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"status":  "accepted",
		"task_id": taskID,
	})
}

func (s *Server) handleDesignCopilot(w http.ResponseWriter, r *http.Request, taskID, sub string) {
	if s.discussion == nil {
		writeJSONErrorCode(w, http.StatusNotImplemented, "ACTIONS_DISABLED", "design copilot is not enabled")
		return
	}
	if sub == "submit" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := s.discussion.SubmitDesignNotes(taskID); err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "accepted", "task_id": taskID})
		return
	}
	if sub != "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		sess, err := s.discussion.GetDesignCopilot(taskID)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, sess)
	case http.MethodPost:
		var req struct {
			Question  string `json:"question"`
			AutoStage *bool  `json:"auto_stage"`
		}
		if err := decodeActionPayload(r, &req, func(r *http.Request) {
			req.Question = r.PostFormValue("question")
		}); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		autoStage := true
		if req.AutoStage != nil {
			autoStage = *req.AutoStage
		}
		sess, err := s.discussion.AskDesignCopilot(taskID, req.Question, autoStage)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, sess)
	case http.MethodPut:
		var req struct {
			Notes []string `json:"notes"`
		}
		if err := decodeActionPayload(r, &req, func(*http.Request) {}); err != nil {
			writeJSONErrorCode(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		sess, err := s.discussion.SetDesignNotes(taskID, req.Notes)
		if err != nil {
			s.writeStudioErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, sess)
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) listTasks() ([]TaskSummary, error) {
	runs, err := ListTasks(s.RunsRoot)
	if err != nil {
		return nil, err
	}
	if s.watcher != nil {
		for i := range runs {
			if runs[i].OrigRepo != "" {
				if alias := s.watcher.repoAliasForPath(runs[i].OrigRepo); alias != "" {
					runs[i].RepoAlias = alias
				}
			}
		}
	}
	return s.discussion.listTasksWithStudio(runs), nil
}

func (s *Server) taskDetail(id string) (TaskDetail, error) {
	if s.discussion != nil && strings.HasPrefix(id, "disc-") {
		if draft, err := s.discussion.GetDraft(id); err == nil {
			if draft.DisplayPhase != "UNCERTAIN" {
				if _, rerr := resolveTaskDir(s.RunsRoot, id); rerr == nil {
					goto loadRun
				}
			}
			sum := s.discussion.draftSummary(draft)
			return TaskDetail{
				TaskID:     id,
				RepoAlias:  draft.Alias,
				Discussion: sum.Discussion,
				State: state.TaskState{
					TaskID:         id,
					Title:          sum.Title,
					TaskStatus:     sum.TaskStatus,
					CurrentStage:   sum.CurrentStage,
					QualityStatus:  sum.QualityStatus,
					ProcessState:   sum.ProcessState,
					AgentCallsUsed: sum.AgentCallsUsed,
					MaxAgentCalls:  sum.MaxAgentCalls,
					UpdatedAt:      sum.UpdatedAt,
				},
			}, nil
		}
	}
loadRun:
	detail, err := LoadTaskDetail(s.RunsRoot, id, s.jobActive)
	if err == nil && s.watcher != nil && detail.State.OrigRepo != "" {
		if alias := s.watcher.repoAliasForPath(detail.State.OrigRepo); alias != "" {
			detail.RepoAlias = alias
		}
	}
	return detail, err
}
