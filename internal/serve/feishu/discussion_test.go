package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/serve"
)

func TestDiscussionDispatcherScopesTextToDirectChats(t *testing.T) {
	cfg := config.Default()
	cfg.Remote.Feishu = config.FeishuConfig{Discussion: config.DiscussionConfig{Enabled: true}, AppID: "app", AllowedOpenIDs: []string{"user"}, AllowedChatIDs: []string{"chat"}}
	actions := serve.NewActionService(cfg, t.TempDir(), nil, nil)
	entry := make(chan serve.DiscussionOwner, 4)
	service, err := serve.NewDiscussionService(filepath.Join(t.TempDir(), "discussions"), cfg, actions, nil,
		func(_ context.Context, o serve.DiscussionOwner, _ serve.DiscussionView, _ string) (serve.DiscussionReceipt, error) {
			entry <- o
			return serve.DiscussionReceipt{Message: "entry", Chat: o.Chat}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	handler := NewCardActionHandler(CommandConfig{}, nil, &fakeCommandService{},
		CardActionOptions{Discussion: service})
	dispatcher := BuildEventDispatcher(nil, handler)
	for _, tc := range []struct{ chatType, who, user, chat string }{
		{"p2p", "user", "user", "chat"},
		{"group", "user", "user", "chat"},
		{"p2p", "bot", "user", "chat"},
		{"p2p", "user", "other", "chat"},
		{"p2p", "user", "user", "wrong-chat"},
	} {
		body, err := json.Marshal(map[string]any{
			"schema": "2.0", "header": map[string]string{"event_type": "im.message.receive_v1",
				"event_id": "text-event", "app_id": "app", "tenant_key": "tenant"},
			"event": map[string]any{
				"sender": map[string]any{"sender_type": tc.who, "sender_id": map[string]string{"open_id": tc.user}},
				"message": map[string]string{"chat_id": tc.chat, "chat_type": tc.chatType, "message_type": "text",
					"message_id": "text-message", "create_time": strconv.FormatInt(time.Now().UnixMilli(), 10),
					"content": `{"text":"确认并启动"}`},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dispatcher.Do(context.Background(), body); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case o := <-entry:
		if o.Chat != "chat" || o.User != "user" || o.Tenant != "tenant" {
			t.Fatalf("incorrect recipient: %+v", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("authorized text did not open discussion entry")
	}
	if err := actions.Jobs().CancelAllAndWait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if len(entry) != 0 {
		t.Fatal("unexpected entry reply")
	}
}

func TestDiscussionMenuAndQuickSubmitSDK(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Remote.AllowedRepos = map[string]string{"alpha": t.TempDir()}
	cfg.Remote.Feishu = config.FeishuConfig{AppID: "app", AllowedOpenIDs: []string{"ou_owner"}, Discussion: config.DiscussionConfig{Enabled: true}}
	actions := serve.NewActionService(cfg, t.TempDir(), nil, nil)
	watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	client := newLarkClientWithHTTPClient("app", "secret", &fakeHTTPClient{})
	service, err := serve.NewDiscussionService(filepath.Join(t.TempDir(), "discussions"), cfg, actions, watcher, NewDiscussionSender(client))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	svc := &fakeCommandService{aliases: []string{"alpha"}}
	commands := CommandConfig{AllowedOpenIDs: cfg.Remote.Feishu.AllowedOpenIDs}
	menu := NewMenuHandler(commands, watcher, svc)
	menu.Discussion = service
	menu.SetMenuPush(NewSDKPushCardFunc(client), nil, menuTrackerFunc(runMenuJob))
	cards := NewCardActionHandler(commands, watcher, svc, CardActionOptions{Discussion: service})
	dispatch := BuildEventDispatcher(menu, cards)
	menuBody := fmt.Appendf(nil, `{"schema":"2.0","header":{"event_type":"application.bot.menu_v6","event_id":"ev","app_id":"app","tenant_key":"tenant"},"event":%s}`, newMenuEvent)
	if _, err := dispatch.Do(ctx, menuBody); err != nil {
		t.Fatal(err)
	}
	click := func(event, tenant, action string) *callback.CardActionTriggerResponse {
		t.Helper()
		body := fmt.Appendf(nil, `{"schema":"2.0","header":{"event_type":"card.action.trigger","event_id":%q,"app_id":"app","tenant_key":"tenant"},
			"event":{"operator":{"open_id":"ou_owner","tenant_key":%q},"context":{"open_message_id":"om_x","open_chat_id":"oc_single"},
			"action":{"value":{"fuga_action":%q},"form_value":{"repo_alias":"alpha","goal":"test"}}}}`, event, tenant, action)
		raw, err := dispatch.Do(ctx, body)
		resp, ok := raw.(*callback.CardActionTriggerResponse)
		if err != nil || !ok {
			t.Fatalf("callback failed: %v %T", err, raw)
		}
		return resp
	}
	if click("conflict", "other", "discussion_quick").Card != nil {
		t.Fatal("callback accepted mismatched header and operator tenants")
	}
	if click("", "tenant", "discussion_quick").Card != nil {
		t.Fatal("callback accepted a missing event ID")
	}
	click("premature-submit", "tenant", "discussion_quick_submit")
	if svc.createCalls != 0 {
		t.Fatal("quick submit accepted before opening the form")
	}
	resp := click("open", "tenant", "discussion_quick")
	raw, _ := json.Marshal(resp.Card)
	if !strings.Contains(string(raw), "discussion_quick_submit") {
		t.Fatalf("unbound quick form: %s", raw)
	}
	click("submit", "tenant", "discussion_quick_submit")
	click("replay", "tenant", "discussion_quick_submit")
	if svc.createCalls != 1 {
		t.Fatalf("created %d tasks", svc.createCalls)
	}
}

func TestDiscussionMessageKinds(t *testing.T) {
	var body struct {
		Type    string `json:"msg_type"`
		Content string `json:"content"`
		UUID    string `json:"uuid"`
	}
	client := newLarkClientWithHTTPClient("app", "secret", &fakeHTTPClient{inspectCreate: func(req *http.Request) {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
	}})
	send := NewDiscussionSender(client)
	check := func(v serve.DiscussionView, kind string) string {
		t.Helper()
		if _, err := send(context.Background(), serve.DiscussionOwner{Chat: "oc_single"}, v, "event"); err != nil {
			t.Fatal(err)
		}
		if body.Type != kind || body.UUID != "event" || strings.Contains(body.Content, "discussion_input") {
			t.Fatalf("unexpected message: %+v", body)
		}
		return body.Content
	}
	entry := check(serve.DiscussionView{Aliases: []string{"demo"}}, "interactive")
	if strings.Contains(entry, `"tag":"form"`) || !strings.Contains(entry, `"alias":"demo"`) {
		t.Fatalf("single repository should only need one button: %s", entry)
	}
	d := &serve.Discussion{Phase: "DISCUSSING", Analysis: &engine.RequirementAnalysis{Kind: "ask", Reply: "范围？"}, Status: "本轮未核对仓库资料", Inputs: []string{"接入 agy"}}
	v := serve.DiscussionView{Discussion: d, Panel: "chat", MaxCalls: 16}
	var msg struct{ Text string }
	if err := json.Unmarshal([]byte(check(v, "text")), &msg); err != nil || !strings.Contains(msg.Text, d.Analysis.Reply) {
		t.Fatal("missing ordinary chat reply")
	}
	v.Panel = ""
	if card := check(v, "interactive"); strings.Count(card, `"confirm":`) != 1 || !strings.Contains(card, `"fuga_action":"discussion_discard"`) || strings.Contains(card, "discussion_discard_prompt") {
		t.Fatalf("discard should require only one confirmation: %s", card)
	}
	if strings.Contains(check(v, "interactive"), "discussion_retry") {
		t.Fatal("informational status offered retry")
	}
	d.AnalysisFailed = true
	if !strings.Contains(check(v, "interactive"), "discussion_retry") {
		t.Fatal("missing recovery action")
	}
	d.AnalysisFailed = false
	d.Current = &serve.DiscussionVersion{Number: 1}
	d.Phase = "READY"
	d.Analysis = nil
	if card := check(v, "interactive"); !strings.Contains(card, "discussion_confirm") || !strings.Contains(card, d.Current.Digest()) {
		t.Fatal("confirmation was not bound to the current draft")
	}
}

func TestDiscussionTaskMenuNavigation(t *testing.T) {
	cfg := config.Default()
	cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
	cfg.Remote.Feishu = config.FeishuConfig{AppID: "app", AllowedOpenIDs: []string{"owner"}, Discussion: config.DiscussionConfig{Enabled: true}}
	actions := serve.NewActionService(cfg, t.TempDir(), nil, nil)
	s, err := serve.NewDiscussionService(filepath.Join(t.TempDir(), "discussions"), cfg, actions, nil, func(context.Context, serve.DiscussionOwner, serve.DiscussionView, string) (serve.DiscussionReceipt, error) {
		return serve.DiscussionReceipt{Message: "entry", Chat: "oc_chat"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	o := serve.DiscussionOwner{App: "app", Tenant: "tenant", User: "owner"}
	if err := s.Entry(ctx, o); err != nil {
		t.Fatal(err)
	}
	h := NewCardActionHandler(CommandConfig{AllowedOpenIDs: cfg.Remote.Feishu.AllowedOpenIDs}, nil, &fakeCommandService{}, CardActionOptions{Discussion: s})
	click := func(event, message string, value map[string]string) string {
		t.Helper()
		result := h.HandleCardAction(ctx, InboundCardAction{AppID: o.App, Tenant: o.Tenant, OperatorOpenID: o.User, OpenChatID: "oc_chat", EventID: event, OpenMessageID: message, Value: value})
		if result.UpdatedCard == nil {
			t.Fatalf("no card: %+v", result.Toast)
		}
		body, _ := marshalCard(result.UpdatedCard)
		return body
	}
	click("start", "entry", map[string]string{"fuga_action": "discussion_start", "alias": "demo"})
	pending := s.PendingTasks(&o)
	if len(pending) != 1 {
		t.Fatal("missing task at start")
	}
	list := click("list", "other", map[string]string{"fuga_action": "task_list", "menu_page": "0"})
	if !strings.Contains(list, pending[0].TaskID) || !strings.Contains(list, "discussion_inspect") {
		t.Fatalf("missing discussion in list: %s", list)
	}
	detail := click("view", "other", map[string]string{"fuga_action": "discussion_inspect", "discussion_id": strings.TrimPrefix(pending[0].TaskID, "disc-")})
	if !strings.Contains(detail, "task_list") || strings.Contains(detail, "discussion_confirm") || strings.Contains(detail, "commit_local") {
		t.Fatalf("unexpected discussion controls: %s", detail)
	}
}

func TestDesignChatCardRequiresReview(t *testing.T) {
	d := serve.DesignChat{Target: engine.DesignTarget{TaskID: "task", Seq: 5, Version: 2}, Session: "session", Notes: []string{"<at id=all>"}}
	before, _ := marshalCard(designChatCard(d, "1"))
	if strings.Contains(before, "design_chat_submit") || !strings.Contains(before, "design_chat_review") {
		t.Fatal(before)
	}
	d.Review = "token"
	after, _ := marshalCard(designChatCard(d, "1"))
	for _, field := range []string{`"fuga_action":"design_chat_submit"`, `"confirm":`, `"session":"session"`, `"review":"token"`, `"transition_seq":"5"`, `"menu_page":"1"`} {
		if !strings.Contains(after, field) {
			t.Errorf("missing %s from %s", field, after)
		}
	}
}

func TestDiscussionPatchAndFallback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var methods []string
		api := &fakeHTTPClient{}
		api.inspectCreate = func(req *http.Request) {
			methods = append(methods, req.Method)
			api.code = 0
			if req.Method == http.MethodPatch {
				if !strings.HasSuffix(req.URL.Path, "/om_previous") {
					t.Fatal("wrong patch target")
				}
				if fail {
					api.code = 230001
				}
			}
		}
		send := NewDiscussionSender(newLarkClientWithHTTPClient("app", "secret", api))
		receipt, err := send(context.Background(), serve.DiscussionOwner{Chat: "oc_single"}, serve.DiscussionView{PatchID: "om_previous", Discussion: &serve.Discussion{Phase: "DISCUSSING"}}, "event")
		if err != nil {
			t.Fatal(err)
		}
		want, method := "om_previous", "PATCH"
		if fail {
			want, method = "om_x", "PATCH,POST"
		}
		if receipt.Message != want || strings.Join(methods, ",") != method {
			t.Fatalf("receipt=%+v methods=%v", receipt, methods)
		}
	}
}
