package feishu

import (
	"context"
	"errors"
	"testing"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
)

func TestFeishuDispatcherDoesNotRegisterTextCommands(t *testing.T) {
	svc := &fakeCommandService{}
	cfg := CommandConfig{AllowedOpenIDs: []string{"ou_owner"}}
	menu := NewMenuHandler(cfg, nil, svc)
	menu.SetMenuPush(nil, func(context.Context, string, string) error {
		t.Error("text message triggered a menu reply")
		return nil
	}, menuTrackerFunc(runMenuJob))
	cards := NewCardActionHandler(cfg, nil, svc, CardActionOptions{})
	disp := BuildEventDispatcher(menu, cards)
	for _, chat := range []string{"p2p", "group"} {
		body := []byte(`{
			"schema":"2.0","header":{"event_type":"im.message.receive_v1","event_id":"ev-text"},
			"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"ou_owner"}},
			"message":{"chat_type":"` + chat + `","chat_id":"oc_chat","message_type":"text",
			"message_id":"om_new","content":"{\"text\":\"@_user_1 resume t1\"}"}}
		}`)
		result, err := disp.Do(context.Background(), body)
		var unregistered *dispatcher.NotFoundEventHandlerErr
		if result != nil || !errors.As(err, &unregistered) || svc.resumeCalls != 0 {
			t.Fatalf("%s message registered: result=%v, error=%v, resume calls=%d", chat, result, err, svc.resumeCalls)
		}
	}
}
