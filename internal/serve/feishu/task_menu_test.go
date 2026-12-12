package feishu

import (
	"context"
	"strings"
	"testing"
	"time"

	"fuga/internal/serve"
	"fuga/internal/state"
)

func TestTaskMenuPagesAndLoadsFreshDetail(t *testing.T) {
	detail := sampleDetail("t7", 23)
	detail.State.TaskStatus = state.TaskCompleted
	detail.State.QualityStatus = state.QualityPassed
	detail.State.Title = "当前任务标题"
	detail.State.ActiveDesignPath = "v1/design.md"
	svc := &fakeCommandService{detail: detail, tasks: []serve.TaskSummary{
		{TaskID: "t1"}, {TaskID: "t2"}, {TaskID: "t3"}, {TaskID: "t4"},
		{TaskID: "t5"}, {TaskID: "t6"}, {
			TaskID: "t7", Title: "列表时的标题", TaskStatus: state.TaskCompleted,
			CurrentStage: state.StageTest, QualityStatus: state.QualityPassed,
		},
	}}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, nil, svc, CardActionOptions{})
	ctx := context.Background()
	act := InboundCardAction{OperatorOpenID: "ou_owner", Value: map[string]string{
		"fuga_action": "task_list", "menu_page": "1",
	}}
	list := h.HandleCardAction(ctx, act)
	listJSON, err := marshalCard(list.UpdatedCard)
	if err != nil || !strings.Contains(listJSON, "上一页") || !strings.Contains(listJSON, `"task_id":"t7"`) ||
		strings.Contains(listJSON, `"task_id":"t1"`) || strings.Contains(listJSON, "下一页") {
		t.Fatalf("unexpected second page: %s (%v)", listJSON, err)
	}
	if !strings.Contains(listJSON, "工程验证") || !strings.Contains(listJSON, "通过") {
		t.Fatalf("task list missing stage or quality: %s", listJSON)
	}
	act.Value["fuga_action"] = "task_open"
	act.Value["task_id"] = "t7"
	opened := h.HandleCardAction(ctx, act)
	cardJSON, err := marshalCard(opened.UpdatedCard)
	if err != nil || !strings.Contains(cardJSON, "当前任务标题") ||
		!strings.Contains(cardJSON, `"transition_seq":"23"`) {
		t.Fatalf("task card did not show fresh detail: %s (%v)", cardJSON, err)
	}
	if !strings.Contains(cardJSON, `"kind":"design"`) || !strings.Contains(cardJSON, "工程验证") {
		t.Fatalf("task card missing design preview or verification: %s", cardJSON)
	}
	for _, kind := range []string{"diff", "delivery", "logs"} {
		if strings.Contains(cardJSON, `"kind":"`+kind+`"`) {
			t.Errorf("task card exposes obsolete preview %s", kind)
		}
	}
	for _, action := range []string{"task_more", "export", "commit_local"} {
		if !strings.Contains(cardJSON, `"fuga_action":"`+action+`"`) {
			t.Errorf("task card missing action %s", action)
		}
	}
	if strings.Contains(cardJSON, `"tag":"form"`) || strings.Contains(cardJSON, `"fuga_action":"resume"`) || strings.Count(cardJSON, `"confirm":`) != 2 {
		t.Fatalf("completed task should show only primary delivery actions: %s", cardJSON)
	}
	act.Value["fuga_action"] = "task_more"
	more, _ := marshalCard(h.HandleCardAction(ctx, act).UpdatedCard)
	if !strings.Contains(more, "fuga_task_commit") || !strings.Contains(more, `"menu_page":"1"`) || strings.Contains(more, "design_feedback") {
		t.Fatalf("unexpected advanced options %s", more)
	}
	svc.detail.State.TaskStatus = state.TaskWaitingUser
	svc.detail.State.PauseAfterDesign = true
	svc.detail.State.CompletedStages = map[string]bool{state.StageDesignReview: true}
	h.discussion = &serve.DiscussionService{}
	more, _ = marshalCard(h.HandleCardAction(ctx, act).UpdatedCard)
	if !strings.Contains(more, "rebind_models") || strings.Contains(more, "fuga_task_commit") {
		t.Fatalf("wrong recovery controls %s", more)
	}
	act.Value["fuga_action"] = "task_open"
	paused, _ := marshalCard(h.HandleCardAction(ctx, act).UpdatedCard)
	if !strings.Contains(paused, "design_chat_start") || strings.Contains(paused, `"tag":"form"`) || strings.Contains(paused, "commit_local") {
		t.Fatalf("unexpected design review controls %s", paused)
	}
}

func TestTaskMenuFormsValidateAndDispatchOptions(t *testing.T) {
	w := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	svc := &fakeCommandService{detail: sampleDetail("t1", 7)}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, svc, CardActionOptions{})
	ctx := context.Background()
	act := InboundCardAction{
		EventID: "ev-resume", OperatorOpenID: "ou_owner",
		Value: map[string]string{
			"fuga_action": "resume", "task_id": "t1", "transition_seq": "7", "menu_page": "1",
		},
		FormValue: map[string]string{"from_stage": "unknown", "rebind_models": "true"},
	}
	res := h.HandleCardAction(ctx, act)
	if res.Toast == nil || res.Toast.Type != "warning" || svc.resumeCalls != 0 || w.HasProcessedEvent(act.EventID) {
		t.Fatalf("invalid stage should allow retry without resuming: %+v", res)
	}
	act.FormValue["from_stage"] = state.StageReview
	res = h.HandleCardAction(ctx, act)
	if res.Toast == nil || res.Toast.Type != "success" || svc.resumeCalls != 1 ||
		svc.lastResume.from != state.StageReview || !svc.lastResume.rebind {
		t.Fatalf("resume form options were not forwarded: %+v / %+v", res, svc.lastResume)
	}
	cardJSON, _ := marshalCard(res.UpdatedCard)
	if !strings.Contains(cardJSON, `"menu_page":"1"`) || !strings.Contains(cardJSON, `"fuga_action":"task_list"`) {
		t.Fatalf("action result lost list navigation: %s", cardJSON)
	}
	act.EventID = "ev-commit"
	act.Value["fuga_action"] = "commit_local"
	act.FormValue = map[string]string{"mode": "merge", "branch": "fuga/custom", "message": "feat: deliver"}
	res = h.HandleCardAction(ctx, act)
	if res.Toast == nil || res.Toast.Type != "warning" || svc.commitCalls != 0 || w.HasProcessedEvent(act.EventID) {
		t.Fatalf("merge form with a branch should allow correction: %+v", res)
	}
	act.FormValue["mode"] = "branch"
	res = h.HandleCardAction(ctx, act)
	if res.Toast == nil || res.Toast.Type != "success" || svc.commitCalls != 1 ||
		!svc.lastCommit.opts.NewBranch || svc.lastCommit.opts.Branch != "fuga/custom" ||
		svc.lastCommit.opts.Message != "feat: deliver" {
		t.Fatalf("commit form options were not forwarded: %+v / %+v", res, svc.lastCommit)
	}
}

func TestBlockingAlertAndDetailExposeSamePrimaryAction(t *testing.T) {
	detail := sampleDetail("t1", 8)
	n := serve.Notification{TaskID: "t1", TaskStatus: state.TaskWaitingUser, TransitionSeq: 8, CandidateAvailable: true,
		Blocking: []serve.BlockingItem{{AttemptID: "a", FindingID: "f"}}}
	for _, card := range []map[string]any{BuildCardObject(n, ""), buildTaskMenuCard(detail, n, 2, false)} {
		body, _ := marshalCard(card)
		if !strings.Contains(body, "fuga_ignore_form") || !strings.Contains(body, "task_more") || strings.Contains(body, `"fuga_action":"resume"`) || strings.Contains(body, `"fuga_action":"export"`) {
			t.Fatal(body)
		}
	}
	more, _ := marshalCard(buildTaskMenuCard(detail, n, 2, true))
	if !strings.Contains(more, `"force":"true"`) || !strings.Contains(more, "rebind_models") || strings.Contains(more, "fuga_ignore_form") {
		t.Fatal(more)
	}
}
