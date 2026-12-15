// Package feishu is the thin edge adapter connecting Fuga's channel-agnostic mobile kernel to
// Feishu / Lark over a WebSocket long connection and Card JSON 2.0.
// Per ADR-004, all oapi-sdk-go/v3 types stay unexported inside this adapter package.
package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"fuga/internal/config"
	"fuga/internal/serve/mobile"
)

const (
	receiveIDTypeOpenID = "open_id"
	receiveIDTypeChatID = "chat_id"
)

// Adapter implements mobile.ChannelAdapter for a Feishu self-built application.
type Adapter struct {
	id        mobile.ChannelID
	appID     string
	appSecret string
	client    *lark.Client
}

// NewAdapter constructs a Feishu Adapter from a validated channel config.
func NewAdapter(cfg config.ChannelConfig) (*Adapter, error) {
	if cfg.Feishu == nil {
		return nil, fmt.Errorf("feishu channel %q: missing feishu configuration block", cfg.ID)
	}
	appID := config.ResolveEnvRef(cfg.Feishu.AppID)
	appSecret := config.ResolveEnvRef(cfg.Feishu.AppSecret)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("feishu channel %q: app_id and app_secret are required", cfg.ID)
	}
	return &Adapter{
		id:        mobile.ChannelID(cfg.ID),
		appID:     appID,
		appSecret: appSecret,
		client:    newLarkClient(appID, appSecret),
	}, nil
}

func (a *Adapter) ID() mobile.ChannelID { return a.id }
func (a *Adapter) Platform() string     { return config.ChannelTypeFeishu }

func (a *Adapter) Capabilities() mobile.ChannelCapabilities {
	return mobile.ChannelCapabilities{
		InPlaceUpdate:       true,
		InlineForm:          true,
		ModalForm:           false,
		NativeConfirmDialog: true,
		CallbackToast:       true,
		PersistentMenu:      true,
		DirectTextChat:      true,
		RichCardLayout:      true,
		CallbackMaxBytes:    0,
		MaxMessageBytes:     maxFeishuCardBytes,
		CallbackTimeout:     3 * time.Second,
	}
}

// Start opens the Feishu WebSocket long connection and normalizes inbound events to sink until ctx is cancelled.
func (a *Adapter) Start(ctx context.Context, sink mobile.InboundSink) error {
	if sink == nil {
		return errors.New("feishu: inbound sink must not be nil")
	}
	disp := a.buildDispatcher(sink)
	wsClient := larkws.NewClient(a.appID, a.appSecret,
		larkws.WithEventHandler(disp),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
		larkws.WithAutoReconnect(true),
	)
	return wsClient.Start(ctx)
}

// Send renders doc as Card JSON 2.0 and delivers it to target.
func (a *Adapter) Send(ctx context.Context, target mobile.Route, doc mobile.CardDoc, idempotencyKey string) (mobile.MessageReceipt, error) {
	receiveID := strings.TrimSpace(target.ChatID)
	if receiveID == "" {
		return mobile.MessageReceipt{}, errors.New("feishu: target chat_id is empty")
	}
	content, err := MarshalCardV2(doc)
	if err != nil {
		return mobile.MessageReceipt{}, err
	}
	return a.sendMessage(ctx, receiveID, larkim.MsgTypeInteractive, content, idempotencyKey)
}

// Update patches an existing Feishu Card JSON 2.0 message in place.
func (a *Adapter) Update(ctx context.Context, _ mobile.Route, messageID string, doc mobile.CardDoc) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return errors.New("feishu: message_id is empty")
	}
	content, err := MarshalCardV2(doc)
	if err != nil {
		return err
	}
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(content).Build()).
		Build()
	resp, err := a.client.Im.Message.Patch(ctx, req)
	if err != nil {
		return fmt.Errorf("feishu: patch card: %w", err)
	}
	if !resp.Success() {
		return fmt.Errorf("feishu: patch card failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	return nil
}

// SendText sends a plain text message to target.
func (a *Adapter) SendText(ctx context.Context, target mobile.Route, text string, idempotencyKey string) (mobile.MessageReceipt, error) {
	receiveID := strings.TrimSpace(target.ChatID)
	if receiveID == "" {
		return mobile.MessageReceipt{}, errors.New("feishu: target chat_id is empty")
	}
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return mobile.MessageReceipt{}, err
	}
	return a.sendMessage(ctx, receiveID, larkim.MsgTypeText, string(body), idempotencyKey)
}

func (a *Adapter) sendMessage(ctx context.Context, receiveID, msgType, content, uuid string) (mobile.MessageReceipt, error) {
	reqBody := &larkim.CreateMessageReqBody{
		ReceiveId: &receiveID,
		MsgType:   &msgType,
		Content:   &content,
	}
	if strings.TrimSpace(uuid) != "" {
		u := strings.TrimSpace(uuid)
		reqBody.Uuid = &u
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(receiveIDTypeFor(receiveID)).
		Body(reqBody).
		Build()
	resp, err := a.client.Im.Message.Create(ctx, req)
	if err != nil {
		return mobile.MessageReceipt{}, fmt.Errorf("feishu: send message: %w", err)
	}
	if !resp.Success() {
		return mobile.MessageReceipt{}, fmt.Errorf("feishu: send message failed: code=%d msg=%s", resp.Code, resp.Msg)
	}
	var rec mobile.MessageReceipt
	if resp.Data != nil {
		if resp.Data.MessageId != nil {
			rec.MessageID = *resp.Data.MessageId
		}
		if resp.Data.ChatId != nil {
			rec.ChatID = *resp.Data.ChatId
		}
	}
	return rec, nil
}

func (a *Adapter) buildDispatcher(sink mobile.InboundSink) *dispatcher.EventDispatcher {
	disp := dispatcher.NewEventDispatcher("", "")
	disp.OnCustomizedEvent("application.bot.menu_v6", func(ctx context.Context, req *larkevent.EventReq) error {
		return a.handleMenuEvent(ctx, sink, req)
	})
	disp.OnP2MessageReceiveV1(func(ctx context.Context, ev *larkim.P2MessageReceiveV1) error {
		return a.handleMessageEvent(ctx, sink, ev)
	})
	disp.OnP2CardActionTrigger(func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
		return a.handleCardActionEvent(ctx, sink, ev), nil
	})
	return disp
}

func (a *Adapter) handleMenuEvent(ctx context.Context, sink mobile.InboundSink, req *larkevent.EventReq) error {
	var raw struct {
		Header struct {
			EventID string `json:"event_id"`
			AppID   string `json:"app_id"`
			Tenant  string `json:"tenant_key"`
		} `json:"header"`
		Event struct {
			Key      string `json:"event_key"`
			Operator struct {
				ID struct {
					OpenID string `json:"open_id"`
				} `json:"operator_id"`
			} `json:"operator"`
		} `json:"event"`
	}
	if err := json.Unmarshal(req.Body, &raw); err != nil {
		slog.Warn("feishu: invalid bot menu event", "channel", a.id, "error", err)
		return nil
	}
	return sink.OnMenu(ctx, mobile.InboundMenuEvent{
		EventID: strings.TrimSpace(raw.Header.EventID),
		Key:     strings.TrimSpace(raw.Event.Key),
		Principal: mobile.Principal{
			ChannelID: a.id,
			Platform:  config.ChannelTypeFeishu,
			AppID:     strings.TrimSpace(raw.Header.AppID),
			TenantID:  strings.TrimSpace(raw.Header.Tenant),
			UserID:    strings.TrimSpace(raw.Event.Operator.ID.OpenID),
		},
		Route: mobile.Route{ChannelID: a.id, ChatType: "direct"},
	})
}

func (a *Adapter) handleMessageEvent(ctx context.Context, sink mobile.InboundSink, ev *larkim.P2MessageReceiveV1) error {
	if ev == nil || ev.EventV2Base == nil || ev.EventV2Base.Header == nil || ev.Event == nil ||
		ev.Event.Message == nil || ev.Event.Sender == nil || ev.Event.Sender.SenderId == nil {
		return nil
	}
	msg, sender := ev.Event.Message, ev.Event.Sender
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	tenant := ev.EventV2Base.Header.TenantKey
	if ev.EventV2Base.Header.EventType != "im.message.receive_v1" || str(sender.SenderType) != "user" ||
		str(msg.ChatType) != "p2p" || str(msg.MessageType) != "text" {
		return nil
	}
	if st := str(sender.TenantKey); st != "" && st != tenant {
		return nil
	}
	ms, err := strconv.ParseInt(str(msg.CreateTime), 10, 64)
	if err != nil || len(str(msg.Content)) > 32<<10 {
		return nil
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(str(msg.Content)), &body); err != nil {
		return nil
	}
	return sink.OnText(ctx, mobile.InboundTextEvent{
		EventID:   ev.EventV2Base.Header.EventID,
		MessageID: str(msg.MessageId),
		ParentID:  str(msg.ParentId),
		Principal: mobile.Principal{
			ChannelID: a.id,
			Platform:  config.ChannelTypeFeishu,
			AppID:     ev.EventV2Base.Header.AppID,
			TenantID:  tenant,
			UserID:    str(sender.SenderId.OpenId),
		},
		Route: mobile.Route{
			ChannelID: a.id,
			ChatID:    str(msg.ChatId),
			ChatType:  "direct",
		},
		Text:   body.Text,
		SentAt: time.UnixMilli(ms),
	})
}

func (a *Adapter) handleCardActionEvent(ctx context.Context, sink mobile.InboundSink, ev *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
	in := mobile.InboundActionEvent{
		Principal: mobile.Principal{ChannelID: a.id, Platform: config.ChannelTypeFeishu},
		Route:     mobile.Route{ChannelID: a.id},
		Values:    map[string]string{},
		Form:      map[string]string{},
	}
	if ev != nil {
		if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
			in.EventID = ev.EventV2Base.Header.EventID
			in.Principal.AppID = ev.EventV2Base.Header.AppID
			in.Principal.TenantID = ev.EventV2Base.Header.TenantKey
		}
		if ev.Event != nil {
			if ev.Event.Operator != nil {
				in.Principal.UserID = ev.Event.Operator.OpenID
				if tenant := ev.Event.Operator.TenantKey; tenant != nil && *tenant != "" {
					if in.Principal.TenantID == "" {
						in.Principal.TenantID = *tenant
					} else if *tenant != in.Principal.TenantID {
						in.Principal.TenantID = ""
					}
				}
			}
			if ev.Event.Context != nil {
				in.MessageID = ev.Event.Context.OpenMessageID
				in.Route.ChatID = ev.Event.Context.OpenChatID
			}
			if ev.Event.Action != nil {
				for k, v := range ev.Event.Action.Value {
					if v == nil {
						in.Values[k] = ""
					} else {
						in.Values[k] = fmt.Sprint(v)
					}
				}
				for k, v := range ev.Event.Action.FormValue {
					if v == nil {
						in.Form[k] = ""
					} else {
						in.Form[k] = fmt.Sprint(v)
					}
				}
			}
		}
	}

	res := sink.OnAction(ctx, in)
	resp := &callback.CardActionTriggerResponse{}
	if res.Toast != nil {
		resp.Toast = &callback.Toast{
			Type:    res.Toast.Type,
			Content: res.Toast.Content,
		}
	}
	if res.UpdatedDoc != nil {
		cardObj := RenderCardV2(*res.UpdatedDoc)
		if raw, err := json.Marshal(cardObj); err != nil || len(raw) > maxFeishuCardBytes {
			resp.Toast = &callback.Toast{Type: "warning", Content: "当前内容超出飞书卡片容量，请在移动 Web 控制台查看完整内容"}
		} else {
			resp.Card = &callback.Card{
				Type: "raw",
				Data: cardObj,
			}
		}
	}
	return resp
}

func receiveIDTypeFor(id string) string {
	if strings.HasPrefix(id, "oc_") {
		return receiveIDTypeChatID
	}
	return receiveIDTypeOpenID
}
