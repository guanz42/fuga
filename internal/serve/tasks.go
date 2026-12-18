package serve

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	Discussion        *DiscussionProgress `json:"discussion,omitempty"`
	TaskID            string              `json:"task_id"`
	Title             string              `json:"title,omitempty"`
	RepoAlias         string              `json:"repo_alias,omitempty"`
	Corrupt           bool                `json:"corrupt,omitempty"`
	Error             string              `json:"error,omitempty"`
	TaskStatus        string              `json:"task_status,omitempty"`
	QualityStatus     string              `json:"quality_status,omitempty"`
	CurrentStage      string              `json:"current_stage,omitempty"`
	ProcessState      string              `json:"process_state,omitempty"`
	Template          string              `json:"template,omitempty"`
	UpdatedAt         string              `json:"updated_at,omitempty"`
	OrigRepo          string              `json:"-"`
	TransitionSeq     int64               `json:"transition_seq"`
	AgentCallsUsed    int                 `json:"agent_calls_used"`
	MaxAgentCalls     int                 `json:"max_agent_calls"`
	IsDesignPause      bool                `json:"is_design_pause,omitempty"`
	CandidateAvailable bool                `json:"candidate_available,omitempty"`
	OpenBlockingCount  int                 `json:"open_blocking_count,omitempty"`
	DeliveryBranch    string              `json:"delivery_branch,omitempty"`
	DeliveryCommitSHA string              `json:"delivery_commit_sha,omitempty"`
	ActivityPulse     *ActivityPulse      `json:"activity_pulse,omitempty"`
	DiffStat          *DiffStat           `json:"diff_stat,omitempty"`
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
	Discussion        *DiscussionProgress       `json:"discussion,omitempty"`
	TaskID            string                    `json:"task_id"`
	RepoAlias         string                    `json:"repo_alias,omitempty"`
	State             state.TaskState           `json:"state"`
	StageTimeline     []StageTimelineItem       `json:"stage_timeline,omitempty"`
	ActiveReviews     []ReviewView              `json:"active_reviews"`
	DeliveryMarkdown  string                    `json:"delivery_markdown"`
	DecisionMarkdown  string                    `json:"decision_markdown,omitempty"`
	GuidanceMarkdown  string                    `json:"guidance_markdown,omitempty"`
	ActiveJob         bool                      `json:"active_job"`
	IsDesignPause     bool                      `json:"is_design_pause,omitempty"`
	ActivityPulse     *ActivityPulse            `json:"activity_pulse,omitempty"`
	DiffStat          *DiffStat                 `json:"diff_stat,omitempty"`
	DeliveryReadiness *gitops.DeliveryReadiness `json:"delivery_readiness,omitempty"`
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

		sum := TaskSummary{
			TaskID:         st.TaskID,
			Title:          st.Title,
			RepoAlias:      filepath.Base(st.OrigRepo),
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
			IsDesignPause: st.PauseAfterDesign && st.TaskStatus == state.TaskWaitingUser &&
				st.IsStageValidlyCompleted(state.StageDesignReview) && !st.IsStageValidlyCompleted(state.StageDev),
			CandidateAvailable: st.CandidateAvailable,
		}
		if del := st.Evidence.Delivery; del != nil {
			sum.DeliveryBranch = del.Branch
			sum.DeliveryCommitSHA = del.CommitSHA
		}
		if st.TaskStatus == state.TaskRunning {
			sum.ActivityPulse = ReadActivityPulse(taskDir, st, time.Now())
		} else if st.TaskStatus == state.TaskWaitingUser {
			sum.OpenBlockingCount = len(openBlockingItems(buildReviewViews(taskDir, st)))
		} else if st.TaskStatus == state.TaskCompleted && st.CandidateAvailable {
			sum.DiffStat = ComputeDiffStat(taskDir, st)
		}
		out = append(out, sum)
	}

	sortTasks(out)
	return out, nil
}

func sortTasks(out []TaskSummary) {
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
		RepoAlias:        filepath.Base(st.OrigRepo),
		State:            st,
		StageTimeline:    BuildStageTimeline(st),
		ActiveReviews:    buildReviewViews(taskDir, st),
		DeliveryMarkdown: readDeliveryMarkdown(taskDir),
		DecisionMarkdown: readOptionalTaskMarkdown(taskDir, "decision.md"),
		GuidanceMarkdown: readOptionalTaskMarkdown(taskDir, "guidance.md"),
		IsDesignPause: st.PauseAfterDesign && st.TaskStatus == state.TaskWaitingUser &&
			st.IsStageValidlyCompleted(state.StageDesignReview) && !st.IsStageValidlyCompleted(state.StageDev),
	}
	if active != nil {
		detail.ActiveJob = active(taskID)
	}
	if st.TaskStatus == state.TaskRunning {
		detail.ActivityPulse = ReadActivityPulse(taskDir, st, time.Now())
	}
	if st.CandidateAvailable || st.TaskStatus == state.TaskCompleted {
		detail.DiffStat = ComputeDiffStat(taskDir, st)
	}
	if !detail.ActiveJob &&
		(st.ProcessState == "" || st.ProcessState == state.ProcessIdle) &&
		st.CandidateAvailable && st.CheckpointSHA != "" &&
		st.TaskStatus == state.TaskCompleted &&
		(st.QualityStatus == state.QualityPassed || st.QualityStatus == state.QualityAcceptedWithRisks) &&
		(st.Evidence.Delivery == nil || st.Evidence.Delivery.CommitSHA == "") {
		rd := inspectTaskDeliveryReadiness(taskDir, st)
		detail.DeliveryReadiness = &rd
	}
	return detail, nil
}

func readOptionalTaskMarkdown(taskDir, name string) string {
	data, _, err := readSafeTaskFile(taskDir, name, 64<<10, false)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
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

// OpenBlockingItems returns findings the current reports still require the user to address.
func (d TaskDetail) OpenBlockingItems() []BlockingItem {
	return openBlockingItems(d.ActiveReviews)
}

func openBlockingItems(reviews []ReviewView) []BlockingItem {
	items := []BlockingItem{}
	for _, rev := range reviews {
		for _, f := range rev.Findings {
			if f.Disposition != validator.StatusOpen || !slices.Contains(rev.BlockingIDs, f.ID) {
				continue
			}
			loc := strings.TrimSpace(f.Location.File)
			if loc != "" && f.Location.Line > 0 {
				loc = fmt.Sprintf("%s:%d", loc, f.Location.Line)
			} else if loc != "" && strings.TrimSpace(f.Location.Section) != "" {
				loc = loc + " §" + strings.TrimSpace(f.Location.Section)
			}
			items = append(items, BlockingItem{
				Stage: rev.Stage, FindingID: f.ID, AttemptID: rev.AttemptID,
				Severity: f.Severity, Claim: f.Claim, Location: loc,
			})
		}
	}
	return items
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
	DesignPreviewPageRunes = 2800
	maxFullDesignRunes     = 24000
	noDesignPreview        = "当前任务暂无设计稿（design.md）。"
)

// buildDesignPreview loads the current design for paged delivery in Feishu.
func buildDesignPreview(runsRoot, taskID string) (string, error) {
	taskDir, err := resolveTaskDir(runsRoot, taskID)
	if err != nil {
		return "", err
	}
	st, err := state.Load(taskDir)
	if err != nil {
		return "", err
	}
	design, err := loadActiveDesign(taskDir, st)
	if err != nil {
		return "", err
	}
	return truncateDesign(design, maxFullDesignRunes, "\n\n…（内容已截断，完整内容请查看控制台或本地产物）"), nil
}

func loadActiveDesign(taskDir string, st state.TaskState) (string, error) {
	raw, err := readDesignFile(taskDir, st)
	if err != nil {
		return "", err
	}
	design := strings.TrimSpace(strings.ReplaceAll(raw, "\r\n", "\n"))
	if design == "" {
		return noDesignPreview, nil
	}
	return design, nil
}

func readDesignFile(taskDir string, st state.TaskState) (string, error) {
	if !safeTaskIDRe.MatchString(st.TaskID) || st.TaskID != filepath.Base(taskDir) {
		return "", errNotFound
	}
	rel := st.ActiveDesignPath
	if rel == "" {
		return "", nil
	}
	if !filepath.IsLocal(rel) {
		return "", errNotFound
	}
	root, err := filepath.EvalSymlinks(taskDir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, rel)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errNotFound
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	local, err := filepath.Rel(root, resolved)
	if err != nil || !filepath.IsLocal(local) {
		return "", errNotFound
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func truncateDesign(design string, limit int, note string) string {
	runes := []rune(design)
	if len(runes) <= limit {
		return design
	}
	return strings.TrimSpace(string(runes[:limit-len([]rune(note))])) + note
}
