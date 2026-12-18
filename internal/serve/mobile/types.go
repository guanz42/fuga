// Package mobile implements Fuga's stateless multi-IM doorbell notification kernel,
// semantic CardDoc representation, and zero-input quick-approval callback controller.
package mobile

import (
	"context"
	"net/http"
	"time"
)

// ChannelID uniquely identifies a configured IM channel instance (e.g. "feishu-main").
type ChannelID string

// Principal uniquely identifies an external human actor on an IM channel.
type Principal struct {
	ChannelID ChannelID
	Platform  string
	AppID     string
	TenantID  string
	UserID    string
}

// Route uniquely identifies an outbound/inbound conversation destination.
type Route struct {
	ChannelID ChannelID
	ChatID    string
	ChatType  string // "direct" | "group"
	ThreadID  string
}

// ChannelCapabilities declares the protocol capabilities of an IM channel adapter.
type ChannelCapabilities struct {
	InPlaceUpdate       bool
	InlineForm          bool
	ModalForm           bool
	NativeConfirmDialog bool
	CallbackToast       bool
	PersistentMenu      bool
	DirectTextChat      bool
	RichCardLayout      bool
	CallbackMaxBytes    int
	MaxMessageBytes     int
	CallbackTimeout     time.Duration
}

// MessageReceipt is returned when an adapter delivers a message or card.
type MessageReceipt struct {
	MessageID string
	ChatID    string
}

// InboundMenuEvent represents a bot menu or slash trigger.
type InboundMenuEvent struct {
	EventID   string
	Principal Principal
	Route     Route
	Key       string
}

// InboundActionEvent represents a card button callback.
type InboundActionEvent struct {
	EventID   string
	Principal Principal
	Route     Route
	MessageID string
	Action    string
	Values    map[string]string
	Form      map[string]string
}

// InboundTextEvent represents an inbound direct-chat text message.
type InboundTextEvent struct {
	EventID   string
	MessageID string
	ParentID  string
	Principal Principal
	Route     Route
	Text      string
	SentAt    time.Time
}

// ActionToast carries synchronous feedback to display on the IM client.
type ActionToast struct {
	Type    string // "info" | "success" | "warning" | "error"
	Content string
}

// ActionResponse is returned synchronously from InteractionController.OnAction.
type ActionResponse struct {
	Toast      *ActionToast
	UpdatedDoc *CardDoc
}

// InboundSink receives normalized inbound events from any ChannelAdapter.
type InboundSink interface {
	OnMenu(ctx context.Context, ev InboundMenuEvent) error
	OnAction(ctx context.Context, ev InboundActionEvent) ActionResponse
	OnText(ctx context.Context, ev InboundTextEvent) error
}

// ChannelAdapter is the thin edge contract implemented per IM platform.
type ChannelAdapter interface {
	ID() ChannelID
	Platform() string
	Capabilities() ChannelCapabilities

	Start(ctx context.Context, sink InboundSink) error
	Send(ctx context.Context, target Route, doc CardDoc, idempotencyKey string) (MessageReceipt, error)
	Update(ctx context.Context, target Route, messageID string, doc CardDoc) error
	SendText(ctx context.Context, target Route, text string, idempotencyKey string) (MessageReceipt, error)
}

// WebhookMountable is an optional interface for adapters receiving HTTPS callbacks.
type WebhookMountable interface {
	WebhookPath() string
	WebhookHandler(sink InboundSink) http.Handler
}
