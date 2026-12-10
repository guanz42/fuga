package serve

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/report"
	"fuga/internal/state"
	"fuga/internal/validator"
)

// safeTaskIDRe mirrors the engine's task_id validation so enumeration never trusts arbitrary
// directory names (path traversal / symlink escape defense).
var safeTaskIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// TaskSummary is the lightweight read-only view of a task for list rendering and /api/tasks.
// For corrupt tasks, Corrupt is true, Error carries the reason, and the state-derived fields
// are zero.
type TaskSummary struct {
	TaskID         string `json:"task_id"`
	Title          string `json:"title,omitempty"`
	Corrupt        bool   `json:"corrupt,omitempty"`
	Error          string `json:"error,omitempty"`
	TaskStatus     string `json:"task_status,omitempty"`
	QualityStatus  string `json:"quality_status,omitempty"`
	CurrentStage   string `json:"current_stage,omitempty"`
	ProcessState   string `json:"process_state,omitempty"`
	Template       string `json:"template,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	OrigRepo       string `json:"-"`
	TransitionSeq  int64  `json:"transition_seq"`
	AgentCallsUsed int    `json:"agent_calls_used"`
	MaxAgentCalls  int    `json:"max_agent_calls"`
}

// FindingView is a resolved finding with its effective disposition for the detail view.
type FindingView struct {
	ID          string             `json:"id"`
	Severity    string             `json:"severity"`
	Status      string             `json:"status"`
	Claim       string             `json:"claim"`
	Location    validator.Location `json:"location"`
	Suggestion  string             `json:"suggestion,omitempty"`
	Reason      string             `json:"reason,omitempty"`
	Disposition string             `json:"disposition"`
}

// ReviewView is one active review plus its parsed findings, for /api/tasks/{id}.
type ReviewView struct {
	Stage         string        `json:"stage"`
	AttemptID     string        `json:"attempt_id"`
	ReportPath    string        `json:"report_path"`
	TargetHash    string        `json:"target_hash"`
	ReviewerModel string        `json:"reviewer_model"`
	BlockingIDs   []string      `json:"blocking_finding_ids,omitempty"`
	Findings      []FindingView `json:"findings"`
	Error         string        `json:"error,omitempty"`
}

// TaskDetail is the full read-only detail payload for /api/tasks/{id}.
type TaskDetail struct {
	TaskID           string          `json:"task_id"`
	State            state.TaskState `json:"state"`
	ActiveReviews    []ReviewView    `json:"active_reviews"`
	DeliveryMarkdown string          `json:"delivery_markdown"`
	ActiveJob        bool            `json:"active_job"`
}

// jobActive is the predicate used to annotate a task as having an in-process resume running.
type jobActive func(taskID string) bool

// ListTasks enumerates tasks under runsRoot. It skips non-directory and symlinked entries, skips
// names not matching safeTaskIDRe, and requires state.json to exist. A task whose state is corrupt
// is surfaced as a Corrupt placeholder rather than aborting the whole listing. Results are sorted
// by UpdatedAt descending (corrupt entries last, by name).
func ListTasks(runsRoot string) ([]TaskSummary, error) {
	entries, err := os.ReadDir(runsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []TaskSummary{}, nil
		}
		return nil, fmt.Errorf("read runs_root %s: %w", runsRoot, err)
	}

	out := make([]TaskSummary, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		if !safeTaskIDRe.MatchString(name) {
			continue
		}
		taskDir := filepath.Join(runsRoot, name)
		file, err := os.Lstat(state.StatePath(taskDir))
		if err != nil {
			// Not a task directory.
			continue
		}
		if !file.Mode().IsRegular() {
			out = append(out, TaskSummary{TaskID: name, Corrupt: true, Error: "state.json is not a regular file"})
			continue
		}

		st, lerr := state.Load(taskDir)
		if lerr != nil {
			out = append(out, TaskSummary{TaskID: name, Corrupt: true, Error: lerr.Error()})
			continue
		}
		if st.TaskID != name {
			out = append(out, TaskSummary{TaskID: name, Corrupt: true, Error: fmt.Sprintf("state task_id %q does not match directory name", st.TaskID)})
			continue
		}
		if _, verr := config.ValidateRunsRoot(filepath.Dir(taskDir), st.OrigRepo); verr != nil {
			out = append(out, TaskSummary{TaskID: name, Corrupt: true, Error: verr.Error()})
			continue
		}

		out = append(out, TaskSummary{
			TaskID:         st.TaskID,
			Title:          st.Title,
			TaskStatus:     st.TaskStatus,
			QualityStatus:  st.QualityStatus,
			CurrentStage:   st.CurrentStage,
			ProcessState:   st.ProcessState,
			Template:       st.Template,
			UpdatedAt:      st.UpdatedAt,
			OrigRepo:       st.OrigRepo,
			TransitionSeq:  st.TransitionSeq,
			AgentCallsUsed: st.AgentCallsUsed,
			MaxAgentCalls:  st.MaxAgentCalls,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Corrupt != out[j].Corrupt {
			return !out[i].Corrupt
		}
		ti, ei := parseUpdatedAt(out[i].UpdatedAt)
		tj, ej := parseUpdatedAt(out[j].UpdatedAt)
		switch {
		case ei == nil && ej == nil:
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
		case ei == nil:
			return true
		case ej == nil:
			return false
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out, nil
}

// parseUpdatedAt parses an RFC3339 timestamp for correct chronological ordering across mixed
// UTC/local offsets. Returns an error for unparseable input so callers can fall back gracefully.
func parseUpdatedAt(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("empty")
	}
	return time.Parse(time.RFC3339, s)
}

// resolveTaskDir validates taskID and confirms taskDir is a real (non-symlink) directory holding
// state.json. It returns errNotFound for unsafe ids, symlinks, non-directories, or missing state.
func resolveTaskDir(runsRoot, taskID string) (string, error) {
	if !safeTaskIDRe.MatchString(taskID) {
		return "", errNotFound
	}
	taskDir := filepath.Join(runsRoot, taskID)
	info, err := os.Lstat(taskDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errNotFound
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errNotFound
	}
	if _, serr := os.Stat(state.StatePath(taskDir)); serr != nil {
		if errors.Is(serr, os.ErrNotExist) {
			return "", errNotFound
		}
		return "", serr
	}
	return taskDir, nil
}

// LoadTaskDetail aggregates the read-only detail view for a single task.
func LoadTaskDetail(runsRoot, taskID string, active jobActive) (TaskDetail, error) {
	taskDir, err := resolveTaskDir(runsRoot, taskID)
	if err != nil {
		return TaskDetail{}, err
	}
	st, err := state.Load(taskDir)
	if err != nil {
		return TaskDetail{}, fmt.Errorf("load state: %w", err)
	}
	if st.TaskID != taskID {
		return TaskDetail{}, errNotFound
	}

	detail := TaskDetail{
		TaskID:           st.TaskID,
		State:            st,
		ActiveReviews:    buildReviewViews(taskDir, st),
		DeliveryMarkdown: readDeliveryMarkdown(taskDir),
	}
	if active != nil {
		detail.ActiveJob = active(taskID)
	}
	return detail, nil
}

func readDeliveryMarkdown(taskDir string) string {
	data, err := os.ReadFile(filepath.Join(taskDir, "delivery.md"))
	if err != nil {
		return ""
	}
	return string(data)
}

func buildReviewViews(taskDir string, st state.TaskState) []ReviewView {
	views := []ReviewView{}
	for _, rev := range report.CurrentReviews(st) {
		rv := ReviewView{
			Stage:         rev.Stage,
			AttemptID:     rev.AttemptID,
			ReportPath:    rev.ReportPath,
			TargetHash:    rev.TargetHash,
			ReviewerModel: rev.ReviewerModel,
			BlockingIDs:   rev.BlockingFindingIDs,
		}
		raw, err := rev.Read(taskDir)
		if err != nil {
			rv.Error = err.Error()
			views = append(views, rv)
			continue
		}
		blocking := make(map[string]struct{}, len(rev.BlockingFindingIDs))
		for _, id := range rev.BlockingFindingIDs {
			blocking[id] = struct{}{}
		}
		for _, f := range raw.Findings {
			fv := FindingView{
				ID:         f.ID,
				Severity:   f.Severity,
				Status:     f.Status,
				Claim:      f.Claim,
				Location:   f.Location,
				Suggestion: f.Suggestion,
				Reason:     f.Reason,
			}
			if _, isBlocking := blocking[f.ID]; isBlocking {
				fv.Disposition = validator.StatusOpen
				if st.HasIgnoredFinding(rev.Stage, rev.TargetHash, rev.AttemptID, f.ID) {
					fv.Disposition = validator.StatusIgnored
				}
			} else {
				fv.Disposition = f.Status
			}
			rv.Findings = append(rv.Findings, fv)
		}
		views = append(views, rv)
	}
	return views
}

// errNotFound signals a 404 for an unknown or unsafe task id.
var errNotFound = errors.New("task not found")

// isNotFound reports whether err is errNotFound.
func isNotFound(err error) bool { return errors.Is(err, errNotFound) }

// trimTaskID normalizes a path suffix into a task id candidate.
func trimTaskID(raw string) string {
	return strings.TrimSpace(strings.TrimSuffix(raw, "/"))
}

const (
	maxPreviewRunes  = 2800
	maxFullReadRunes = 24000
)

// BuildTaskPreview returns a read-only truncated text preview of task artifacts ("diff", "design",
// "delivery", or "logs") for mobile inspection without exposing arbitrary host paths.
func BuildTaskPreview(runsRoot, taskID, kind string) (string, error) {
	return buildTaskPreviewWithLimit(runsRoot, taskID, kind, maxPreviewRunes)
}

// BuildTaskFullPreview returns a larger read-only text view (up to 24k runes) suitable for chunked
// delivery into Feishu chat when the user clicks "View full design" or "View code diff".
func BuildTaskFullPreview(runsRoot, taskID, kind string) (string, error) {
	return buildTaskPreviewWithLimit(runsRoot, taskID, kind, maxFullReadRunes)
}

func buildTaskPreviewWithLimit(runsRoot, taskID, kind string, limit int) (string, error) {
	taskDir, err := resolveTaskDir(runsRoot, taskID)
	if err != nil {
		return "", err
	}
	st, err := state.Load(taskDir)
	if err != nil {
		return "", fmt.Errorf("load state: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "diff":
		if st.CheckpointSHA == "" {
			return "当前任务尚无代码检查点，暂无 diff。", nil
		}
		repoDir := filepath.Join(taskDir, "repo")
		summary, serr := gitops.ChangeSummary(repoDir, st.BaseSHA, st.CheckpointSHA)
		diffText, derr := gitops.DiffRange(repoDir, st.BaseSHA, st.CheckpointSHA)
		if serr != nil && derr != nil {
			return "", fmt.Errorf("read diff: %w", derr)
		}
		var b strings.Builder
		if strings.TrimSpace(summary) != "" {
			b.WriteString("变更统计：\n")
			b.WriteString(strings.TrimSpace(summary))
			b.WriteString("\n\n")
		}
		if strings.TrimSpace(diffText) != "" {
			b.WriteString("补丁摘录：\n")
			b.WriteString(truncatePreviewHead(diffText, limit))
		}
		if b.Len() == 0 {
			return "基线与当前检查点之间无代码变更。", nil
		}
		return strings.TrimSpace(b.String()), nil

	case "design":
		if st.ActiveDesignPath == "" || !filepath.IsLocal(st.ActiveDesignPath) {
			return "当前任务暂无设计稿（design.md）。", nil
		}
		text, err := readLocalRegularFile(taskDir, st.ActiveDesignPath)
		if err != nil {
			return "", err
		}
		return truncatePreviewHead(text, limit), nil

	case "delivery":
		text, err := readLocalRegularFile(taskDir, "delivery.md")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "当前任务尚未生成交付报告（delivery.md）。", nil
			}
			return "", err
		}
		return truncatePreviewHead(text, limit), nil

	case "logs":
		rel := ""
		if st.Evidence.Test != nil && st.Evidence.Test.LogPath != "" {
			rel = st.Evidence.Test.LogPath
		}
		if rel == "" {
			for i := len(st.StageHistory) - 1; i >= 0; i-- {
				if st.StageHistory[i].ReportPath != "" {
					rel = st.StageHistory[i].ReportPath
					break
				}
			}
		}
		if rel == "" || !filepath.IsLocal(rel) {
			return "当前任务暂无可查看的验证或尝试日志。", nil
		}
		text, err := readLocalRegularFile(taskDir, rel)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("文件：%s\n\n%s", rel, truncatePreviewTail(text, limit)), nil

	default:
		return "", fmt.Errorf("不支持的查看类型 %q（支持 diff / design / delivery / logs）", kind)
	}
}

func readLocalRegularFile(taskDir, rel string) (string, error) {
	if !filepath.IsLocal(rel) {
		return "", errNotFound
	}
	abs := filepath.Join(taskDir, rel)
	info, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", errNotFound
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func truncatePreviewHead(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "\n\n...（内容已截断，完整内容请查看控制台或本地产物）"
}

func truncatePreviewTail(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return "...（前文已截断）\n\n" + string(runes[len(runes)-maxRunes:])
}
