package serve

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/state"
)

// LifecycleID is stable from the first chat turn. TaskID remains the durable
// reservation for engine initialization, set only after confirmation.
func (d *Discussion) LifecycleID() string { return "disc-" + d.ID }

func (d *Discussion) PhaseForDisplay() string {
	switch {
	case d.Launch == "UNCERTAIN" || d.Attempt != "" && d.Status == "进程状态待核对":
		return "UNCERTAIN"
	case d.Phase != discussing:
		return d.Phase
	case d.NeedsAnalysis || d.BasisDirty || d.Attempt != "":
		return "ANALYZING"
	case d.AnalysisFailed || d.BasisChanged || d.Baseline.SHA == "":
		return "BLOCKED"
	case !d.HasOpenQuestions() && d.Current != nil && d.Current.Number > 0 && d.Baseline.Command == "":
		return "SETTINGS"
	}
	return d.Phase
}

// DiscussionProgress deliberately excludes private chat content and identity.
type DiscussionProgress struct {
	Phase   string `json:"phase"`
	Repo    string `json:"repo_alias"`
	Inputs  int    `json:"inputs"`
	Version int    `json:"version"`
}

func (s *DiscussionService) summary(d *Discussion, private bool) TaskSummary {
	progress := &DiscussionProgress{Phase: d.PhaseForDisplay(), Repo: d.Alias, Inputs: len(d.Inputs)}
	if d.Current != nil {
		progress.Version = d.Current.Number
	}
	t := TaskSummary{TaskID: d.LifecycleID(), Title: d.Alias + " · 需求讨论", CurrentStage: state.StageDiscussion,
		TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending, ProcessState: state.ProcessIdle,
		UpdatedAt: d.Updated.Format(time.RFC3339Nano), Discussion: progress, AgentCallsUsed: d.Calls, MaxAgentCalls: s.policy.MaxCalls}
	if private {
		if d.Current != nil {
			t.Title = state.NormalizeTitle(d.Current.Draft.Title, "")
		} else if len(d.Inputs) > 0 {
			t.Title = state.NormalizeTitle("", d.Inputs[0])
		}
	}
	if progress.Phase == "ANALYZING" || progress.Phase == discussionCreating {
		t.TaskStatus = state.TaskRunning
	}
	if d.Attempt != "" {
		switch {
		case progress.Phase == "UNCERTAIN":
			t.ProcessState = state.ProcessUnknown
		case d.PGID > 0:
			t.ProcessState = state.ProcessRunning
		default:
			t.ProcessState = state.ProcessLaunching
		}
	}
	return t
}

// PendingTasks reads atomic snapshots without activating a conversation or
// acquiring the worker lock. Menu events have open_id but no chat_id. Only a
// callback in the exact conversation can view the original discussion.
func (s *DiscussionService) PendingTasks(owner *DiscussionOwner) []TaskSummary {
	if owner != nil && !s.Allows(*owner) {
		return nil
	}
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil
	}
	var tasks []TaskSummary
	for _, e := range entries {
		if !e.IsDir() || len(e.Name()) != 64 {
			continue
		}
		snap, err := readDiscussion(filepath.Join(s.root, e.Name()))
		if err != nil || snap.Owner.Chat == "" || !s.Allows(snap.Owner) {
			continue
		}
		if owner != nil {
			want := *owner
			if want.Chat == "" {
				want.Chat = snap.Owner.Chat
			}
			if want != snap.Owner {
				continue
			}
		}
		for _, d := range snap.Drafts {
			if d.Phase == discussionDiscarded || d.Phase == discussionCreated || !s.repoAllowed(d) ||
				s.expired(d) && d.Phase != discussionCreating && d.Attempt == "" {
				continue
			}
			tasks = append(tasks, s.summary(d, owner != nil))
		}
	}
	return tasks
}

// LocalDiscussionTasks is the CLI's read-only projection. Never start a
// second service or invalidate Feishu cards just to list or inspect a task.
func LocalDiscussionTasks(cfg config.Config) []TaskSummary {
	if !cfg.Remote.Feishu.Enabled || !cfg.Remote.Feishu.Discussion.Enabled {
		return nil
	}
	path, err := DefaultServeStatePath()
	if err != nil {
		return nil
	}
	s := DiscussionService{root: filepath.Join(filepath.Dir(path), "discussions"), cfg: cfg,
		policy: cfg.Remote.Feishu.Discussion.WithDefaults(), now: time.Now}
	return s.PendingTasks(nil)
}

// MergeTaskStages prefers an initialized run during the handoff window.
// An uncertain handoff remains visible until reconciled, even with a partial run.
func MergeTaskStages(runs, pending []TaskSummary) []TaskSummary {
	if len(pending) == 0 {
		return runs
	}
	index := make(map[string]int, len(runs))
	for i, t := range runs {
		index[t.TaskID] = i
	}
	for _, t := range pending {
		if i, ok := index[t.TaskID]; ok {
			if t.Discussion.Phase == "UNCERTAIN" {
				runs[i] = t
			}
			continue
		}
		index[t.TaskID] = len(runs)
		runs = append(runs, t)
	}
	sortTasks(runs)
	return runs
}

func (s *Server) listTasks() ([]TaskSummary, error) {
	var pending []TaskSummary
	if s.discussion != nil {
		pending = s.discussion.PendingTasks(nil)
	}
	runs, err := ListTasks(s.RunsRoot)
	return MergeTaskStages(runs, pending), err
}

func (s *Server) taskDetail(id string) (TaskDetail, error) {
	if s.discussion != nil && strings.HasPrefix(id, "disc-") {
		for _, t := range s.discussion.PendingTasks(nil) {
			if t.TaskID != id {
				continue
			}
			if t.Discussion.Phase != "UNCERTAIN" {
				if _, err := resolveTaskDir(s.RunsRoot, id); err == nil {
					break
				}
			}
			return TaskDetail{TaskID: id, Discussion: t.Discussion, State: state.TaskState{
				TaskID: id, Title: t.Title, TaskStatus: t.TaskStatus, CurrentStage: t.CurrentStage, QualityStatus: t.QualityStatus,
				ProcessState: t.ProcessState, AgentCallsUsed: t.AgentCallsUsed, MaxAgentCalls: t.MaxAgentCalls, UpdatedAt: t.UpdatedAt,
			}}, nil
		}
	}
	return LoadTaskDetail(s.RunsRoot, id, s.jobActive)
}

// HasRecord checks whether the original discussion can still be opened from a run.
func (s *DiscussionService) HasRecord(o DiscussionOwner, src state.DiscussionSource) bool {
	if !s.Allows(o) || o.Chat == "" || !validDiscussionID(src.ID) {
		return false
	}
	snap, err := readDiscussion(filepath.Join(s.root, discussionKey(o)))
	d := snap.Drafts[src.ID]
	return err == nil && snap.Owner == o && d != nil && !s.expired(d) && s.repoAllowed(d) &&
		d.Current != nil && d.Current.Digest() == src.Digest && d.Current.Number == src.Version
}
