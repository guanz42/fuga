package serve

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"fuga/internal/state"
)

const (
	maxDiffReadBytes    = 2 << 20   // 2 MiB safety cap for unified diff parsing
	maxTestLogReadBytes = 128 << 10 // 128 KiB tail cap for verification log view
	maxDesignReadBytes  = 512 << 10 // 512 KiB cap for full design view
)

// DiffStat summarizes code changes without exposing source lines (safe for IM delivery cards).
type DiffStat struct {
	Files   int `json:"files"`
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
}

// DiffLineView carries parsed old/new line numbers for mobile diff and inline finding context.
type DiffLineView struct {
	Kind    string `json:"kind"` // "meta" | "hunk" | "ctx" | "add" | "del"
	OldLine int    `json:"old_line,omitempty"`
	NewLine int    `json:"new_line,omitempty"`
	Text    string `json:"text"`
}

// DiffFileView represents one changed file parsed from a unified patch for the Mobile Web diff viewer.
type DiffFileView struct {
	Path      string         `json:"path"`
	Added     int            `json:"added"`
	Deleted   int            `json:"deleted"`
	Lines     []string       `json:"lines"`
	Hunks     []DiffLineView `json:"hunks,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// DiffView is the structured payload returned by GET /api/tasks/{id}/diff.
type DiffView struct {
	TaskID         string         `json:"task_id"`
	CheckpointTree string         `json:"checkpoint_tree,omitempty"`
	Available      bool           `json:"available"`
	Truncated      bool           `json:"truncated,omitempty"`
	Stat           DiffStat       `json:"stat"`
	Files          []DiffFileView `json:"files"`
}

// DesignDocView is returned by GET /api/tasks/{id}/design.
type DesignDocView struct {
	TaskID    string `json:"task_id"`
	Available bool   `json:"available"`
	Version   int    `json:"version"`
	Path      string `json:"path,omitempty"`
	Hash      string `json:"hash,omitempty"`
	Content   string `json:"content,omitempty"`
}

// TestLogView is returned by GET /api/tasks/{id}/test-log.
type TestLogView struct {
	TaskID      string              `json:"task_id"`
	Available   bool                `json:"available"`
	Truncated   bool                `json:"truncated,omitempty"`
	Evidence    *state.TestEvidence `json:"evidence,omitempty"`
	LogContent  string              `json:"log_content,omitempty"`
}

// ComputeDiffStat parses candidate.patch (if safely present) into file/added/deleted counts.
func ComputeDiffStat(taskDir string, st state.TaskState) *DiffStat {
	raw, _, ok := readCandidatePatch(taskDir, st)
	if !ok {
		return nil
	}
	stat, _ := parseUnifiedDiff(raw, false)
	if stat.Files == 0 && stat.Added == 0 && stat.Deleted == 0 {
		return nil
	}
	return &stat
}

func readCandidatePatch(taskDir string, st state.TaskState) (string, bool, bool) {
	candidates := []string{}
	if st.Evidence.Patch != nil && st.Evidence.Patch.PatchPath != "" {
		candidates = append(candidates, st.Evidence.Patch.PatchPath)
	}
	candidates = append(candidates, "candidate.patch")
	for _, rel := range candidates {
		data, truncated, err := readSafeTaskFile(taskDir, rel, maxDiffReadBytes, false)
		if err == nil {
			return string(data), truncated, true
		}
	}
	return "", false, false
}

func readSafeTaskFile(taskDir, rel string, maxBytes int64, tail bool) ([]byte, bool, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return nil, false, errNotFound
	}
	root, err := filepath.EvalSymlinks(taskDir)
	if err != nil {
		return nil, false, err
	}
	var path string
	if filepath.IsAbs(rel) {
		path = rel
	} else {
		if !filepath.IsLocal(rel) {
			return nil, false, errNotFound
		}
		path = filepath.Join(root, rel)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, errNotFound
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false, err
	}
	local, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(local) {
		return nil, false, errNotFound
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if info.Size() <= maxBytes {
		data, err := io.ReadAll(io.LimitReader(f, maxBytes))
		return data, false, err
	}
	if tail {
		data, err := readTailBounded(resolved, maxBytes)
		return data, true, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	return data, true, err
}

func parseUnifiedDiff(raw string, keepLines bool) (DiffStat, []DiffFileView) {
	var stat DiffStat
	var files []DiffFileView
	var cur *DiffFileView
	var oldLine, newLine int
	var inHunk bool
	const maxLinesPerFile = 800

	flush := func() {
		if cur != nil {
			stat.Files++
			stat.Added += cur.Added
			stat.Deleted += cur.Deleted
			if keepLines {
				files = append(files, *cur)
			}
			cur = nil
			inHunk = false
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			path := extractDiffPath(line)
			cur = &DiffFileView{Path: path}
			continue
		}
		if cur == nil {
			if strings.HasPrefix(line, "+++ b/") {
				cur = &DiffFileView{Path: strings.TrimPrefix(line, "+++ b/")}
			}
			continue
		}
		if strings.HasPrefix(line, "+++ b/") {
			cur.Path = strings.TrimPrefix(line, "+++ b/")
		}

		kind := "meta"
		var ol, nl int
		switch {
		case strings.HasPrefix(line, "@@"):
			kind = "hunk"
			oldLine, newLine = parseHunkHeader(line)
			inHunk = true
		case inHunk && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			cur.Added++
			kind = "add"
			nl = newLine
			newLine++
		case inHunk && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			cur.Deleted++
			kind = "del"
			ol = oldLine
			oldLine++
		case inHunk && strings.HasPrefix(line, " "):
			kind = "ctx"
			ol = oldLine
			nl = newLine
			oldLine++
			newLine++
		case !inHunk && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			cur.Added++
		case !inHunk && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			cur.Deleted++
		}

		if keepLines {
			if len(cur.Lines) < maxLinesPerFile {
				cur.Lines = append(cur.Lines, line)
				cur.Hunks = append(cur.Hunks, DiffLineView{
					Kind:    kind,
					OldLine: ol,
					NewLine: nl,
					Text:    line,
				})
			} else {
				cur.Truncated = true
			}
		}
	}
	flush()
	return stat, files
}

func parseHunkHeader(line string) (oldStart, newStart int) {
	// Format: @@ -oldStart[,oldCount] +newStart[,newCount] @@
	oldStart, newStart = 1, 1
	parts := strings.Fields(line)
	for _, p := range parts {
		if strings.HasPrefix(p, "-") && len(p) > 1 {
			num, _, _ := strings.Cut(p[1:], ",")
			if v, err := strconv.Atoi(num); err == nil && v >= 0 {
				oldStart = v
			}
		} else if strings.HasPrefix(p, "+") && len(p) > 1 {
			num, _, _ := strings.Cut(p[1:], ",")
			if v, err := strconv.Atoi(num); err == nil && v >= 0 {
				newStart = v
			}
		}
	}
	return oldStart, newStart
}

func extractDiffPath(header string) string {
	fields := strings.Fields(header)
	if len(fields) >= 4 {
		return strings.TrimPrefix(fields[3], "b/")
	}
	return strings.TrimPrefix(header, "diff --git ")
}

func (s *Server) handleAPITaskDiff(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
	st, err := state.Load(taskDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := DiffView{TaskID: taskID, Files: []DiffFileView{}}
	if st.Evidence.Patch != nil {
		view.CheckpointTree = st.Evidence.Patch.CheckpointTree
	}
	if raw, truncated, ok := readCandidatePatch(taskDir, st); ok {
		stat, files := parseUnifiedDiff(raw, true)
		view.Available = true
		view.Truncated = truncated
		view.Stat = stat
		if files != nil {
			view.Files = files
		}
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAPITaskDesign(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
	st, err := state.Load(taskDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := DesignDocView{
		TaskID:  taskID,
		Version: st.Version,
		Path:    st.ActiveDesignPath,
		Hash:    st.Hashes.DesignMD,
	}
	if st.ActiveDesignPath != "" {
		if data, _, rerr := readSafeTaskFile(taskDir, st.ActiveDesignPath, maxDesignReadBytes, false); rerr == nil {
			view.Available = true
			view.Content = strings.TrimSpace(strings.ReplaceAll(string(data), "\r\n", "\n"))
		}
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAPITaskTestLog(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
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
	st, err := state.Load(taskDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := TestLogView{TaskID: taskID}
	if st.Evidence.Test != nil {
		evCopy := *st.Evidence.Test
		view.Evidence = &evCopy
		if evCopy.LogPath != "" {
			if data, truncated, rerr := readSafeTaskFile(taskDir, evCopy.LogPath, maxTestLogReadBytes, true); rerr == nil {
				view.Available = true
				view.Truncated = truncated
				view.LogContent = string(data)
			} else if !errors.Is(rerr, os.ErrNotExist) {
				view.Available = false
			}
		}
	}
	writeJSON(w, http.StatusOK, view)
}
