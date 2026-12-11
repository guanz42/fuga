package feishu

import (
	"fuga/internal/engine"
	"fuga/internal/serve"
	"fuga/internal/state"
)

type fakeCommandService struct {
	tasks         []serve.TaskSummary
	detail        serve.TaskDetail
	detailFn      func(taskID string) (serve.TaskDetail, error)
	aliases       []string
	createCalls   int
	lastCreate    serve.CreateTaskRequest
	createState   state.TaskState
	createErr     error
	ignoreCalls   int
	exportCalls   int
	resumeCalls   int
	cancelCalls   int
	commitCalls   int
	previewCalls  int
	feedbackCalls int
	lastFeedback  struct{ taskID, text string }
	feedbackErr   error
	lastCancel    string
	lastPreview   struct{ taskID, kind string }
	previewText   string
	previewErr    error
	lastCommit    struct {
		taskID string
		opts   engine.CommitOptions
	}
	commitRes  engine.CommitResult
	commitErr  error
	cancelErr  error
	lastIgnore struct{ taskID, reportID, findingID, reason string }
	onIgnore   func(taskID, reportAttemptID, findingID, reason string)
	lastExport struct {
		taskID string
		force  bool
	}
	lastResume struct {
		taskID string
		from   string
		rebind bool
	}
	resumeErr error
	ignoreErr error
	exportErr error
}

func (f *fakeCommandService) ListTasks() ([]serve.TaskSummary, error) { return f.tasks, nil }
func (f *fakeCommandService) TaskDetail(taskID string) (serve.TaskDetail, error) {
	if f.detailFn != nil {
		return f.detailFn(taskID)
	}
	return f.detail, nil
}
func (f *fakeCommandService) TaskFullPreview(taskID, kind string) (string, error) {
	f.previewCalls++
	f.lastPreview.taskID = taskID
	f.lastPreview.kind = kind
	if f.previewErr != nil {
		return "", f.previewErr
	}
	if f.previewText != "" {
		return f.previewText, nil
	}
	return "preview:" + kind + ":" + taskID, nil
}
func (f *fakeCommandService) SubmitDecisionAndResume(taskID, feedback string) error {
	f.feedbackCalls++
	f.lastFeedback.taskID = taskID
	f.lastFeedback.text = feedback
	return f.feedbackErr
}
func (f *fakeCommandService) Cancel(taskID string) error {
	f.cancelCalls++
	f.lastCancel = taskID
	return f.cancelErr
}
func (f *fakeCommandService) CommitLocal(taskID string, opts engine.CommitOptions) (engine.CommitResult, error) {
	f.commitCalls++
	f.lastCommit.taskID = taskID
	f.lastCommit.opts = opts
	if f.commitErr != nil {
		return engine.CommitResult{}, f.commitErr
	}
	if f.commitRes.CommitSHA != "" {
		return f.commitRes, nil
	}
	mode := engine.CommitModeMerge
	branch := "main"
	if opts.NewBranch || opts.Branch != "" {
		mode = engine.CommitModeBranch
		branch = opts.Branch
		if branch == "" {
			branch = "fuga/" + taskID
		}
	}
	return engine.CommitResult{
		State:         state.TaskState{TaskID: taskID, TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed},
		Mode:          mode,
		Branch:        branch,
		CommitSHA:     "abcdef1234567890",
		CommitMessage: "feat: local commit",
	}, nil
}
func (f *fakeCommandService) AllowedRepoAliases() []string { return f.aliases }
func (f *fakeCommandService) CreateAndStart(req serve.CreateTaskRequest) (state.TaskState, error) {
	f.createCalls++
	f.lastCreate = req
	if f.createErr != nil {
		return f.createState, f.createErr
	}
	st := f.createState
	if st.TaskID == "" {
		st.TaskID = req.RepoAlias + "-20261210-120000"
	}
	if st.Template == "" {
		st.Template = req.Template
	}
	return st, nil
}
func (f *fakeCommandService) Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error) {
	f.ignoreCalls++
	f.lastIgnore.taskID = taskID
	f.lastIgnore.reportID = reportAttemptID
	f.lastIgnore.findingID = findingID
	f.lastIgnore.reason = reason
	if f.ignoreErr != nil {
		return state.TaskState{}, f.ignoreErr
	}
	if f.onIgnore != nil {
		f.onIgnore(taskID, reportAttemptID, findingID, reason)
	}
	return state.TaskState{TaskID: taskID, TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending}, nil
}
func (f *fakeCommandService) Export(taskID string, force bool) (engine.ExportResult, error) {
	f.exportCalls++
	f.lastExport.taskID = taskID
	f.lastExport.force = force
	if f.exportErr != nil {
		return engine.ExportResult{}, f.exportErr
	}
	return engine.ExportResult{
		State:        state.TaskState{TaskID: taskID, TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityFailed},
		PatchPath:    "/runs/" + taskID + "/candidate.patch",
		DeliveryPath: "/runs/" + taskID + "/delivery.md",
	}, nil
}
func (f *fakeCommandService) StartResumeWithOptions(taskID string, opts engine.ResumeOptions) error {
	f.resumeCalls++
	f.lastResume.taskID = taskID
	f.lastResume.from = opts.FromStage
	f.lastResume.rebind = opts.RebindModels
	return f.resumeErr
}
