package mobile

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/serve"
	"fuga/internal/state"
)

type fakeAdapter struct {
	id      ChannelID
	plat    string
	caps    ChannelCapabilities
	failErr error

	mu      sync.Mutex
	sent    []CardDoc
	updated []CardDoc
	texts   []string
}

func (f *fakeAdapter) ID() ChannelID                     { return f.id }
func (f *fakeAdapter) Platform() string                  { return f.plat }
func (f *fakeAdapter) Capabilities() ChannelCapabilities { return f.caps }
func (f *fakeAdapter) Start(context.Context, InboundSink) error {
	return nil
}
func (f *fakeAdapter) Send(_ context.Context, _ Route, doc CardDoc, _ string) (MessageReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return MessageReceipt{}, f.failErr
	}
	f.sent = append(f.sent, doc)
	return MessageReceipt{MessageID: "msg-" + string(f.id), ChatID: "chat-1"}, nil
}
func (f *fakeAdapter) Update(_ context.Context, _ Route, _ string, doc CardDoc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return f.failErr
	}
	f.updated = append(f.updated, doc)
	return nil
}
func (f *fakeAdapter) SendText(_ context.Context, _ Route, text string, _ string) (MessageReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failErr != nil {
		return MessageReceipt{}, f.failErr
	}
	f.texts = append(f.texts, text)
	return MessageReceipt{MessageID: "txt-1", ChatID: "chat-1"}, nil
}

type memDeduper struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (d *memDeduper) HasProcessedEvent(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.seen[id]
}
func (d *memDeduper) ClaimEvent(id string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen[id] {
		return true, nil
	}
	d.seen[id] = true
	return false, nil
}

type syncTracker struct{}

func (syncTracker) Go(fn func(ctx context.Context)) bool {
	fn(context.Background())
	return true
}

type fakeCommandSvc struct {
	detail       serve.TaskDetail
	tasks        []serve.TaskSummary
	aliases      []string
	resumeCalled int
	commitCalled int
	cancelCalled int
}

func (f *fakeCommandSvc) ListTasks() ([]serve.TaskSummary, error) { return f.tasks, nil }
func (f *fakeCommandSvc) TaskDetail(string) (serve.TaskDetail, error) {
	return f.detail, nil
}
func (f *fakeCommandSvc) TaskDesignPreview(string) (string, error) { return "# Design", nil }
func (f *fakeCommandSvc) AllowedRepoAliases() []string             { return f.aliases }
func (f *fakeCommandSvc) CreateAndStart(serve.CreateTaskRequest) (state.TaskState, error) {
	return f.detail.State, nil
}
func (f *fakeCommandSvc) Cancel(string) error {
	f.cancelCalled++
	return nil
}
func (f *fakeCommandSvc) Ignore(string, string, string, string) (state.TaskState, error) {
	return f.detail.State, nil
}
func (f *fakeCommandSvc) SubmitDecisionAndResume(string, string) error { return nil }
func (f *fakeCommandSvc) SteerAndResume(string, engine.SteerOptions) error {
	return nil
}
func (f *fakeCommandSvc) Export(string, bool) (engine.ExportResult, error) {
	return engine.ExportResult{State: f.detail.State, PatchPath: "candidate.patch"}, nil
}
func (f *fakeCommandSvc) CommitLocal(string, engine.CommitOptions) (engine.CommitResult, error) {
	f.commitCalled++
	st := f.detail.State
	st.TransitionSeq++
	return engine.CommitResult{State: st, Branch: "main", CommitSHA: "abcdef123456"}, nil
}
func (f *fakeCommandSvc) StartResumeWithOptions(string, engine.ResumeOptions) error {
	f.resumeCalled++
	return nil
}

func TestChannelRouterAlertFaultIsolation(t *testing.T) {
	router := NewChannelRouter()
	healthy := &fakeAdapter{
		id: "feishu-1", plat: "feishu",
		caps: ChannelCapabilities{InPlaceUpdate: true},
	}
	failing := &fakeAdapter{
		id: "tg-down", plat: "telegram",
		caps:    ChannelCapabilities{InPlaceUpdate: true},
		failErr: errors.New("network timeout"),
	}
	router.Register(config.ChannelConfig{ID: "feishu-1", Type: "feishu", Enabled: true, DefaultNotify: true, Feishu: &config.FeishuChannelConfig{NotifyChatID: "oc_1"}}, healthy)
	router.Register(config.ChannelConfig{ID: "tg-down", Type: "telegram", Enabled: true, DefaultNotify: true, Telegram: &config.TelegramChannelConfig{NotifyChatID: "123"}}, failing)

	err := router.DispatchAlert(context.Background(), serve.Notification{TaskID: "t1", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed})
	if err == nil {
		t.Fatal("expected joined error from failing channel")
	}
	if len(healthy.sent) != 1 {
		t.Fatalf("healthy channel should still receive alert, got %d", len(healthy.sent))
	}
}

func TestStatelessDoorbellPortalHandoffQuickApproveAndSelfHealing(t *testing.T) {
	router := NewChannelRouter()
	ad := &fakeAdapter{
		id: "fs-1", plat: "feishu",
		caps: ChannelCapabilities{InPlaceUpdate: true, NativeConfirmDialog: false, CallbackTimeout: 5 * time.Second},
	}
	router.Register(config.ChannelConfig{
		ID: "fs-1", Type: "feishu", Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"u1"}},
	}, ad)

	svc := &fakeCommandSvc{
		aliases: []string{"fuga"},
		detail: serve.TaskDetail{
			TaskID:        "t1",
			IsDesignPause: true,
			State: state.TaskState{
				TaskID: "t1", Title: "重构移动端工作台", TaskStatus: state.TaskWaitingUser,
				QualityStatus: state.QualityPending, CurrentStage: state.StageDesignReview,
				EnableDesignStage: true, PauseAfterDesign: true,
				CompletedStages: map[string]bool{state.StageDesign: true, state.StageDesignReview: true},
				Evidence: state.EvidenceState{
					DesignReview: &state.ReviewEvidence{AttemptID: "dr-1", Valid: true, TargetHash: "h1"},
				},
				Hashes:             state.Hashes{DesignMD: "h1"},
				TransitionSeq:      5,
				CandidateAvailable: true,
				CheckpointSHA:      "abc",
			},
		},
	}
	hm := serve.NewHandoffManager("0123456789abcdef-secret", true)
	ctrl := NewInteractionController(ControllerOptions{
		Router:         router,
		Deduper:        &memDeduper{seen: map[string]bool{}},
		Actions:        svc,
		Tracker:        syncTracker{},
		Handoff:        hm,
		ConsoleBaseURL: "https://fuga.tailnet.ts.net",
	})

	// 1. Fail-Closed allowlist rejects unauthorized user.
	unauth := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-unauth",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "intruder"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "approve_design",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "5"},
	})
	if unauth.Toast == nil || unauth.Toast.Type != "error" || svc.resumeCalled != 0 {
		t.Fatalf("expected unauthorized action to fail closed: %+v", unauth)
	}

	// 2. Direct text or menu click dispatches a stateless Portal Card with signed root handoff link.
	if err := ctrl.OnText(context.Background(), InboundTextEvent{
		EventID:   "ev-txt-1",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Text:      "帮我创建一个新任务",
	}); err != nil {
		t.Fatal(err)
	}
	if len(ad.sent) != 1 || ad.sent[0].Kind != CardKindPortal || len(ad.sent[0].Actions) != 1 ||
		!strings.Contains(ad.sent[0].Actions[0].Buttons[0].URL, "/auth/handoff?t=") {
		t.Fatalf("expected portal card with signed handoff URL, got %+v", ad.sent)
	}

	// 3. Stale card self-heals instead of dead-ending (seq 3 != live seq 5).
	staleRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-stale",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "approve_design",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "3"},
	})
	if staleRes.UpdatedDoc == nil || svc.resumeCalled != 0 || staleRes.Toast == nil || !strings.Contains(staleRes.Toast.Content, "#3 → #5") {
		t.Fatalf("stale card should self-heal without executing write: res=%+v resume=%d", staleRes, svc.resumeCalled)
	}

	// 4. Channel without NativeConfirmDialog triggers two-step confirm card first, then executes on confirmed=1.
	confirmRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-approve-1",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "approve_design",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "5"},
	})
	if svc.resumeCalled != 0 || confirmRes.UpdatedDoc == nil || confirmRes.UpdatedDoc.Kind != CardKindConfirm {
		t.Fatalf("expected two-step confirm card: %+v", confirmRes)
	}

	execApprove := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-approve-2",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "approve_design",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "5", "confirmed": "1"},
	})
	if svc.resumeCalled != 1 || execApprove.Toast == nil || execApprove.Toast.Type != "success" {
		t.Fatalf("confirmed approve_design failed: %+v calls=%d", execApprove, svc.resumeCalled)
	}

	// 5. Confirmed commit_merge executes local merge commit cleanly and deduplicates replayed EventID.
	svc.detail.IsDesignPause = false
	svc.detail.State.TaskStatus = state.TaskCompleted
	svc.detail.State.QualityStatus = state.QualityPassed
	svc.detail.State.TransitionSeq = 8
	commitRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-commit-ok",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "commit_merge",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "8", "confirmed": "1"},
	})
	if svc.commitCalled != 1 || commitRes.Toast == nil || commitRes.Toast.Type != "success" {
		t.Fatalf("confirmed commit_merge failed: %+v calls=%d", commitRes, svc.commitCalled)
	}
	dupRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-commit-ok",
		Principal: Principal{ChannelID: "fs-1", Platform: "feishu", UserID: "u1"},
		Route:     Route{ChannelID: "fs-1", ChatID: "c1"},
		Action:    "commit_merge",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "8", "confirmed": "1"},
	})
	if svc.commitCalled != 1 || dupRes.Toast == nil || dupRes.Toast.Type != "info" {
		t.Fatalf("replayed event ID must be deduplicated: %+v calls=%d", dupRes, svc.commitCalled)
	}
}
