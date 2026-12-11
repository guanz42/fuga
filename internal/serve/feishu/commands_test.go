package feishu

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	lastPreview   string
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
	resumeErr   error
	ignoreErr   error
	exportErr   error
	exportState state.TaskState
}

func (f *fakeCommandService) ListTasks() ([]serve.TaskSummary, error) { return f.tasks, nil }
func (f *fakeCommandService) TaskDetail(taskID string) (serve.TaskDetail, error) {
	if f.detailFn != nil {
		return f.detailFn(taskID)
	}
	return f.detail, nil
}
func (f *fakeCommandService) TaskDesignPreview(taskID string, _ bool) (string, error) {
	f.previewCalls++
	f.lastPreview = taskID
	if f.previewErr != nil {
		return "", f.previewErr
	}
	if f.previewText != "" {
		return f.previewText, nil
	}
	return "preview:design:" + taskID, nil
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
	st := f.exportState
	if st.TaskID == "" {
		st = state.TaskState{TaskID: taskID, TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityFailed}
	}
	return engine.ExportResult{
		State:        st,
		PatchPath:    "/runs/" + taskID + "/candidate.patch",
		DeliveryPath: "/runs/" + taskID + "/delivery.md",
	}, nil
}
func (f *fakeCommandService) StartResume(taskID, fromStage string) error {
	return f.StartResumeWithOptions(taskID, engine.ResumeOptions{FromStage: fromStage})
}
func (f *fakeCommandService) StartResumeWithOptions(taskID string, opts engine.ResumeOptions) error {
	f.resumeCalls++
	f.lastResume.taskID = taskID
	f.lastResume.from = opts.FromStage
	f.lastResume.rebind = opts.RebindModels
	return f.resumeErr
}

func TestParseCommand(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    ParsedCommand
		wantErr bool
	}{
		{"list with mention", "@_user_1 list", ParsedCommand{Name: "list"}, false},
		{"new english", "new", ParsedCommand{Name: "new"}, false},
		{"new chinese with mention", "@bot 新建", ParsedCommand{Name: "new"}, false},
		{"repos", "repos", ParsedCommand{Name: "repos"}, false},
		{"new extra args errors", "new fuga", ParsedCommand{}, true},
		{"status", "status task-123", ParsedCommand{Name: "status", TaskID: "task-123"}, false},
		{"resume with from", "@bot resume task-1 --from review", ParsedCommand{Name: "resume", TaskID: "task-1", FromStage: "review"}, false},
		{"resume with rebind", "@bot resume task-1 --from design-review --rebind-models", ParsedCommand{Name: "resume", TaskID: "task-1", FromStage: "design-review", RebindModels: true}, false},
		{"ignore quoted reason and report", `ignore task-1 F-001 --reason "accepted risk for v0.2" --report att-9`,
			ParsedCommand{Name: "ignore", TaskID: "task-1", FindingID: "F-001", Reason: "accepted risk for v0.2", ReportID: "att-9"}, false},
		{"export force", "export task-1 --force", ParsedCommand{Name: "export", TaskID: "task-1", Force: true}, false},
		{"unknown yields help", "rm -rf /", ParsedCommand{Name: "help"}, false},
		{"unclosed quote errors", `ignore task-1 F-001 --reason "unterminated`, ParsedCommand{}, true},
		{"ignore missing reason errors", `ignore task-1 F-001`, ParsedCommand{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCommand(tc.in)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseCommand(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("ParseCommand(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestCommandHandlerWhitelistFailClosed(t *testing.T) {
	svc := &fakeCommandService{
		tasks: []serve.TaskSummary{{TaskID: "t1", TaskStatus: state.TaskWaitingUser}},
	}
	var replies []string
	reply := func(_ context.Context, _, _, text string) error {
		replies = append(replies, text)
		return nil
	}

	// Empty AllowedOpenIDs -> Fail-Closed even for read-only list and write resume.
	h := NewCommandHandler(CommandConfig{}, nil, svc, reply)
	_ = h.HandleMessage(context.Background(), InboundMessage{EventID: "ev-1", OpenID: "ou_me", ChatID: "oc_1", Text: "list"})
	_ = h.HandleMessage(context.Background(), InboundMessage{EventID: "ev-2", OpenID: "ou_me", ChatID: "oc_1", Text: "resume t1"})
	if svc.resumeCalls != 0 {
		t.Fatalf("resume must not run when AllowedOpenIDs is empty")
	}
	if len(replies) != 2 || !strings.Contains(replies[0], "allowed_open_ids") {
		t.Fatalf("expected fail-closed notice, got %v", replies)
	}

	// Non-whitelisted sender or chat rejected.
	replies = nil
	h2 := NewCommandHandler(CommandConfig{
		AllowedOpenIDs: []string{"ou_owner"},
		AllowedChatIDs: []string{"oc_allowed"},
	}, nil, svc, reply)
	_ = h2.HandleMessage(context.Background(), InboundMessage{EventID: "ev-3", OpenID: "ou_stranger", ChatID: "oc_allowed", Text: "resume t1"})
	_ = h2.HandleMessage(context.Background(), InboundMessage{EventID: "ev-4", OpenID: "ou_owner", ChatID: "oc_other", Text: "resume t1"})
	if svc.resumeCalls != 0 {
		t.Fatalf("unauthorized sender/chat must never execute resume")
	}
	if len(replies) != 2 || !strings.Contains(replies[0], "无权限") || !strings.Contains(replies[1], "无权限") {
		t.Fatalf("expected unauthorized replies, got %v", replies)
	}
}

func TestCommandHandlerPersistentEventDedupeAndEndToEndCommands(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "serve-state.json")
	w := serve.NewWatcher(filepath.Join(dir, "runs"), statePath, time.Hour, nil, nil)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	svc := &fakeCommandService{
		tasks: []serve.TaskSummary{{TaskID: "t1", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending, CurrentStage: state.StageReview}},
		detail: serve.TaskDetail{
			TaskID: "t1",
			State:  state.TaskState{TaskID: "t1", TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending, CurrentStage: state.StageReview, ProcessState: state.ProcessIdle},
			ActiveReviews: []serve.ReviewView{{
				Stage:       state.StageReview,
				AttemptID:   "att-9",
				BlockingIDs: []string{"F-001", "F-003"},
				Findings: []serve.FindingView{
					{ID: "F-001", Severity: "HIGH", Disposition: "OPEN", Claim: "bug"},
					{ID: "F-002", Severity: "LOW", Disposition: "OPEN", Claim: "optional"},
					{ID: "F-003", Severity: "HIGH", Disposition: "IGNORED", Claim: "ignored"},
				},
			}},
		},
	}
	var replies []string
	reply := func(_ context.Context, _, _, text string) error {
		replies = append(replies, text)
		return nil
	}

	h := NewCommandHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, reply)

	// Execute ignore, export --force, resume --from, status, list.
	msgs := []InboundMessage{
		{EventID: "ev-ign", OpenID: "ou_owner", ChatID: "oc_1", Text: `@_user_1 ignore t1 F-001 --reason "known risk" --report att-9`},
		{EventID: "ev-exp", OpenID: "ou_owner", ChatID: "oc_1", Text: `export t1 --force`},
		{EventID: "ev-res", OpenID: "ou_owner", ChatID: "oc_1", Text: `resume t1 --from review`},
		{EventID: "ev-st", OpenID: "ou_owner", ChatID: "oc_1", Text: `status t1`},
		{EventID: "ev-ls", OpenID: "ou_owner", ChatID: "oc_1", Text: `list`},
	}
	for _, m := range msgs {
		if err := h.HandleMessage(context.Background(), m); err != nil {
			t.Fatalf("HandleMessage(%s): %v", m.EventID, err)
		}
	}
	if svc.ignoreCalls != 1 || svc.lastIgnore.reason != "known risk" || svc.lastIgnore.reportID != "att-9" {
		t.Fatalf("unexpected ignore dispatch: calls=%d %+v", svc.ignoreCalls, svc.lastIgnore)
	}
	if svc.exportCalls != 1 || !svc.lastExport.force {
		t.Fatalf("unexpected export dispatch: calls=%d %+v", svc.exportCalls, svc.lastExport)
	}
	if svc.resumeCalls != 1 || svc.lastResume.from != "review" {
		t.Fatalf("unexpected resume dispatch: calls=%d %+v", svc.resumeCalls, svc.lastResume)
	}
	if !strings.Contains(replies[3], "F-001") || !strings.Contains(replies[3], "att-9") {
		t.Errorf("status reply missing blocking finding/attempt: %q", replies[3])
	}

	for _, id := range []string{"F-002", "F-003"} {
		if strings.Contains(replies[3], id) {
			t.Errorf("status surfaced non-blocking finding %s: %q", id, replies[3])
		}
	}
	if !strings.Contains(replies[3], "工程验证") || !strings.Contains(replies[3], "等待人工处理（WAITING_USER）") ||
		!strings.Contains(replies[4], "代码评审（review）") ||
		!strings.Contains(commandHelp(), "--report <attempt-id>") {
		t.Fatalf("expected localized status, list, and copyable help: %q", replies)
	}

	// Replaying ev-res (same process AND after reloading serve-state.json) must NOT re-execute resume!
	if err := h.HandleMessage(context.Background(), msgs[2]); err != nil {
		t.Fatalf("replay HandleMessage: %v", err)
	}
	w2 := serve.NewWatcher(filepath.Join(dir, "runs"), statePath, time.Hour, nil, nil)
	if err := w2.LoadCursor(); err != nil {
		t.Fatalf("reload LoadCursor: %v", err)
	}
	h2 := NewCommandHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w2, svc, reply)
	if err := h2.HandleMessage(context.Background(), msgs[2]); err != nil {
		t.Fatalf("post-restart replay HandleMessage: %v", err)
	}
	if svc.resumeCalls != 1 {
		t.Fatalf("duplicate event_id must not re-execute resume, got resumeCalls=%d", svc.resumeCalls)
	}
}

func TestCommandHandlerNewMobileCommands(t *testing.T) {
	dir := t.TempDir()
	w := serve.NewWatcher(filepath.Join(dir, "runs"), filepath.Join(dir, "serve-state.json"), time.Hour, nil, nil)
	svc := &fakeCommandService{
		previewText: "当前设计正文",
		tasks: []serve.TaskSummary{
			{TaskID: "t1", Title: "支持本地提交", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed, CurrentStage: state.StageTest},
		},
		detail: serve.TaskDetail{
			TaskID: "t1",
			State: state.TaskState{
				TaskID: "t1", Title: "支持本地提交", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed, CurrentStage: state.StageTest,
				Models: state.ModelsInfo{
					Dev:    &state.ModelBinding{CLI: "codex", ActualModel: "gpt-5.3-codex"},
					Review: &state.ModelBinding{CLI: "claude", ActualModel: "claude-sonnet-4-6"},
				},
			},
		},
	}
	var replies []string
	h := NewCommandHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, func(_ context.Context, _, _, text string) error {
		replies = append(replies, text)
		return nil
	})

	for _, m := range []InboundMessage{
		{EventID: "ev-diff", OpenID: "ou_owner", ChatID: "oc_1", Text: "@_user_1 fuga diff t1"},
		{EventID: "ev-show", OpenID: "ou_owner", ChatID: "oc_1", Text: "show t1 delivery"},
		{EventID: "ev-logs", OpenID: "ou_owner", ChatID: "oc_1", Text: "show t1 logs"},
		{EventID: "ev-design", OpenID: "ou_owner", ChatID: "oc_1", Text: "show t1 design"},
		{EventID: "ev-fb", OpenID: "ou_owner", ChatID: "oc_1", Text: `feedback t1 "拆分菜单守卫到独立函数"`},
		{EventID: "ev-cancel", OpenID: "ou_owner", ChatID: "oc_1", Text: "cancel t1"},
		{EventID: "ev-commit", OpenID: "ou_owner", ChatID: "oc_1", Text: `commit t1 --message "feat: done"`},
		{EventID: "ev-commit-br", OpenID: "ou_owner", ChatID: "oc_1", Text: `commit t1 --branch fuga/custom`},
		{EventID: "ev-st2", OpenID: "ou_owner", ChatID: "oc_1", Text: "status t1"},
		{EventID: "ev-ls2", OpenID: "ou_owner", ChatID: "oc_1", Text: "list"},
	} {
		if err := h.HandleMessage(context.Background(), m); err != nil {
			t.Fatalf("HandleMessage(%s): %v", m.EventID, err)
		}
	}
	if svc.previewCalls != 1 || svc.lastPreview != "t1" {
		t.Fatalf("unexpected preview calls: %d %+v", svc.previewCalls, svc.lastPreview)
	}
	if svc.cancelCalls != 1 || svc.lastCancel != "t1" {
		t.Fatalf("unexpected cancel calls: %d %q", svc.cancelCalls, svc.lastCancel)
	}
	if svc.commitCalls != 2 || svc.lastCommit.opts.Branch != "fuga/custom" {
		t.Fatalf("unexpected commit calls: %d %+v", svc.commitCalls, svc.lastCommit)
	}
	if svc.feedbackCalls != 1 || svc.lastFeedback.text != "拆分菜单守卫到独立函数" {
		t.Fatalf("unexpected feedback calls: %d %+v", svc.feedbackCalls, svc.lastFeedback)
	}
	for _, reply := range replies[:3] {
		if !strings.Contains(reply, "已停用") || !strings.Contains(reply, "status") {
			t.Errorf("unexpected disabled preview reply: %q", reply)
		}
	}
	if !strings.Contains(replies[3], svc.previewText) {
		t.Errorf("missing current design: %q", replies[3])
	}
	if !strings.Contains(replies[6], "未 push") || !strings.Contains(replies[8], "支持本地提交") ||
		!strings.Contains(replies[8], "codex / gpt-5.3-codex") {
		t.Errorf("unexpected replies: %q", replies)
	}
	if !strings.Contains(replies[9], "支持本地提交（t1）") {
		t.Errorf("list reply missing title: %q", replies[9])
	}
}

func TestCommandHandlerNewAndRepos(t *testing.T) {
	var textReplies []string
	var cardReplies []string
	replyText := func(_ context.Context, _, _, text string) error {
		textReplies = append(textReplies, text)
		return nil
	}
	replyCard := func(_ context.Context, _, _, cardJSON string) error {
		cardReplies = append(cardReplies, cardJSON)
		return nil
	}

	// 1. Empty allowed_repos -> new replies with text guidance, repos says not configured.
	svcEmpty := &fakeCommandService{}
	hEmpty := NewCommandHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, svcEmpty, replyText)
	hEmpty.SetCardReply(replyCard)

	if err := hEmpty.HandleMessage(context.Background(), InboundMessage{EventID: "ev-n1", OpenID: "ou_owner", ChatID: "oc_1", Text: "new"}); err != nil {
		t.Fatalf("HandleMessage(new empty): %v", err)
	}
	if err := hEmpty.HandleMessage(context.Background(), InboundMessage{EventID: "ev-r1", OpenID: "ou_owner", ChatID: "oc_1", Text: "repos"}); err != nil {
		t.Fatalf("HandleMessage(repos empty): %v", err)
	}
	if len(cardReplies) != 0 {
		t.Fatalf("empty allowed_repos must not send create card")
	}
	if len(textReplies) != 2 || !strings.Contains(textReplies[0], "remote.allowed_repos") || !strings.Contains(textReplies[1], "remote.allowed_repos") {
		t.Fatalf("unexpected empty-repos replies: %v", textReplies)
	}

	// 2. Populated allowed_repos -> new & 新建 call replyCard with form JSON; repos lists aliases.
	textReplies = nil
	cardReplies = nil
	svc := &fakeCommandService{aliases: []string{"alpha", "fuga"}}
	h := NewCommandHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, svc, replyText)
	h.SetCardReply(replyCard)

	for i, text := range []string{"new", "新建", "repos"} {
		if err := h.HandleMessage(context.Background(), InboundMessage{
			EventID: "ev-ok-" + string(rune('a'+i)), OpenID: "ou_owner", ChatID: "oc_1", Text: text,
		}); err != nil {
			t.Fatalf("HandleMessage(%q): %v", text, err)
		}
	}
	if len(cardReplies) != 2 {
		t.Fatalf("expected 2 card replies for new/新建, got %d", len(cardReplies))
	}
	if !strings.Contains(cardReplies[0], "fuga_create_form") || !strings.Contains(cardReplies[0], "alpha") {
		t.Errorf("unexpected create form card JSON: %s", cardReplies[0])
	}
	if len(textReplies) != 1 || !strings.Contains(textReplies[0], "- alpha") || !strings.Contains(textReplies[0], "- fuga") {
		t.Errorf("unexpected repos text reply: %v", textReplies)
	}
}
