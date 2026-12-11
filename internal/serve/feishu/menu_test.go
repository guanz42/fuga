package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"

	"fuga/internal/serve"
)

const (
	newMenuEvent  = `{"event_key":"new","operator":{"operator_id":{"open_id":"ou_owner"}},"timestamp":"1669364458"}`
	listMenuEvent = `{"event_key":"list","operator":{"operator_id":{"open_id":"ou_owner"}},"timestamp":"1669364458"}`
)

func menuPayload(eventID, event string) []byte {
	return fmt.Appendf(nil, `{"schema":"2.0","header":{"event_type":"application.bot.menu_v6","event_id":%q},"event":%s}`, eventID, event)
}

type menuTrackerFunc func(func(context.Context)) bool

func (f menuTrackerFunc) Go(fn func(context.Context)) bool { return f(fn) }

func runMenuJob(fn func(context.Context)) bool {
	fn(context.Background())
	return true
}

func TestBotMenuDispatcherSendsCreateForm(t *testing.T) {
	cfg := CommandConfig{AllowedOpenIDs: []string{"ou_owner", "ou_other"}}
	svc := &fakeCommandService{aliases: []string{"alpha", "beta"}}
	watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	var sends int
	api := &fakeHTTPClient{inspectCreate: func(r *http.Request) {
		sends++
		defer r.Body.Close()
		if r.Method != http.MethodPost || r.URL.Path != "/open-apis/im/v1/messages" || r.URL.Query().Get("receive_id_type") != "open_id" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		var body struct {
			ReceiveID string `json:"receive_id"`
			MsgType   string `json:"msg_type"`
			Content   string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode message: %v", err)
		}
		if body.ReceiveID != "ou_owner" || body.MsgType != "interactive" {
			t.Errorf("unexpected recipient or message type: %+v", body)
		}
		want, err := BuildCreateTaskCard(svc.aliases)
		var gotCard, wantCard map[string]any
		if err != nil || json.Unmarshal([]byte(want), &wantCard) != nil || json.Unmarshal([]byte(body.Content), &gotCard) != nil || !reflect.DeepEqual(gotCard, wantCard) {
			t.Errorf("expected existing create form for %v, got %s", svc.aliases, body.Content)
		}
	}}
	client := newLarkClientWithHTTPClient("cli_menu_test", "secret", api)
	commands := NewMenuHandler(cfg, watcher, svc)
	commands.SetMenuPush(NewSDKPushCardFunc(client), nil, menuTrackerFunc(runMenuJob))
	cards := NewCardActionHandler(cfg, watcher, svc, CardActionOptions{})
	disp := BuildEventDispatcher(commands, cards)
	if _, err := disp.Do(context.Background(), menuPayload("ev_menu", newMenuEvent)); err != nil {
		t.Fatal(err)
	}
	if sends != 1 || svc.createCalls != 0 {
		t.Fatalf("after opening menu: sends=%d createCalls=%d", sends, svc.createCalls)
	}

	res, err := disp.Do(context.Background(), []byte(`{
		"schema":"2.0","header":{"event_type":"card.action.trigger","event_id":"ev_submit"},
		"event":{"operator":{"open_id":"ou_owner"},"context":{"open_message_id":"om_menu","open_chat_id":"oc_single"},
		"action":{"value":{"fuga_action":"create_task"},"form_value":{"repo_alias":"alpha","mode":"feature","goal":"test menu submission"}}}
	}`))
	card, ok := res.(*callback.CardActionTriggerResponse)
	if err != nil || !ok || card.Card == nil || svc.createCalls != 1 || svc.lastCreate.RepoAlias != "alpha" {
		t.Fatalf("expected create_task and card replacement: result=%+v err=%v request=%+v", res, err, svc.lastCreate)
	}
}

func TestBotMenuDispatcherSendsTaskList(t *testing.T) {
	cfg := CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}
	svc := &fakeCommandService{tasks: []serve.TaskSummary{{TaskID: "task-1", Title: "菜单建单"}}}
	watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	var menuReply string
	var sends int
	api := &fakeHTTPClient{inspectCreate: func(req *http.Request) {
		sends++
		defer req.Body.Close()
		if got := req.URL.Query().Get("receive_id_type"); got != "open_id" {
			t.Errorf("receive_id_type = %q, want open_id", got)
		}
		var body struct {
			ReceiveID string `json:"receive_id"`
			MsgType   string `json:"msg_type"`
			Content   string `json:"content"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.ReceiveID != "ou_owner" || body.MsgType != "interactive" {
			t.Errorf("unexpected recipient or message type: %+v", body)
		}
		menuReply = body.Content
	}}
	client := newLarkClientWithHTTPClient("cli_menu_list_test", "secret", api)
	h := NewMenuHandler(cfg, watcher, svc)
	h.SetMenuPush(NewSDKPushCardFunc(client), nil, menuTrackerFunc(runMenuJob))
	ctx := context.Background()
	disp := BuildEventDispatcher(h, nil)
	for range 2 {
		if _, err := disp.Do(ctx, menuPayload("menu", listMenuEvent)); err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || !strings.Contains(menuReply, "菜单建单（task-1）") ||
		!strings.Contains(menuReply, `"fuga_action":"task_open"`) {
		t.Fatalf("menu sends = %d, response = %q, want one task list with task-1", sends, menuReply)
	}
}

func TestBotMenuHelpAndRepos(t *testing.T) {
	watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	cfg := CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}
	svc := &fakeCommandService{aliases: []string{"fuga"}}
	h := NewMenuHandler(cfg, watcher, svc)
	var replies []string
	h.SetMenuPush(nil, func(_ context.Context, openID, text string) error {
		if openID != "ou_owner" {
			t.Errorf("menu response recipient = %q", openID)
		}
		replies = append(replies, text)
		return nil
	}, menuTrackerFunc(runMenuJob))
	disp := BuildEventDispatcher(h, nil)
	for _, key := range []string{"help", "repos"} {
		event := strings.Replace(listMenuEvent, `"list"`, strconv.Quote(key), 1)
		if _, err := disp.Do(context.Background(), menuPayload("ev_"+key, event)); err != nil {
			t.Fatal(err)
		}
	}
	if len(replies) != 2 || !strings.Contains(replies[0], "任务列表") || !strings.Contains(replies[1], "- fuga") {
		t.Fatalf("unexpected menu replies: %q", replies)
	}
}

func TestBotMenuRejectsInvalidEvents(t *testing.T) {
	for _, tc := range []struct {
		name, eventID, event string
		users, chats, repos  []string
	}{
		{name: "unknown key", event: `{"event_key":"New","operator":{"operator_id":{"open_id":"ou_owner"}}}`, eventID: "ev"},
		{name: "missing event", event: `null`, eventID: "ev"},
		{name: "missing event key", event: `{"operator":{"operator_id":{"open_id":"ou_owner"}}}`, eventID: "ev"},
		{name: "empty event id", event: newMenuEvent},
		{name: "missing operator", event: `{"event_key":"new"}`, eventID: "ev"},
		{name: "missing operator id", event: `{"event_key":"new","operator":{}}`, eventID: "ev"},
		{name: "missing open id", event: `{"event_key":"new","operator":{"operator_id":{"user_id":"only_user_id"}}}`, eventID: "ev"},
		{name: "unknown user", event: newMenuEvent, eventID: "ev", users: []string{"ou_other"}},
		{name: "empty user whitelist", event: newMenuEvent, eventID: "ev", users: []string{}},
		{name: "chat whitelist", event: newMenuEvent, eventID: "ev", chats: []string{"oc_single"}},
		{name: "no repos", event: newMenuEvent, eventID: "ev", repos: []string{}},
		{name: "list unknown user", event: listMenuEvent, eventID: "ev", users: []string{"ou_other"}},
		{name: "list chat whitelist", event: listMenuEvent, eventID: "ev", chats: []string{"oc_single"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.users == nil {
				tc.users = []string{"ou_owner"}
			}
			if tc.repos == nil {
				tc.repos = []string{"alpha"}
			}
			watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
			h := NewMenuHandler(CommandConfig{AllowedOpenIDs: tc.users, AllowedChatIDs: tc.chats}, watcher, &fakeCommandService{aliases: tc.repos})
			rejectSend := func(context.Context, string, string) error {
				t.Error("unexpected menu send")
				return nil
			}
			h.SetMenuPush(rejectSend, rejectSend, menuTrackerFunc(func(fn func(context.Context)) bool {
				t.Error("rejected event scheduled a job")
				return runMenuJob(fn)
			}))
			if _, err := BuildEventDispatcher(h, nil).Do(context.Background(), menuPayload(tc.eventID, tc.event)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestBotMenuClaimsBeforeSendingAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve-state.json")
	watcher := serve.NewWatcher(dir, path, time.Hour, nil, nil)
	var sends atomic.Int32
	makeDispatcher := func(w *serve.Watcher) func(string) {
		h := NewMenuHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, w, &fakeCommandService{aliases: []string{"alpha"}})
		h.SetMenuPush(func(context.Context, string, string) error {
			sends.Add(1)
			return errors.New("send failed with unknown outcome")
		}, nil, menuTrackerFunc(runMenuJob))
		disp := BuildEventDispatcher(h, nil)
		return func(eventID string) {
			if _, err := disp.Do(context.Background(), menuPayload(eventID, newMenuEvent)); err != nil {
				t.Error(err)
			}
		}
	}
	deliver := makeDispatcher(watcher)
	if err := os.Mkdir(path+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	deliver("ev_retry")
	if sends.Load() != 0 || watcher.HasProcessedEvent("ev_retry") {
		t.Fatal("failed claim must leave the event eligible for redelivery without sending")
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}

	var deliveries sync.WaitGroup
	for range 8 {
		deliveries.Add(1)
		go func() {
			defer deliveries.Done()
			deliver("ev_retry")
		}()
	}
	deliveries.Wait()
	reloaded := serve.NewWatcher(dir, path, time.Hour, nil, nil)
	if err := reloaded.LoadCursor(); err != nil {
		t.Fatal(err)
	}
	deliverAfterRestart := makeDispatcher(reloaded)
	deliverAfterRestart("ev_retry")
	if n := sends.Load(); n != 1 {
		t.Fatalf("concurrent and replayed sends after a send failure = %d, want 1", n)
	}
	deliverAfterRestart("ev_next_click")
	if n := sends.Load(); n != 2 {
		t.Fatalf("sends after a new click = %d, want 2", n)
	}
}

func TestBotMenuAcknowledgesBeforeSendCompletesAndCancelsOnShutdown(t *testing.T) {
	jobs := serve.NewJobManager()
	t.Cleanup(func() {
		if err := jobs.CancelAllAndWait(5 * time.Second); err != nil {
			t.Error(err)
		}
	})
	watcher := serve.NewWatcher(t.TempDir(), "", time.Hour, nil, nil)
	h := NewMenuHandler(CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}, watcher, &fakeCommandService{aliases: []string{"alpha"}})
	started := make(chan context.Context, 1)
	finished := make(chan error, 1)
	h.SetMenuPush(func(ctx context.Context, _, _ string) error {
		started <- ctx
		<-ctx.Done()
		finished <- ctx.Err()
		return ctx.Err()
	}, nil, jobs)
	disp := BuildEventDispatcher(h, nil)
	callbackCtx, cancelCallback := context.WithCancel(context.Background())
	defer cancelCallback()
	ack := make(chan error, 1)
	go func() {
		_, err := disp.Do(callbackCtx, menuPayload("ev_blocked", newMenuEvent))
		ack <- err
	}()
	select {
	case err := <-ack:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher waited for the proactive send")
	}
	cancelCallback()
	select {
	case sendCtx := <-started:
		if err := sendCtx.Err(); err != nil {
			t.Fatalf("callback cancellation reached send context: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proactive send did not start")
	}
	if err := jobs.CancelAllAndWait(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("send finished with %v, want context.Canceled", err)
		}
	default:
		t.Fatal("job manager returned before the send finished")
	}
	if _, err := disp.Do(context.Background(), menuPayload("ev_after_stop", newMenuEvent)); err != nil {
		t.Fatal(err)
	}
	if watcher.HasProcessedEvent("ev_after_stop") {
		t.Fatal("an event rejected by the job manager must not be claimed")
	}
}
