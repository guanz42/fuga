package feishu

import (
	"context"
	"fmt"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// BuildEventDispatcher registers menu push events and interactive card callbacks.
func BuildEventDispatcher(h *MenuHandler, ch *CardActionHandler) *dispatcher.EventDispatcher {
	disp := dispatcher.NewEventDispatcher("", "")
	if h != nil && (h.menuPushCard != nil || h.menuPushText != nil) {
		disp.OnCustomizedEvent("application.bot.menu_v6", h.handleSDKBotMenu)
	}
	if ch != nil {
		if ch.discussion != nil {
			disp.OnP2MessageReceiveV1(func(ctx context.Context, ev *larkim.P2MessageReceiveV1) error {
				return receiveDiscussionMessage(ctx, ch.discussion, ev)
			})
		}
		disp.OnP2CardActionTrigger(func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			return handleSDKCardAction(ctx, ch, ev), nil
		})
	}
	return disp
}

func handleSDKCardAction(ctx context.Context, ch *CardActionHandler, ev *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
	in := InboundCardAction{
		Value:     map[string]string{},
		FormValue: map[string]string{},
	}
	if ev != nil {
		if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
			in.EventID = ev.EventV2Base.Header.EventID
			in.AppID = ev.EventV2Base.Header.AppID
			in.Tenant = ev.EventV2Base.Header.TenantKey
		}
		if ev.Event != nil {
			if ev.Event.Operator != nil {
				in.OperatorOpenID = ev.Event.Operator.OpenID
				if tenant := ev.Event.Operator.TenantKey; tenant != nil && *tenant != "" {
					if in.Tenant == "" {
						in.Tenant = *tenant
					} else if *tenant != in.Tenant {
						in.Tenant = ""
					}
				}
			}
			if ev.Event.Context != nil {
				in.OpenMessageID = ev.Event.Context.OpenMessageID
				in.OpenChatID = ev.Event.Context.OpenChatID
			}
			if ev.Event.Action != nil {
				for k, v := range ev.Event.Action.Value {
					if v == nil {
						in.Value[k] = ""
					} else {
						in.Value[k] = fmt.Sprint(v)
					}
				}
				for k, v := range ev.Event.Action.FormValue {
					if v == nil {
						in.FormValue[k] = ""
					} else {
						in.FormValue[k] = fmt.Sprint(v)
					}
				}
			}
		}
	}
	res := ch.HandleCardAction(ctx, in)
	resp := &callback.CardActionTriggerResponse{}
	if res.Toast != nil {
		resp.Toast = &callback.Toast{
			Type:    res.Toast.Type,
			Content: res.Toast.Content,
		}
	}
	if res.UpdatedCard != nil {
		resp.Card = &callback.Card{
			Type: "raw",
			Data: res.UpdatedCard,
		}
	}
	return resp
}
