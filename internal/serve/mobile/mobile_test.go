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

type memTokenStore struct {
	mu   sync.Mutex
	data map[string]serve.ActionTokenRecord
}

func newMemTokenStore() *memTokenStore {
	return &memTokenStore{data: map[string]serve.ActionTokenRecord{}}
}

func (m *memTokenStore) SaveActionToken(token string, rec serve.ActionTokenRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[token] = rec
	return nil
}

func (m *memTokenStore) LookupActionToken(token string) (serve.ActionTokenRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.data[token]
	return rec, ok
}

func (m *memTokenStore) DeleteActionToken(token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, token)
	return nil
}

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

type fakeCommandSvc struct {
	detail        serve.TaskDetail
	tasks         []serve.TaskSummary
	aliases       []string
	ignoreCalled  int
	resumeCalled  int
	commitCalled  int
	clearBlocking bool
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
func (f *fakeCommandSvc) Cancel(string) error { return nil }
func (f *fakeCommandSvc) Ignore(taskID, reportAttemptID, findingID, reason string) (state.TaskState, error) {
	f.ignoreCalled++
	if f.clearBlocking {
		f.detail.ActiveReviews = nil
		f.detail.State.TransitionSeq++
	}
	return f.detail.State, nil
}
func (f *fakeCommandSvc) SubmitDecisionAndResume(string, string) error { return nil }
func (f *fakeCommandSvc) Export(string, bool) (engine.ExportResult, error) {
	return engine.ExportResult{State: f.detail.State, PatchPath: "candidate.patch"}, nil
}
func (f *fakeCommandSvc) CommitLocal(string, engine.CommitOptions) (engine.CommitResult, error) {
	f.commitCalled++
	return engine.CommitResult{State: f.detail.State, Branch: "main", CommitSHA: "abcdef123456"}, nil
}
func (f *fakeCommandSvc) StartResumeWithOptions(string, engine.ResumeOptions) error {
	f.resumeCalled++
	return nil
}

func TestActionCodecCompactAndTamperProof(t *testing.T) {
	codec := NewActionCodec(newMemTokenStore())

	// Compact nav fits well within Telegram 64B limit.
	nav := codec.Encode("tg", "u1", "c1", ActionPayload{Action: "task_list", Params: map[string]string{"menu_page": "2"}}, 64)
	if len(nav) > 64 || !strings.HasPrefix(nav, "v1|l|") {
		t.Fatalf("unexpected compact nav token: %q", nav)
	}
	got, ok := codec.Resolve("tg", "u1", "c1", nav)
	if !ok || got.Action != "task_list" || got.Params["menu_page"] != "2" {
		t.Fatalf("resolve compact nav = %+v ok=%v", got, ok)
	}

	// Stateful write action produces 18-byte opaque token bound to channel/user/chat.
	tok := codec.Encode("tg", "u1", "c1", ActionPayload{
		Action: "commit_local",
		Params: map[string]string{"task_id": "very-long-task-id-20261215-173000", "transition_seq": "12", "mode": "merge"},
	}, 64)
	if len(tok) != 18 {
		t.Fatalf("opaque token len = %d (%q), want 18", len(tok), tok)
	}
	if _, ok := codec.Resolve("feishu", "u1", "c1", tok); ok {
		t.Fatal("cross-channel token resolution must fail")
	}
	if _, ok := codec.Resolve("tg", "other-user", "c1", tok); ok {
		t.Fatal("cross-user token resolution must fail")
	}
	resolved, ok := codec.Resolve("tg", "u1", "c1", tok)
	if !ok || resolved.Action != "commit_local" || resolved.Params["mode"] != "merge" || resolved.Params["transition_seq"] != "12" {
		t.Fatalf("unexpected resolved payload: %+v ok=%v", resolved, ok)
	}
}

func TestCapabilityAdapterWizardAndTwoStepConfirm(t *testing.T) {
	ca := NewCapabilityAdapter()
	form := FormSpec{
		Name:         "create",
		SubmitLabel:  "创建并启动",
		SubmitAction: ActionPayload{Action: "create_task"},
		Fields: []FormField{
			{Name: "repo_alias", Kind: "select", Label: "目标仓库", Required: true, Options: []SelectOption{{Label: "fuga", Value: "fuga"}}},
			{Name: "goal", Kind: "multiline", Label: "任务目标", Required: true},
			{Name: "base_ref", Kind: "text", Label: "基线", Required: false},
		},
	}

	step1 := ca.StartWizard("tg", "u1", "c1", "m1", form)
	if step1.Kind != CardKindWizard || !strings.Contains(step1.Title, "1/3") {
		t.Fatalf("step1 = %+v", step1)
	}
	step2, _, _, _, ok := ca.ApplyWizardChoice("tg", "u1", "c1", "select", "fuga")
	if !ok || !strings.Contains(step2.Title, "2/3") {
		t.Fatalf("step2 = %+v", step2)
	}
	step3, consumed := ca.ReceiveWizardText("tg", "u1", "c1", "重构移动端交互")
	if !consumed || !strings.Contains(step3.Title, "3/3") {
		t.Fatalf("step3 = %+v consumed=%v", step3, consumed)
	}
	summary, _, _, _, ok := ca.ApplyWizardChoice("tg", "u1", "c1", "skip", "")
	if !ok || !strings.Contains(summary.Title, "确认提交") {
		t.Fatalf("summary = %+v", summary)
	}
	_, submit, vals, cancelled, ok := ca.ApplyWizardChoice("tg", "u1", "c1", "submit", "")
	if !ok || cancelled || submit == nil || submit.Action != "create_task" || vals["repo_alias"] != "fuga" || vals["goal"] != "重构移动端交互" {
		t.Fatalf("submit = %+v vals=%+v", submit, vals)
	}

	// Two-step confirm card check
	noNative := ChannelCapabilities{NativeConfirmDialog: false}
	confirm := &ConfirmSpec{Title: "确认本地合并？", Text: "仅本地提交"}
	if !NeedsTwoStepConfirm(noNative, confirm, map[string]string{}) {
		t.Fatal("expected two-step confirm when NativeConfirmDialog=false")
	}
	card := BuildTwoStepConfirmCard(*confirm, ActionPayload{Action: "commit_local", Params: map[string]string{"task_id": "t1"}}, ActionPayload{Action: "task_open"})
	if card.Kind != CardKindConfirm || card.Actions[0].Buttons[0].Payload.Params["confirmed"] != "1" {
		t.Fatalf("unexpected confirm card: %+v", card)
	}
}

func TestChannelRouterIsolationAndPulseFiltering(t *testing.T) {
	router := NewChannelRouter()
	healthy := &fakeAdapter{
		id: "feishu-1", plat: "feishu",
		caps: ChannelCapabilities{InPlaceUpdate: true},
	}
	nonPatching := &fakeAdapter{
		id: "wecom-bot", plat: "wecom",
		caps: ChannelCapabilities{InPlaceUpdate: false},
	}
	failing := &fakeAdapter{
		id: "tg-down", plat: "telegram",
		caps:    ChannelCapabilities{InPlaceUpdate: true},
		failErr: errors.New("network timeout"),
	}
	router.Register(config.ChannelConfig{ID: "feishu-1", Type: "feishu", Enabled: true, DefaultNotify: true, Feishu: &config.FeishuChannelConfig{NotifyChatID: "oc_1"}}, healthy)
	router.Register(config.ChannelConfig{ID: "wecom-bot", Type: "wecom", Enabled: true, DefaultNotify: true, Telegram: nil, Feishu: nil}, nonPatching)
	router.Register(config.ChannelConfig{ID: "tg-down", Type: "telegram", Enabled: true, DefaultNotify: true, Telegram: &config.TelegramChannelConfig{NotifyChatID: "123"}}, failing)

	// Alert fan-out isolates failing channel so healthy still receives card.
	err := router.DispatchAlert(context.Background(), serve.Notification{TaskID: "t1", TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed})
	if err == nil {
		t.Fatal("expected joined error from failing channel")
	}
	if len(healthy.sent) != 1 {
		t.Fatalf("healthy channel should still receive alert, got %d", len(healthy.sent))
	}

	// Stage pulse updates in-place on patching channel and skips non-patching channel.
	router.DispatchProgress(context.Background(), serve.Notification{
		TaskID: "t1", Event: "stage_pulse", TaskStatus: state.TaskRunning,
		ActivityPulse: &serve.ActivityPulse{Stage: state.StageDev, ElapsedSec: 45, Activity: "正在编辑仓库文件", ToolCalls: 3},
	}, map[string]string{"feishu-1": "om_live"})
	if len(healthy.updated) != 1 || !strings.Contains(healthy.updated[0].PulseLine, "正在编辑仓库文件") {
		t.Fatalf("expected pulse update on healthy patching channel, got %+v", healthy.updated)
	}
	if len(nonPatching.sent) != 0 || len(nonPatching.updated) != 0 {
		t.Fatal("non-patching channel must not receive pulse spam")
	}
}

func TestControllerUXSelfHealingPostIgnoreAndTwoStepConfirm(t *testing.T) {
	router := NewChannelRouter()
	ad := &fakeAdapter{
		id: "tg-1", plat: "telegram",
		caps: ChannelCapabilities{InPlaceUpdate: true, NativeConfirmDialog: false, CallbackTimeout: 5 * time.Second},
	}
	router.Register(config.ChannelConfig{
		ID: "tg-1", Type: "telegram", Enabled: true,
		Allowlist: config.ChannelAllowlist{Users: []string{"u1"}},
	}, ad)

	svc := &fakeCommandSvc{
		aliases: []string{"fuga"},
		clearBlocking: true,
		detail: serve.TaskDetail{
			TaskID: "t1",
			State: state.TaskState{
				TaskID: "t1", Title: "重构移动端", TaskStatus: state.TaskWaitingUser,
				QualityStatus: state.QualityPending, CurrentStage: state.StageReview,
				TransitionSeq: 5, CandidateAvailable: true, CheckpointSHA: "abc",
			},
			ActiveReviews: []serve.ReviewView{{
				Stage: state.StageReview, AttemptID: "att-1", BlockingIDs: []string{"F-1"},
				Findings: []serve.FindingView{{ID: "F-1", Severity: "HIGH", Disposition: "OPEN", Claim: "missing lock"}},
			}},
		},
	}
	ctrl := NewInteractionController(ControllerOptions{
		Router:  router,
		Deduper: &memDeduper{seen: map[string]bool{}},
		Actions: svc,
		Tokens:  newMemTokenStore(),
	})

	// 1. Stale card self-heals instead of dead-ending (seq 3 != live seq 5).
	staleRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-stale",
		Principal: Principal{ChannelID: "tg-1", Platform: "telegram", UserID: "u1"},
		Route:     Route{ChannelID: "tg-1", ChatID: "c1"},
		Action:    "resume",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "3"},
	})
	if staleRes.UpdatedDoc == nil || svc.resumeCalled != 0 || staleRes.Toast == nil || !strings.Contains(staleRes.Toast.Content, "已自动刷新") {
		t.Fatalf("stale card should self-heal without executing write: res=%+v resume=%d", staleRes, svc.resumeCalled)
	}

	// 2. Ignoring last blocking finding with preset reason updates card with immediate Resume CTA.
	ignRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-ignore",
		Principal: Principal{ChannelID: "tg-1", Platform: "telegram", UserID: "u1"},
		Route:     Route{ChannelID: "tg-1", ChatID: "c1"},
		Action:    "ignore",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "5"},
		Form:      map[string]string{"finding_target": "att-1|F-1", "reason_preset": "已人工核实为误报"},
	})
	if svc.ignoreCalled != 1 || ignRes.UpdatedDoc == nil || !strings.Contains(ignRes.UpdatedDoc.Verdict, "全部阻塞项已清零") {
		t.Fatalf("post-ignore UX continuity failed: %+v", ignRes)
	}

	// 3. Commit on channel without NativeConfirmDialog triggers in-place two-step confirmation first.
	svc.detail.State.TaskStatus = state.TaskCompleted
	svc.detail.State.QualityStatus = state.QualityPassed
	confirmRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-commit-1",
		Principal: Principal{ChannelID: "tg-1", Platform: "telegram", UserID: "u1"},
		Route:     Route{ChannelID: "tg-1", ChatID: "c1"},
		Action:    "commit_local",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "6", "mode": "merge"},
	})
	if svc.commitCalled != 0 || confirmRes.UpdatedDoc == nil || confirmRes.UpdatedDoc.Kind != CardKindConfirm {
		t.Fatalf("expected two-step confirm card before commit: res=%+v calls=%d", confirmRes, svc.commitCalled)
	}

	// 4. Confirming executes commit_local.
	execRes := ctrl.OnAction(context.Background(), InboundActionEvent{
		EventID:   "ev-commit-2",
		Principal: Principal{ChannelID: "tg-1", Platform: "telegram", UserID: "u1"},
		Route:     Route{ChannelID: "tg-1", ChatID: "c1"},
		Action:    "commit_local",
		Values:    map[string]string{"task_id": "t1", "transition_seq": "6", "mode": "merge", "confirmed": "1"},
	})
	if svc.commitCalled != 1 || execRes.Toast == nil || execRes.Toast.Type != "success" {
		t.Fatalf("confirmed commit failed: res=%+v calls=%d", execRes, svc.commitCalled)
	}
}
