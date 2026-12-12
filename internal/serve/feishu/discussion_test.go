package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"fuga/internal/config"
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
