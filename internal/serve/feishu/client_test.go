package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"

	"fuga/internal/serve"
	"fuga/internal/state"
)

var _ serve.Notifier = (*CardNotifier)(nil)

func TestBuildCardContentIncludesBlockingAndConsole(t *testing.T) {
	n := serve.Notification{
		TaskID:        "task-abc",
		TransitionSeq: 7,
		Stage:         "review",
		Event:         "stage_blocked",
		TaskStatus:    "WAITING_USER",
		QualityStatus: "PENDING",
		Summary:       "2 blocking findings remain",
		Blocking: []serve.BlockingItem{
			{Stage: "review", FindingID: "F-001", AttemptID: "att-9", Severity: "HIGH", Claim: "nil deref"},
			{Stage: "review", FindingID: "F-002", AttemptID: "att-9", Severity: "CRITICAL", Claim: "sql injection"},
		},
		ConsoleURL: "https://box.tailnet.ts.net/tasks/task-abc",
	}

	content, err := BuildCardContent(n)
	if err != nil {
		t.Fatalf("BuildCardContent: %v", err)
	}
	if !json.Valid([]byte(content)) {
		t.Fatalf("card content is not valid JSON: %s", content)
	}

	var card map[string]any
	if err := json.Unmarshal([]byte(content), &card); err != nil {
		t.Fatalf("unmarshal card: %v", err)
	}

	// Header title must carry the task id and status; template red for WAITING_USER-with-blocking.
	header, ok := card["header"].(map[string]any)
	if !ok {
		t.Fatalf("missing header: %+v", card)
	}
	title := header["title"].(map[string]any)["content"].(string)
	if !strings.Contains(title, "task-abc") || !strings.Contains(title, "等待人工处理") {
		t.Errorf("header title = %q", title)
	}
	if header["template"] != "orange" {
		t.Errorf("header template = %v, want orange (WAITING_USER)", header["template"])
	}

	// Body markdown must include both finding ids, attempt ids, console link.
	elements := card["elements"].([]any)
	body := elements[0].(map[string]any)["text"].(map[string]any)["content"].(string)
	for _, want := range []string{"阻塞项", "质量结论：待验证", "2 blocking findings remain", "F-001", "F-002", "att-9", "nil deref", "sql injection", "https://box.tailnet.ts.net/tasks/task-abc"} {
		if !strings.Contains(body, want) {
			t.Errorf("card body missing %q; body=%q", want, body)
		}
	}
}

func TestBuildCardContentStatusSeverityColors(t *testing.T) {
	cases := map[string]string{
		"FAILED":       "red",
		"COMPLETED":    "green",
		"WAITING_USER": "orange",
		"RUNNING":      "blue",
	}
	for status, want := range cases {
		content, err := BuildCardContent(serve.Notification{TaskID: "t", TaskStatus: status, Event: "x", TransitionSeq: 1})
		if err != nil {
			t.Fatalf("status %s: %v", status, err)
		}
		var card map[string]any
		_ = json.Unmarshal([]byte(content), &card)
		if got := card["header"].(map[string]any)["template"]; got != want {
			t.Errorf("status %s template = %v, want %s", status, got, want)
		}
	}
}

func TestNewCardNotifierValidation(t *testing.T) {
	if _, err := NewCardNotifier("", "secret", "oc_chat"); err == nil {
		t.Errorf("expected error for empty app_id")
	}
	if _, err := NewCardNotifier("app", "", "oc_chat"); err == nil {
		t.Errorf("expected error for empty app_secret")
	}
	dyn, err := NewCardNotifier("app", "secret", "")
	if err != nil {
		t.Fatalf("NewCardNotifier without default notify_chat_id should succeed for dynamic routing: %v", err)
	}
	if err := dyn.Notify(context.Background(), serve.Notification{TaskID: "t1"}); err == nil {
		t.Errorf("expected error when both default notify_chat_id and notification TargetChatID are empty")
	}

	cn, err := NewCardNotifier("app", "secret", "oc_chat")
	if err != nil {
		t.Fatalf("NewCardNotifier: %v", err)
	}
	if cn.Name() != "feishu" {
		t.Errorf("Name() = %q", cn.Name())
	}
	if cn.receiveType != "chat_id" {
		t.Errorf("receiveType = %q, want chat_id for oc_ prefix", cn.receiveType)
	}

	on, err := NewCardNotifier("app", "secret", "ou_user")
	if err != nil {
		t.Fatalf("NewCardNotifier open_id: %v", err)
	}
	if on.receiveType != "open_id" {
		t.Errorf("receiveType = %q, want open_id", on.receiveType)
	}
}

func TestNewLongConnValidation(t *testing.T) {
	if _, err := NewLongConn("", "secret"); err == nil {
		t.Errorf("expected error for empty app_id")
	}
	lc, err := NewLongConn("app", "secret")
	if err != nil {
		t.Fatalf("NewLongConn: %v", err)
	}
	if err := lc.InstallHandler(nil); err == nil {
		t.Errorf("expected InstallHandler(nil) to return an error")
	}
	// Start without installing a handler must error (no network attempted).
	if err := lc.Start(context.Background()); err == nil {
		t.Errorf("expected Start to error when handler not installed")
	}
}

// fakeHTTPClient mocks larkcore.HttpClient by dispatching canned responses on request path,
// letting card delivery be exercised offline.
type fakeHTTPClient struct {
	code          int    // biz code returned by the message-create endpoint
	msg           string // biz msg
	inspectCreate func(*http.Request)
}

func (f *fakeHTTPClient) Do(req *http.Request) (*http.Response, error) {
	body := ""
	status := 200
	switch {
	case strings.Contains(req.URL.Path, "app_access_token") ||
		strings.Contains(req.URL.Path, "tenant_access_token"):
		body = `{"code":0,"msg":"ok","app_access_token":"a-token","tenant_access_token":"t-token","expire":7200}`
	case strings.Contains(req.URL.Path, "/im/v1/messages"):
		if f.inspectCreate != nil {
			f.inspectCreate(req)
		}
		body = `{"code":` + strconv.Itoa(f.code) + `,"msg":"` + f.msg + `","data":{"message_id":"om_x","chat_id":"oc_single"}}`
	default:
		status = 404
		body = `{"code":404,"msg":"not found"}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestCardNotifierOffline(t *testing.T) {
	t.Run("progress tracks the originating conversation", func(t *testing.T) {
		api := &fakeHTTPClient{msg: "ok", inspectCreate: func(req *http.Request) {
			defer req.Body.Close()
			var body struct {
				ReceiveID string `json:"receive_id"`
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if gotType := req.URL.Query().Get("receive_id_type"); gotType != "open_id" || body.ReceiveID != "ou_origin" {
				t.Errorf("recipient = %s (%s), want ou_origin (open_id)", body.ReceiveID, gotType)
			}
		}}
		cn := &CardNotifier{
			client:      newLarkClientWithHTTPClient("app", "secret", api),
			receiveID:   "oc_chat",
			receiveType: receiveIDTypeChatID,
		}
		id, err := cn.SendAndTrack(context.Background(), serve.Notification{
			TaskID:       "t1",
			TargetChatID: "ou_origin",
			DeliveryMode: serve.DeliveryModeProgress,
		})
		if err != nil || id != "om_x" {
			t.Fatalf("SendAndTrack = %q, %v, want om_x and no error", id, err)
		}
	})

	t.Run("non-zero business code", func(t *testing.T) {
		cn := &CardNotifier{
			client:      lark.NewClient("app", "secret", lark.WithHttpClient(&fakeHTTPClient{code: 99991663, msg: "invalid receive_id"})),
			receiveID:   "oc_bad",
			receiveType: receiveIDTypeChatID,
		}
		err := cn.Notify(context.Background(), serve.Notification{TaskID: "t1", Event: "x", TransitionSeq: 1})
		if err == nil {
			t.Fatalf("expected error on non-zero business code")
		}
		if !strings.Contains(err.Error(), "99991663") {
			t.Errorf("error should carry the business code: %v", err)
		}
	})
}

// TestLongConnStartReturnsOnCancel verifies Start does not hang when ctx is already cancelled,
// guarding against the oapi-sdk-go v3.3.0 `select {}` in ws.Client.Start (graceful shutdown).
func TestLongConnStartReturnsOnCancel(t *testing.T) {
	lc, err := NewLongConn("app", "secret")
	if err != nil {
		t.Fatalf("NewLongConn: %v", err)
	}
	disp := dispatcher.NewEventDispatcher("", "")
	if err := lc.InstallHandler(disp); err != nil {
		t.Fatalf("InstallHandler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	done := make(chan error, 1)
	go func() { done <- lc.Start(ctx) }()
	select {
	case <-done:
		// returned promptly — good
	case <-time.After(3 * time.Second):
		t.Fatalf("LongConn.Start did not return after ctx cancellation (would hang graceful shutdown)")
	}
}

func TestBuildCardContentActionButtonsMatrix(t *testing.T) {
	extractActions := func(t *testing.T, content string) []map[string]any {
		t.Helper()
		var card map[string]any
		if err := json.Unmarshal([]byte(content), &card); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		var out []map[string]any
		for _, rawEl := range card["elements"].([]any) {
			el := rawEl.(map[string]any)
			if el["tag"] == "action" {
				for _, a := range el["actions"].([]any) {
					out = append(out, a.(map[string]any))
				}
			}
		}
		return out
	}

	t.Run("WAITING_USER keeps force export behind more", func(t *testing.T) {
		c, err := BuildCardContent(serve.Notification{
			TaskID: "t-1", TransitionSeq: 7, TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityFailed,
			CandidateAvailable: true, VerificationConclusion: serve.VerificationFailed,
		})
		if err != nil {
			t.Fatalf("BuildCardContent: %v", err)
		}
		if verification, action := strings.Index(c, "验证未通过"), strings.Index(c, "更多操作"); verification < 0 ||
			action < verification || !strings.Contains(c, "运行 Fuga 的主机") {
			t.Fatalf("force export card missing conclusions or local evidence hint before its actions: %s", c)
		}
		acts := extractActions(t, c)
		if len(acts) != 2 {
			t.Fatalf("expected 2 buttons, got %d: %+v", len(acts), acts)
		}
		v0 := acts[0]["value"].(map[string]any)
		if v0["fuga_action"] != "resume" || v0["task_id"] != "t-1" || v0["transition_seq"] != "7" {
			t.Errorf("unexpected resume value: %+v", v0)
		}
		v1 := acts[1]["value"].(map[string]any)
		if v1["fuga_action"] != "task_more" || strings.Contains(c, "强制导出") {
			t.Fatalf("advanced export exposed on alert: %s", c)
		}
	})

	t.Run("COMPLETED with accepted risk shows local commit, branch, and non-force Export", func(t *testing.T) {
		c, err := BuildCardContent(serve.Notification{
			TaskID: "t-2", TaskTitle: "优化通知卡片", TransitionSeq: 9,
			TaskStatus: state.TaskCompleted, QualityStatus: state.QualityAcceptedWithRisks,
			CandidateAvailable: true, VerificationConclusion: serve.VerificationPassed,
		})
		if err != nil {
			t.Fatalf("BuildCardContent: %v", err)
		}
		acts := extractActions(t, c)
		if len(acts) != 4 {
			t.Fatalf("expected 4 buttons (commit, branch, export, more), got %d: %+v", len(acts), acts)
		}
		v0 := acts[0]["value"].(map[string]any)
		if v0["fuga_action"] != "commit_local" || v0["mode"] != "merge" || acts[0]["confirm"] == nil {
			t.Errorf("unexpected local commit button: %+v", acts[0])
		}
		v1 := acts[1]["value"].(map[string]any)
		if v1["fuga_action"] != "commit_local" || v1["mode"] != "branch" || acts[1]["confirm"] == nil {
			t.Errorf("unexpected local branch button: %+v", acts[1])
		}
		v2 := acts[2]["value"].(map[string]any)
		if v2["fuga_action"] != "export" || v2["force"] != "false" || acts[2]["confirm"] != nil {
			t.Errorf("unexpected normal export button: %+v", acts[2])
		}
		if !strings.Contains(c, "优化通知卡片 · 已完成") || !strings.Contains(c, "验证通过") ||
			!strings.Contains(c, "接受风险") || !strings.Contains(c, "运行 Fuga 的主机") {
			t.Errorf("card missing title, conclusions, or local evidence hint: %s", c)
		}
	})

	t.Run("awaiting_design_confirmation renders summary, preview, view-design button, and feedback form", func(t *testing.T) {
		c, err := BuildCardContent(serve.Notification{
			TaskID: "t-des", TaskTitle: "菜单推送设计", TransitionSeq: 11,
			Stage: state.StageDesignReview, Event: "awaiting_design_confirmation",
			TaskStatus: state.TaskWaitingUser, QualityStatus: state.QualityPending,
			IsDesignConfirm: true, DesignReviewSummary: "设计通过（非阻塞建议：中 2）", DesignPreview: "# 菜单设计\n正文概要",
		})
		if err != nil {
			t.Fatalf("BuildCardContent: %v", err)
		}
		acts := extractActions(t, c)
		if len(acts) != 3 {
			t.Fatalf("expected 3 buttons (confirm-resume + view-design + more), got %d: %+v", len(acts), acts)
		}
		if acts[0]["text"].(map[string]any)["content"] != "确认设计并进入开发" {
			t.Errorf("expected confirm design button text, got %+v", acts[0]["text"])
		}
		v1 := acts[1]["value"].(map[string]any)
		if v1["fuga_action"] != "preview" || v1["kind"] != "design" {
			t.Errorf("expected design preview button, got %+v", v1)
		}
		if !strings.Contains(c, "设计通过") || !strings.Contains(c, "菜单设计") || !strings.Contains(c, "fuga_design_feedback_form") {
			t.Errorf("design confirmation card missing summary/preview/feedback form: %s", c)
		}
	})

	t.Run("RUNNING shows Cancel button only when CanCancel is true", func(t *testing.T) {
		c, err := BuildCardContent(serve.Notification{
			TaskID: "t-3", TransitionSeq: 3, TaskStatus: "RUNNING", CandidateAvailable: true, CanCancel: false,
		})
		if err != nil {
			t.Fatalf("BuildCardContent: %v", err)
		}
		if acts := extractActions(t, c); len(acts) != 0 {
			t.Fatalf("RUNNING card without CanCancel must not render buttons, got %+v", acts)
		}
		cCancel, err := BuildProgressCardContent(serve.Notification{
			TaskID: "t-3", TaskTitle: "运行中任务", TransitionSeq: 3, Stage: state.StageDev,
			TaskStatus: "RUNNING", CanCancel: true,
			StageExecutor: "开发 Agent（codex / gpt-5.3-codex）",
			DevModel:      "codex / gpt-5.3-codex",
			ReviewModel:   "claude / claude-sonnet-4-6",
			StageTimeline: []serve.StageTimelineItem{
				{Stage: state.StageDev, Status: "running", Executor: "codex / gpt-5.3-codex"},
				{Stage: state.StageReview, Status: "pending", Executor: "claude / claude-sonnet-4-6"},
			},
		})
		if err != nil {
			t.Fatalf("BuildProgressCardContent: %v", err)
		}
		acts := extractActions(t, cCancel)
		if len(acts) != 1 || acts[0]["value"].(map[string]any)["fuga_action"] != "cancel" || acts[0]["confirm"] == nil {
			t.Fatalf("expected Cancel button with confirm on managed RUNNING progress card, got %+v", acts)
		}
		if !strings.Contains(cCancel, "codex / gpt-5.3-codex") || !strings.Contains(cCancel, "claude / claude-sonnet-4-6") {
			t.Errorf("progress card should render executing agent and model info: %s", cCancel)
		}
	})

	t.Run("resolved card removes action buttons and adds note", func(t *testing.T) {
		c, err := BuildResolvedCardContent(serve.Notification{
			TaskID: "t-4", TransitionSeq: 5, TaskStatus: "WAITING_USER", CandidateAvailable: true,
		}, "卡片已过期")
		if err != nil {
			t.Fatalf("BuildResolvedCardContent: %v", err)
		}
		if acts := extractActions(t, c); len(acts) != 0 {
			t.Fatalf("resolved card must not include action buttons, got %+v", acts)
		}
		if !strings.Contains(c, "卡片已过期") {
			t.Errorf("resolved card missing note: %s", c)
		}
	})
}

func TestBuildCreateTaskCardFormStructure(t *testing.T) {
	t.Run("single alias pre-selects initial_option", func(t *testing.T) {
		raw, err := BuildCreateTaskCard([]string{"fuga"})
		if err != nil {
			t.Fatalf("BuildCreateTaskCard: %v", err)
		}
		var card map[string]any
		if err := json.Unmarshal([]byte(raw), &card); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		elements := card["elements"].([]any)
		if len(elements) != 1 {
			t.Fatalf("expected 1 root form element, got %d", len(elements))
		}
		form := elements[0].(map[string]any)
		if form["tag"] != "form" || form["name"] != "fuga_create_form" {
			t.Fatalf("unexpected form container: %+v", form)
		}
		formEls := form["elements"].([]any)
		byName := map[string]map[string]any{}
		for _, rawEl := range formEls {
			el := rawEl.(map[string]any)
			if name, ok := el["name"].(string); ok {
				byName[name] = el
			}
		}
		for _, want := range []string{"repo_alias", "mode", "title", "goal", "base_ref", "test_cmd", "target_files", "submit_create"} {
			if _, ok := byName[want]; !ok {
				t.Errorf("create form missing field %q", want)
			}
		}
		if byName["repo_alias"]["initial_option"] != "fuga" {
			t.Errorf("single alias should set initial_option=fuga, got %v", byName["repo_alias"]["initial_option"])
		}
		if byName["mode"]["initial_option"] != "feature" {
			t.Errorf("mode initial_option = %v, want feature", byName["mode"]["initial_option"])
		}
		for _, option := range byName["mode"]["options"].([]any) {
			entry := option.(map[string]any)
			want := map[string]string{
				"feature":              "功能开发",
				"feature_design":       "功能开发（含设计评审）",
				"feature_design_pause": "功能开发（设计评审后暂停确认）",
				"bug":                  "缺陷修复",
			}
			if entry["text"].(map[string]any)["content"] != want[entry["value"].(string)] {
				t.Errorf("unexpected mode option: %+v", entry)
			}
		}
		btn := byName["submit_create"]
		if btn["action_type"] != "form_submit" {
			t.Errorf("submit button action_type = %v, want form_submit", btn["action_type"])
		}
		val := btn["value"].(map[string]any)
		if val["fuga_action"] != "create_task" {
			t.Errorf("submit button value = %+v, want fuga_action=create_task", val)
		}
	})

	t.Run("multiple aliases omit initial_option", func(t *testing.T) {
		raw, err := BuildCreateTaskCard([]string{"alpha", "beta"})
		if err != nil {
			t.Fatalf("BuildCreateTaskCard: %v", err)
		}
		var card map[string]any
		_ = json.Unmarshal([]byte(raw), &card)
		form := card["elements"].([]any)[0].(map[string]any)
		repoSel := form["elements"].([]any)[0].(map[string]any)
		if _, hasInit := repoSel["initial_option"]; hasInit {
			t.Errorf("multiple aliases should not pre-select initial_option, got %v", repoSel["initial_option"])
		}
		opts := repoSel["options"].([]any)
		if len(opts) != 2 {
			t.Fatalf("expected 2 repo options, got %d", len(opts))
		}
	})
}

func TestBuildCardObjectIgnoreBlockingForm(t *testing.T) {
	findForm := func(card map[string]any) map[string]any {
		raw, _ := json.Marshal(card)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		for _, rawEl := range decoded["elements"].([]any) {
			el := rawEl.(map[string]any)
			if el["tag"] == "form" {
				return el
			}
		}
		return nil
	}

	t.Run("single blocking item renders fuga_ignore_form with initial_option", func(t *testing.T) {
		n := serve.Notification{
			TaskID:        "t-blk",
			TransitionSeq: 12,
			TaskStatus:    "WAITING_USER",
			Blocking: []serve.BlockingItem{
				{AttemptID: "att-3", FindingID: "F-001", Severity: "HIGH", Claim: strings.Repeat("长文本", 20)},
			},
		}
		form := findForm(BuildCardObject(n, ""))
		if form == nil || form["name"] != "fuga_ignore_form" {
			t.Fatalf("expected fuga_ignore_form, got %+v", form)
		}
		els := form["elements"].([]any)
		sel := els[0].(map[string]any)
		if sel["name"] != "finding_target" || sel["initial_option"] != "att-3|F-001" {
			t.Errorf("unexpected finding_target select: %+v", sel)
		}
		opt := sel["options"].([]any)[0].(map[string]any)
		if opt["value"] != "att-3|F-001" {
			t.Errorf("unexpected option value: %+v", opt)
		}
		label := opt["text"].(map[string]any)["content"].(string)
		if !strings.Contains(label, "F-001（att-3）") || !strings.HasSuffix(label, "…") {
			t.Errorf("expected finding, report attempt, and truncated claim, got %q", label)
		}
		btn := els[2].(map[string]any)
		val := btn["value"].(map[string]any)
		if btn["action_type"] != "form_submit" || val["fuga_action"] != "ignore" || val["task_id"] != "t-blk" || val["transition_seq"] != "12" {
			t.Errorf("unexpected ignore submit button: %+v", btn)
		}
	})

	t.Run("multiple blocking items omit initial_option", func(t *testing.T) {
		n := serve.Notification{
			TaskID:        "t-blk2",
			TransitionSeq: 4,
			TaskStatus:    "WAITING_USER",
			Blocking: []serve.BlockingItem{
				{AttemptID: "att-1", FindingID: "F-001", Severity: "HIGH", Claim: "first"},
				{AttemptID: "att-1", FindingID: "F-002", Severity: "CRITICAL", Claim: "second"},
			},
		}
		form := findForm(BuildCardObject(n, ""))
		if form == nil {
			t.Fatalf("expected fuga_ignore_form")
		}
		sel := form["elements"].([]any)[0].(map[string]any)
		if _, hasInit := sel["initial_option"]; hasInit {
			t.Errorf("multiple blocking items should omit initial_option")
		}
	})

	t.Run("no blocking items, RUNNING, or non-empty actionNote omit form", func(t *testing.T) {
		if f := findForm(BuildCardObject(serve.Notification{TaskID: "t1", TaskStatus: "WAITING_USER"}, "")); f != nil {
			t.Errorf("card without blocking items should not render form: %+v", f)
		}
		withBlocking := serve.Notification{
			TaskID:     "t1",
			TaskStatus: "WAITING_USER",
			Blocking:   []serve.BlockingItem{{AttemptID: "a1", FindingID: "F-1", Severity: "HIGH", Claim: "x"}},
		}
		if f := findForm(BuildCardObject(withBlocking, "操作已完成")); f != nil {
			t.Errorf("resolved card with actionNote must not render form: %+v", f)
		}
		withBlocking.TaskStatus = "RUNNING"
		if f := findForm(BuildCardObject(withBlocking, "")); f != nil {
			t.Errorf("RUNNING card must not render ignore form: %+v", f)
		}
	})
}

func TestCardDiagnosticAndSummary(t *testing.T) {
	tests := []struct {
		name string
		n    serve.Notification
		want string
	}{
		{
			name: "non-verification mismatch",
			n: serve.Notification{Event: "workspace_dirty", Stage: state.StageReview,
				ReasonCode: state.ReasonWorkspaceCheckpointMismatch},
			want: "工作区与检查点不一致",
		},
		{
			name: "known verification reason",
			n: serve.Notification{Event: "verification_failed", Stage: state.StageTest,
				ReasonCode: state.ReasonVerificationExecutionUnconfirmed},
			want: "未能确认有测试实际执行",
		},
		{
			name: "legacy verification failure",
			n:    serve.Notification{Event: "verification_failed", VerificationHistorical: true},
			want: "工程验证未满足通过条件",
		},
		{
			name: "unknown verification reason",
			n:    serve.Notification{Event: "stage_blocked", Stage: state.StageTest, ReasonCode: "future_reason"},
			want: "工程验证状态已更新",
		},
		{
			name: "non-verification unknown reason",
			n:    serve.Notification{Event: "stage_blocked", Stage: state.StageDev, ReasonCode: "future_reason"},
		},
	}
	renderers := map[string]func(serve.Notification, string) map[string]any{
		"progress": BuildProgressCardObject,
		"alert":    BuildCardObject,
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.n.Summary = "diff <workspace>" + strings.Repeat("长", 400) + "OUTSIDE_LIMIT"
			isVerif := tt.n.IsVerificationEvent()
			for mode, render := range renderers {
				card := render(tt.n, "")
				elements := card["elements"].([]map[string]any)
				body := elements[0]["text"].(map[string]any)["content"].(string)
				if !strings.Contains(body, tt.want) {
					t.Errorf("%s missing expected diagnosis %q: %q", mode, tt.want, body)
				}
				if isVerif {
					// ADR-007: verification events render only the fixed diagnosis and omit raw Summary.
					if strings.Contains(body, "diff") || strings.Contains(body, "workspace") || strings.Contains(body, "OUTSIDE_LIMIT") || strings.Contains(body, "详情：") {
						t.Errorf("%s leaked raw summary on verification event: %q", mode, body)
					}
				} else {
					// ADR-006: non-verification events retain a bounded, escaped Summary excerpt.
					if !strings.Contains(body, `diff \<workspace\>`) || strings.Contains(body, "OUTSIDE_LIMIT") || strings.Count(body, "diff ") != 1 {
						t.Errorf("%s did not render bounded excerpt for non-verification event: %q", mode, body)
					}
				}
				if tt.n.VerificationHistorical && !strings.Contains(body, "暂无该事件的验证结论") {
					t.Errorf("%s missing the historical fallback: %q", mode, body)
				}
			}
		})
	}
}
