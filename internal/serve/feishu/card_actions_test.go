package feishu

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"fuga/internal/engine"
	"fuga/internal/serve"
	"fuga/internal/state"
	"fuga/internal/validator"
)

type slowExportCommandService struct {
	fakeCommandService
	exportDelay time.Duration
	exportBlock chan struct{}
	createBlock chan struct{}
}

func (s *slowExportCommandService) Export(taskID string, force bool) (engine.ExportResult, error) {
	if s.exportBlock != nil {
		<-s.exportBlock
	} else if s.exportDelay > 0 {
		time.Sleep(s.exportDelay)
	}
	return s.fakeCommandService.Export(taskID, force)
}

func (s *slowExportCommandService) CreateAndStart(req serve.CreateTaskRequest) (state.TaskState, error) {
	if s.createBlock != nil {
		<-s.createBlock
	}
	return s.fakeCommandService.CreateAndStart(req)
}

func sampleDetail(taskID string, seq int64) serve.TaskDetail {
	return serve.TaskDetail{
		TaskID: taskID,
		State: state.TaskState{
			TaskID:             taskID,
			TaskStatus:         state.TaskWaitingUser,
			QualityStatus:      state.QualityFailed,
			CurrentStage:       state.StageReview,
			ProcessState:       state.ProcessIdle,
			TransitionSeq:      seq,
			CandidateAvailable: true,
			CheckpointSHA:      "abc123",
		},
	}
}

func TestCardActionWhitelistFailClosedAndNoCardLeak(t *testing.T) {
	svc := &fakeCommandService{detail: sampleDetail("t1", 5)}
	act := InboundCardAction{
		EventID:        "ev-unauth",
		OpenMessageID:  "om_1",
		OpenChatID:     "oc_1",
		OperatorOpenID: "ou_stranger",
		Value:          map[string]string{"fuga_action": "resume", "task_id": "t1", "transition_seq": "5"},
	}

	// Empty whitelist -> warning toast, no UpdatedCard, no resume call.
	hEmpty := NewCardActionHandler(CommandConfig{}, nil, svc, CardActionOptions{})
	res := hEmpty.HandleCardAction(context.Background(), act)
	if res.Toast == nil || res.Toast.Type != "warning" || res.UpdatedCard != nil {
		t.Fatalf("empty whitelist unexpected result: %+v", res)
	}
	if svc.resumeCalls != 0 {
		t.Fatalf("resume must not run on empty whitelist")
	}

	// Non-whitelisted operator -> error toast, no UpdatedCard, no resume call.
	hAuth := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}, AllowedChatIDs: []string{"oc_allowed"}}, nil, svc, CardActionOptions{})
	res = hAuth.HandleCardAction(context.Background(), act)
	if res.Toast == nil || res.Toast.Type != "error" || res.UpdatedCard != nil {
		t.Fatalf("unauthorized operator unexpected result: %+v", res)
	}

	// Whitelisted operator in non-whitelisted chat -> error toast, no UpdatedCard.
	act.OperatorOpenID = "ou_owner"
	res = hAuth.HandleCardAction(context.Background(), act)
	if res.Toast == nil || res.Toast.Type != "error" || res.UpdatedCard != nil {
		t.Fatalf("unauthorized chat unexpected result: %+v", res)
	}
	if svc.resumeCalls != 0 {
		t.Fatalf("unauthorized clicks must never trigger resume")
	}
}

func TestCardActionStaleSeqRefusesAndRemovesButtons(t *testing.T) {
	svc := &fakeCommandService{detail: sampleDetail("t1", 9)}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, svc, CardActionOptions{})

	res := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-stale",
		OpenMessageID:  "om_old",
		OpenChatID:     "oc_1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "resume", "task_id": "t1", "transition_seq": "5"},
	})
	if svc.resumeCalls != 0 {
		t.Fatalf("stale card must not execute resume")
	}
	if res.Toast == nil || res.Toast.Type != "warning" || !strings.Contains(res.Toast.Content, "过期") {
		t.Fatalf("expected stale warning toast, got %+v", res.Toast)
	}
	if res.UpdatedCard == nil {
		t.Fatalf("expected UpdatedCard removing buttons on stale click")
	}
	for _, el := range res.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "action" {
			t.Fatalf("stale UpdatedCard must not retain action buttons")
		}
	}
}

func TestCardActionResumeSuccessErrorAndPersistentDedupe(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "serve-state.json")
	w := serve.NewWatcher(filepath.Join(dir, "runs"), statePath, time.Hour, nil, nil)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	svc := &fakeCommandService{detail: sampleDetail("t1", 4)}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{})

	act := InboundCardAction{
		EventID:        "ev-res-1",
		OpenMessageID:  "om_res",
		OpenChatID:     "oc_1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "resume", "task_id": "t1", "transition_seq": "4"},
	}

	res := h.HandleCardAction(context.Background(), act)
	if res.Toast == nil || res.Toast.Type != "success" || res.UpdatedCard == nil {
		t.Fatalf("expected success toast + UpdatedCard, got %+v", res)
	}
	if svc.resumeCalls != 1 {
		t.Fatalf("resumeCalls = %d, want 1", svc.resumeCalls)
	}

	// Replaying same event_id in-process AND after reloading serve-state.json must not re-run.
	dup := h.HandleCardAction(context.Background(), act)
	if dup.Toast == nil || dup.Toast.Type != "info" || svc.resumeCalls != 1 {
		t.Fatalf("in-process dup unexpected: %+v calls=%d", dup, svc.resumeCalls)
	}
	w2 := serve.NewWatcher(filepath.Join(dir, "runs"), statePath, time.Hour, nil, nil)
	if err := w2.LoadCursor(); err != nil {
		t.Fatalf("reload LoadCursor: %v", err)
	}
	h2 := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w2, svc, CardActionOptions{})
	dup2 := h2.HandleCardAction(context.Background(), act)
	if dup2.Toast == nil || dup2.Toast.Type != "info" || svc.resumeCalls != 1 {
		t.Fatalf("post-restart dup unexpected: %+v calls=%d", dup2, svc.resumeCalls)
	}

	// Lock conflict returns error toast without removing buttons.
	svc.resumeErr = errors.New("[TASK_LOCKED] busy")
	resErr := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-res-2",
		OpenMessageID:  "om_res",
		OpenChatID:     "oc_1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "resume", "task_id": "t1", "transition_seq": "4"},
	})
	if resErr.Toast == nil || resErr.Toast.Type != "error" || resErr.UpdatedCard != nil {
		t.Fatalf("lock conflict should return error toast without UpdatedCard: %+v", resErr)
	}
}

func TestCardActionFastAndSlowExportWithPatchFallbackAndShutdown(t *testing.T) {
	// 1. Fast export (--force) completes inside sync window and returns final card synchronously.
	fastSvc := &fakeCommandService{
		detail: sampleDetail("t-fast", 3),
		exportState: state.TaskState{
			TaskID: "t-fast", TransitionSeq: 4, TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityFailed,
			CheckpointSHA: "cp", Evidence: state.EvidenceState{
				Test: &state.TestEvidence{CheckpointSHA: "cp", ExitCode: 1, Consistent: true},
			},
		},
	}
	hFast := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, fastSvc, CardActionOptions{
		ExportSyncWait: 500 * time.Millisecond,
	})
	res := hFast.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-exp-fast",
		OpenMessageID:  "om_fast",
		OpenChatID:     "oc_1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "export", "task_id": "t-fast", "transition_seq": "3", "force": "true"},
	})
	if res.Toast == nil || res.Toast.Type != "success" || res.UpdatedCard == nil {
		t.Fatalf("fast export expected success + UpdatedCard, got %+v", res)
	}
	elements := res.UpdatedCard["elements"].([]map[string]any)
	if body := elements[0]["text"].(map[string]any)["content"].(string); !strings.Contains(body, "验证未通过") || !strings.Contains(body, "序号 4") {
		t.Errorf("export refresh did not use returned verification state: %q", body)
	}
	if !fastSvc.lastExport.force {
		t.Errorf("expected force=true passed to Export")
	}

	// 2. Slow export exceeds sync window -> returns immediate info toast + pending card, then
	// asynchronously calls PatchCard (and falls back to SendText when PatchCard fails), while
	// JobManager.CancelAllAndWait waits for completion.
	block := make(chan struct{})
	slowSvc := &slowExportCommandService{
		fakeCommandService: fakeCommandService{detail: sampleDetail("t-slow", 6)},
		exportBlock:        block,
	}
	jm := serve.NewJobManager()
	var mu sync.Mutex
	var patchedMsgID string
	var fallbackChat, fallbackText string
	doneFallback := make(chan struct{})

	hSlow := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, slowSvc, CardActionOptions{
		ExportSyncWait: 30 * time.Millisecond,
		Tracker:        jm,
		PatchCard: func(_ context.Context, msgID, _ string) error {
			mu.Lock()
			patchedMsgID = msgID
			mu.Unlock()
			return errors.New("patch expired")
		},
		SendText: func(_ context.Context, chatID, text string) error {
			mu.Lock()
			fallbackChat = chatID
			fallbackText = text
			mu.Unlock()
			close(doneFallback)
			return nil
		},
	})

	resSlow := hSlow.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-exp-slow",
		OpenMessageID:  "om_slow",
		OpenChatID:     "oc_slow",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "export", "task_id": "t-slow", "transition_seq": "6", "force": "true"},
	})
	if resSlow.Toast == nil || resSlow.Toast.Type != "info" || resSlow.UpdatedCard == nil {
		t.Fatalf("slow export expected immediate info toast + pending card, got %+v", resSlow)
	}

	// Unblock export and verify graceful shutdown waits for async patch + fallback text.
	close(block)
	if err := jm.CancelAllAndWait(3 * time.Second); err != nil {
		t.Fatalf("CancelAllAndWait: %v", err)
	}
	select {
	case <-doneFallback:
	case <-time.After(2 * time.Second):
		t.Fatalf("fallback text not sent after failed async patch")
	}
	mu.Lock()
	defer mu.Unlock()
	if patchedMsgID != "om_slow" {
		t.Errorf("patchedMsgID = %q, want om_slow", patchedMsgID)
	}
	if fallbackChat != "oc_slow" || !strings.Contains(fallbackText, "导出成功") || !strings.Contains(fallbackText, "质量未通过（FAILED）") {
		t.Errorf("unexpected fallback text: chat=%q text=%q", fallbackChat, fallbackText)
	}
}

func TestHandleSDKCardActionWireMapping(t *testing.T) {
	svc := &fakeCommandService{detail: sampleDetail("t-wire", 2)}
	ch := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, svc, CardActionOptions{})

	ev := &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{EventID: "ev-wire-1"},
		},
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_owner"},
			Context:  &callback.Context{OpenMessageID: "om_w", OpenChatID: "oc_w"},
			Action: &callback.CallBackAction{
				Value: map[string]any{
					"fuga_action":    "resume",
					"task_id":        "t-wire",
					"transition_seq": "2",
				},
			},
		},
	}

	resp := handleSDKCardAction(context.Background(), ch, ev)
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "success" {
		t.Fatalf("unexpected SDK response toast: %+v", resp)
	}
	if resp.Card == nil || resp.Card.Type != "raw" || resp.Card.Data == nil {
		t.Fatalf("expected raw updated card in SDK response: %+v", resp.Card)
	}

	// Verify FormValue extraction from SDK CallBackAction.
	formEv := &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{
			Header: &larkevent.EventHeader{EventID: "ev-wire-form"},
		},
		Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_owner"},
			Context:  &callback.Context{OpenMessageID: "om_f", OpenChatID: "oc_w"},
			Action: &callback.CallBackAction{
				Value: map[string]any{"fuga_action": "create_task"},
				FormValue: map[string]any{
					"repo_alias":   "fuga",
					"mode":         "feature_design",
					"goal":         "wire form value",
					"target_files": "internal/serve/**",
				},
			},
		},
	}
	formResp := handleSDKCardAction(context.Background(), ch, formEv)
	if formResp == nil || formResp.Toast == nil || formResp.Toast.Type != "success" {
		t.Fatalf("expected success for create_task wire mapping, got %+v", formResp)
	}
	if svc.createCalls != 1 || svc.lastCreate.RepoAlias != "fuga" || !svc.lastCreate.EnableDesign ||
		svc.lastCreate.HookEnv["FUGA_TARGET_FILES"] != "internal/serve/**" {
		t.Fatalf("unexpected mapped CreateTaskRequest: calls=%d %+v", svc.createCalls, svc.lastCreate)
	}
}

func TestCardActionCreateTaskValidationSyncAsyncAndAuth(t *testing.T) {
	dir := t.TempDir()
	w := serve.NewWatcher(filepath.Join(dir, "runs"), filepath.Join(dir, "serve-state.json"), time.Hour, nil, nil)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	svc := &fakeCommandService{
		createState: state.TaskState{TaskID: "fuga-20261210-100000", Template: "feature"},
	}

	// 1. Unauthorized user Fail-Closed.
	hAuth := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{
		ConsoleBaseURL: "https://fuga.ts.net",
		ExportSyncWait: 300 * time.Millisecond,
	})
	unauth := hAuth.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ct-unauth",
		OperatorOpenID: "ou_stranger",
		OpenChatID:     "oc_1",
		Value:          map[string]string{"fuga_action": "create_task"},
		FormValue:      map[string]string{"repo_alias": "fuga", "goal": "hack"},
	})
	if unauth.Toast == nil || unauth.Toast.Type != "error" || unauth.UpdatedCard != nil || svc.createCalls != 0 {
		t.Fatalf("unauthorized create_task unexpected: %+v calls=%d", unauth, svc.createCalls)
	}

	// 2. Missing required fields returns warning and MUST NOT claim event_id.
	missing := hAuth.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ct-retry",
		OperatorOpenID: "ou_owner",
		OpenChatID:     "oc_1",
		Value:          map[string]string{"fuga_action": "create_task"},
		FormValue:      map[string]string{"repo_alias": "fuga", "goal": "   "},
	})
	if missing.Toast == nil || missing.Toast.Type != "warning" || missing.UpdatedCard != nil {
		t.Fatalf("missing goal expected warning without card replacement, got %+v", missing)
	}
	if w.HasProcessedEvent("ev-ct-retry") {
		t.Fatalf("missing required fields must not claim event_id")
	}

	// 3. Re-submitting with same event_id after filling required fields succeeds synchronously and replaces card.
	okRes := hAuth.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ct-retry",
		OperatorOpenID: "ou_owner",
		OpenChatID:     "oc_1",
		Value:          map[string]string{"fuga_action": "create_task"},
		FormValue:      map[string]string{"repo_alias": "fuga", "mode": "bug", "goal": "fix crash"},
	})
	if okRes.Toast == nil || okRes.Toast.Type != "success" || okRes.UpdatedCard == nil {
		t.Fatalf("fast create_task expected success + UpdatedCard, got %+v", okRes)
	}
	if svc.createCalls != 1 || svc.lastCreate.Template != "bug" || svc.lastCreate.EnableDesign {
		t.Fatalf("unexpected create call: calls=%d req=%+v", svc.createCalls, svc.lastCreate)
	}
	for _, el := range okRes.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "form" {
			t.Fatalf("result card must remove form container")
		}
	}

	// 4. Slow create_task exceeding syncWait locks card, then PatchCard -> fallback SendText on patch failure.
	block := make(chan struct{})
	slowSvc := &slowExportCommandService{
		fakeCommandService: fakeCommandService{
			createState: state.TaskState{TaskID: "fuga-20261210-100001", Template: "feature"},
		},
		createBlock: block,
	}
	jm := serve.NewJobManager()
	var mu sync.Mutex
	var patchedID, fallbackChat, fallbackText string
	doneFallback := make(chan struct{})
	hSlow := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, slowSvc, CardActionOptions{
		ConsoleBaseURL: "https://fuga.ts.net",
		ExportSyncWait: 30 * time.Millisecond,
		Tracker:        jm,
		PatchCard: func(_ context.Context, msgID, _ string) error {
			mu.Lock()
			patchedID = msgID
			mu.Unlock()
			return errors.New("patch expired")
		},
		SendText: func(_ context.Context, chatID, text string) error {
			mu.Lock()
			fallbackChat = chatID
			fallbackText = text
			mu.Unlock()
			close(doneFallback)
			return nil
		},
	})
	slowRes := hSlow.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ct-slow",
		OpenMessageID:  "om_ct_slow",
		OpenChatID:     "oc_ct_slow",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "create_task"},
		FormValue:      map[string]string{"repo_alias": "fuga", "mode": "feature", "goal": "large clone"},
	})
	if slowRes.Toast == nil || slowRes.Toast.Type != "info" || slowRes.UpdatedCard == nil {
		t.Fatalf("slow create_task expected info toast + pending card, got %+v", slowRes)
	}
	for _, el := range slowRes.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "form" {
			t.Fatalf("pending create_task card must remove form container to prevent duplicate submits")
		}
	}
	close(block)
	if err := jm.CancelAllAndWait(3 * time.Second); err != nil {
		t.Fatalf("CancelAllAndWait: %v", err)
	}
	select {
	case <-doneFallback:
	case <-time.After(2 * time.Second):
		t.Fatalf("fallback text not sent after failed async create_task patch")
	}
	mu.Lock()
	defer mu.Unlock()
	if patchedID != "om_ct_slow" {
		t.Errorf("patchedID = %q, want om_ct_slow", patchedID)
	}
	if fallbackChat != "oc_ct_slow" || !strings.Contains(fallbackText, "fuga-20261210-100001") {
		t.Errorf("unexpected fallback text: chat=%q text=%q", fallbackChat, fallbackText)
	}
}

func TestCardActionIgnoreFormLifecycle(t *testing.T) {
	dir := t.TempDir()
	w := serve.NewWatcher(filepath.Join(dir, "runs"), filepath.Join(dir, "serve-state.json"), time.Hour, nil, nil)
	if err := w.LoadCursor(); err != nil {
		t.Fatalf("LoadCursor: %v", err)
	}

	curSeq := int64(5)
	findings := []serve.FindingView{
		{ID: "F-001", Severity: "HIGH", Disposition: validator.StatusOpen, Claim: "first issue"},
		{ID: "F-002", Severity: "CRITICAL", Disposition: validator.StatusOpen, Claim: "second issue"},
	}

	svc := &fakeCommandService{}
	svc.detailFn = func(taskID string) (serve.TaskDetail, error) {
		d := sampleDetail(taskID, curSeq)
		fCopy := append([]serve.FindingView(nil), findings...)
		d.ActiveReviews = []serve.ReviewView{{
			Stage:       state.StageReview,
			AttemptID:   "att-9",
			BlockingIDs: []string{"F-001", "F-002"},
			Findings:    fCopy,
		}}
		return d, nil
	}
	svc.onIgnore = func(_, _, findingID, _ string) {
		curSeq++
		for i := range findings {
			if findings[i].ID == findingID {
				findings[i].Disposition = validator.StatusIgnored
			}
		}
	}

	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{})

	// 1. Stale transition_seq is rejected and removes buttons & form.
	stale := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ig-stale",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "ignore", "task_id": "t1", "transition_seq": "4"},
		FormValue:      map[string]string{"finding_target": "att-9|F-001", "reason": "false positive"},
	})
	if stale.Toast == nil || stale.Toast.Type != "warning" || svc.ignoreCalls != 0 {
		t.Fatalf("stale ignore unexpected: %+v calls=%d", stale, svc.ignoreCalls)
	}
	for _, el := range stale.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "form" || el["tag"] == "action" {
			t.Fatalf("stale ignore card must remove form and action buttons")
		}
	}

	// 2. Empty reason returns warning and does NOT consume event_id.
	emptyReason := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ig-1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "ignore", "task_id": "t1", "transition_seq": "5"},
		FormValue:      map[string]string{"finding_target": "att-9|F-001", "reason": "   "},
	})
	if emptyReason.Toast == nil || emptyReason.Toast.Type != "warning" || emptyReason.UpdatedCard != nil {
		t.Fatalf("empty reason expected warning without card replacement, got %+v", emptyReason)
	}
	if w.HasProcessedEvent("ev-ig-1") {
		t.Fatalf("empty reason must not claim event_id")
	}

	// 3. Ignoring first of two blocking findings refreshes card with new seq=6 and remaining F-002 form.
	first := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ig-1",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "ignore", "task_id": "t1", "transition_seq": "5"},
		FormValue:      map[string]string{"finding_target": "att-9|F-001", "reason": "verified false positive"},
	})
	if first.Toast == nil || first.Toast.Type != "success" || !strings.Contains(first.Toast.Content, "剩余 1 条") {
		t.Fatalf("first ignore toast unexpected: %+v", first.Toast)
	}
	if svc.ignoreCalls != 1 || svc.lastIgnore.reportID != "att-9" || svc.lastIgnore.findingID != "F-001" {
		t.Fatalf("unexpected ignore call: %+v", svc.lastIgnore)
	}
	var refreshedForm map[string]any
	for _, el := range first.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "form" {
			refreshedForm = el
		}
	}
	if refreshedForm == nil {
		t.Fatalf("expected refreshed ignore form when 1 blocking finding remains")
	}
	formEls := refreshedForm["elements"].([]map[string]any)
	if formEls[0]["initial_option"] != "att-9|F-002" {
		t.Errorf("remaining single finding should pre-select att-9|F-002, got %v", formEls[0]["initial_option"])
	}
	btnVal := formEls[2]["value"].(map[string]string)
	if btnVal["transition_seq"] != "6" {
		t.Errorf("refreshed form transition_seq = %q, want 6", btnVal["transition_seq"])
	}

	// 4. Ignoring the last blocking finding removes the form and retains Resume button with seq=7.
	second := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-ig-2",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "ignore", "task_id": "t1", "transition_seq": "6"},
		FormValue:      map[string]string{"finding_target": "att-9|F-002", "reason": "accepted risk"},
	})
	if second.Toast == nil || second.Toast.Type != "success" || !strings.Contains(second.Toast.Content, "已清空") {
		t.Fatalf("last ignore toast unexpected: %+v", second.Toast)
	}
	var hasForm, hasResume bool
	for _, el := range second.UpdatedCard["elements"].([]map[string]any) {
		if el["tag"] == "form" {
			hasForm = true
		}
		if el["tag"] == "action" {
			for _, a := range el["actions"].([]map[string]any) {
				v := a["value"].(map[string]string)
				if v["fuga_action"] == "resume" && v["transition_seq"] == "7" {
					hasResume = true
				}
			}
		}
	}
	if hasForm {
		t.Errorf("card after clearing all blocking findings must not retain ignore form")
	}
	if !hasResume {
		t.Errorf("card after clearing all blocking findings must retain Resume button with transition_seq=7")
	}
}

func TestCardActionCommitLocalAndCancel(t *testing.T) {
	dir := t.TempDir()
	w := serve.NewWatcher(filepath.Join(dir, "runs"), filepath.Join(dir, "serve-state.json"), time.Hour, nil, nil)
	svc := &fakeCommandService{
		aliases: []string{"fuga"},
		detail: serve.TaskDetail{
			TaskID:    "t-done",
			ActiveJob: true,
			State: state.TaskState{
				TaskID:             "t-done",
				Title:              "完成任务",
				TransitionSeq:      8,
				TaskStatus:         state.TaskCompleted,
				QualityStatus:      state.QualityPassed,
				CurrentStage:       state.StageTest,
				CandidateAvailable: true,
				CheckpointSHA:      "cp1",
			},
		},
	}
	svc.commitRes = engine.CommitResult{
		State: state.TaskState{
			TaskID: "t-done", TransitionSeq: 9, TaskStatus: state.TaskCompleted, QualityStatus: state.QualityPassed,
			CheckpointSHA: "cp1", Evidence: state.EvidenceState{
				Test: &state.TestEvidence{CheckpointSHA: "cp1", Passed: true, Consistent: true, ExecutedConfirmed: true},
			},
		},
		CommitSHA: "abcdef1234567890", Branch: "main", Mode: engine.CommitModeMerge,
	}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{
		TaskChats: w,
	})

	// Create task with new optional fields registers originating chat & message ID.
	createRes := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-create-new",
		OpenMessageID:  "om_create_1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "create_task"},
		FormValue: map[string]string{
			"repo_alias": "fuga",
			"mode":       "feature_design_pause",
			"title":      "新需求标题",
			"goal":       "详细需求",
			"base_ref":   "fuga/prev",
			"test_cmd":   "go test ./...",
		},
	})
	if createRes.Toast == nil || createRes.Toast.Type != "success" {
		t.Fatalf("create failed: %+v", createRes.Toast)
	}
	if svc.lastCreate.Title != "新需求标题" || !svc.lastCreate.PauseAfterDesign || svc.lastCreate.BaseRef != "fuga/prev" || svc.lastCreate.TestCmd != "go test ./..." {
		t.Fatalf("create request missing new fields: %+v", svc.lastCreate)
	}

	// Commit locally (merge mode).
	commitAction := InboundCardAction{
		EventID:        "ev-commit-1",
		OpenMessageID:  "om_done_1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "commit_local", "task_id": "t-done", "transition_seq": "8", "mode": "merge"},
	}
	commitRes := h.HandleCardAction(context.Background(), commitAction)
	if commitRes.Toast == nil || commitRes.Toast.Type != "success" || !strings.Contains(commitRes.Toast.Content, "未 push") {
		t.Fatalf("commit_local toast unexpected: %+v", commitRes.Toast)
	}
	if svc.commitCalls != 1 || svc.lastCommit.opts.NewBranch {
		t.Fatalf("unexpected commit call: %d %+v", svc.commitCalls, svc.lastCommit)
	}

	cardJSON, _ := marshalCard(commitRes.UpdatedCard)
	if strings.Count(cardJSON, "abcdef123456") != 1 || !strings.Contains(cardJSON, `"fuga_action":"export"`) || strings.Contains(cardJSON, `"fuga_action":"commit_local"`) {
		t.Fatalf("invalid delivery receipt %s", cardJSON)
	}
	commitElements := commitRes.UpdatedCard["elements"].([]map[string]any)
	if body := commitElements[0]["text"].(map[string]any)["content"].(string); !strings.Contains(body, "验证通过") || !strings.Contains(body, "序号 9") {
		t.Errorf("commit refresh did not use returned verification state: %q", body)
	}

	commitAction.EventID = "ev-commit-dirty"
	svc.commitErr = &engine.EngineError{Code: engine.CodeCommitTargetDirty}
	dirtyRes := h.HandleCardAction(context.Background(), commitAction)
	if dirtyRes.Toast == nil || dirtyRes.Toast.Type != "error" {
		t.Fatalf("dirty repository should produce an error toast, got %+v", dirtyRes.Toast)
	}
	message := dirtyRes.Toast.Content
	if !strings.Contains(message, "未提交") || !strings.Contains(message, "新建本地分支") {
		t.Fatalf("dirty repository toast should show the cause and branch option, got %q", message)
	}

	// Cancel running task.
	cancelRes := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-cancel-1",
		OpenMessageID:  "om_run_1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "cancel", "task_id": "t-done", "transition_seq": "8"},
	})
	if cancelRes.Toast == nil || cancelRes.Toast.Type != "warning" || svc.cancelCalls != 1 {
		t.Fatalf("cancel action unexpected: toast=%+v calls=%d", cancelRes.Toast, svc.cancelCalls)
	}
}

func TestCardActionPreviewAndDesignFeedback(t *testing.T) {
	dir := t.TempDir()
	w := serve.NewWatcher(filepath.Join(dir, "runs"), filepath.Join(dir, "serve-state.json"), time.Hour, nil, nil)
	svc := &fakeCommandService{
		previewText: strings.Repeat("设计段落内容\n", 500),
		detail: serve.TaskDetail{
			TaskID: "t-des",
			State: state.TaskState{
				TaskID:            "t-des",
				Title:             "设计待确认任务",
				TransitionSeq:     11,
				TaskStatus:        state.TaskWaitingUser,
				QualityStatus:     state.QualityPending,
				CurrentStage:      state.StageDesignReview,
				EnableDesignStage: true,
				PauseAfterDesign:  true,
				CompletedStages:   map[string]bool{state.StageDesign: true, state.StageDesignReview: true},
			},
		},
	}

	cards := make(chan string, 4)
	fallbacks := make(chan string, 4)
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{
		SendCard: func(_ context.Context, chatID, cardJSON string) error {
			if chatID != "oc_mobile" {
				t.Errorf("chatID = %q, want oc_mobile", chatID)
			}
			cards <- cardJSON
			return errors.New("card unavailable")
		},
		SendText: func(_ context.Context, _, text string) error {
			fallbacks <- text
			return nil
		},
	})

	act := InboundCardAction{
		EventID:        "ev-prev-1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "preview", "task_id": "t-des", "transition_seq": "11"},
	}
	for _, kind := range []string{"diff", "delivery", "logs"} {
		act.Value["kind"] = kind
		res := h.HandleCardAction(context.Background(), act)
		if res.Toast == nil || !strings.Contains(res.Toast.Content, "已停用") || res.UpdatedCard != nil {
			t.Fatalf("legacy preview %s must return only a disabled toast: %+v", kind, res)
		}
	}
	if svc.previewCalls != 0 || w.HasProcessedEvent(act.EventID) {
		t.Fatalf("disabled buttons reached the preview path: calls=%d", svc.previewCalls)
	}

	act.Value["kind"] = "design"
	prevRes := h.HandleCardAction(context.Background(), act)
	if prevRes.Toast == nil || prevRes.Toast.Type != "info" || prevRes.UpdatedCard != nil {
		t.Fatalf("preview must keep the original card intact: %+v", prevRes)
	}
	if replay := h.HandleCardAction(context.Background(), act); replay.Toast == nil ||
		!strings.Contains(replay.Toast.Content, "已处理") || !w.HasProcessedEvent(act.EventID) {
		t.Fatalf("design preview replay was not rejected: %+v", replay)
	}

	for page := 1; page <= 2; page++ {
		select {
		case fallback := <-fallbacks:
			if !strings.Contains(<-cards, "设计段落内容") ||
				!strings.Contains(fallback, fmt.Sprintf("第 %d/2 段", page)) ||
				!strings.Contains(fallback, "设计段落内容") {
				t.Fatalf("preview page %d was not sent via card and fallback text", page)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for preview page %d", page)
		}
	}

	if svc.previewCalls != 1 {
		t.Fatalf("design preview was loaded %d times, want once", svc.previewCalls)
	}

	// 2. Empty design feedback warns without claiming event_id or replacing the card.
	emptyFB := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-fb-1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "design_feedback", "task_id": "t-des", "transition_seq": "11"},
		FormValue:      map[string]string{"feedback": "   "},
	})
	if emptyFB.Toast == nil || emptyFB.Toast.Type != "warning" || emptyFB.UpdatedCard != nil || svc.feedbackCalls != 0 {
		t.Fatalf("empty feedback should warn without executing: %+v calls=%d", emptyFB, svc.feedbackCalls)
	}

	// 3. Valid design feedback with same event_id succeeds and resolves the card.
	okFB := h.HandleCardAction(context.Background(), InboundCardAction{
		EventID:        "ev-fb-1",
		OpenChatID:     "oc_mobile",
		OperatorOpenID: "ou_owner",
		Value:          map[string]string{"fuga_action": "design_feedback", "task_id": "t-des", "transition_seq": "11"},
		FormValue:      map[string]string{"feedback": "菜单入口跳过会话白名单校验"},
	})
	if okFB.Toast == nil || okFB.Toast.Type != "success" || okFB.UpdatedCard == nil {
		t.Fatalf("valid feedback failed: %+v", okFB)
	}
	if svc.feedbackCalls != 1 || svc.lastFeedback.text != "菜单入口跳过会话白名单校验" {
		t.Fatalf("unexpected feedback dispatch: calls=%d %+v", svc.feedbackCalls, svc.lastFeedback)
	}
}

func TestAsyncCommitReceiptRequiresDelivery(t *testing.T) {
	act := InboundCardAction{OpenChatID: "oc", OpenMessageID: "om"}
	out := commitLocalOutcome{res: engine.CommitResult{CommitSHA: "sha", State: state.TaskState{TransitionSeq: 7}}}
	for _, tc := range []struct{ patch, text bool }{{true, false}, {false, true}, {false, false}} {
		h := CardActionHandler{
			patchCard: func(context.Context, string, string) error {
				if tc.patch {
					return nil
				}
				return errors.New("failed")
			},
			sendText: func(context.Context, string, string) error {
				if tc.patch {
					t.Fatal("unnecessary text fallback")
				}
				if tc.text {
					return nil
				}
				return errors.New("failed")
			},
		}
		var ack bool
		out.finish = func(seq int64, sha string) { ack = seq == 7 && sha == "sha" }
		out.acknowledge(h.finishAsyncCommitLocal(context.Background(), act, "task", "user", serve.Notification{}, out))
		if ack != (tc.patch || tc.text) {
			t.Fatalf("incorrect receipt for %+v", tc)
		}
	}
}
