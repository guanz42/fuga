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
	tasks       []serve.TaskSummary
	detail      serve.TaskDetail
	ignoreCalls int
	exportCalls int
	resumeCalls int
	lastIgnore  struct{ taskID, reportID, findingID, reason string }
	lastExport  struct {
		taskID string
		force  bool
	}
	lastResume struct{ taskID, from string }
	resumeErr  error
	ignoreErr  error
	exportErr  error
}

func (f *fakeCommandService) ListTasks() ([]serve.TaskSummary, error) { return f.tasks, nil }
func (f *fakeCommandService) TaskDetail(taskID string) (serve.TaskDetail, error) {
	return f.detail, nil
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
func (f *fakeCommandService) StartResume(taskID, fromStage string) error {
	f.resumeCalls++
	f.lastResume.taskID = taskID
	f.lastResume.from = fromStage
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
		{"status", "status task-123", ParsedCommand{Name: "status", TaskID: "task-123"}, false},
		{"resume with from", "@bot resume task-1 --from review", ParsedCommand{Name: "resume", TaskID: "task-1", FromStage: "review"}, false},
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
				Stage:     state.StageReview,
				AttemptID: "att-9",
				Findings:  []serve.FindingView{{ID: "F-001", Severity: "HIGH", Disposition: "OPEN", Claim: "bug"}},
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
