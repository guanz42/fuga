package feishu

import (
	"context"
	"errors"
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
)

type slowExportCommandService struct {
	fakeCommandService
	exportDelay time.Duration
	exportBlock chan struct{}
}

func (s *slowExportCommandService) Export(taskID string, force bool) (engine.ExportResult, error) {
	if s.exportBlock != nil {
		<-s.exportBlock
	} else if s.exportDelay > 0 {
		time.Sleep(s.exportDelay)
	}
	return s.fakeCommandService.Export(taskID, force)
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
	fastSvc := &fakeCommandService{detail: sampleDetail("t-fast", 3)}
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
	if fallbackChat != "oc_slow" || !strings.Contains(fallbackText, "导出成功") || !strings.Contains(fallbackText, "FAILED") {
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
}
