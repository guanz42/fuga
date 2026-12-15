// Package mobile implements the channel-agnostic mobile interaction kernel, semantic card IR,
// short action codec, capability negotiation, and multi-channel router.
package mobile

import (
	"context"
	"net/http"
	"time"
)

// ChannelID uniquely identifies a configured IM channel instance (e.g. "feishu-main", "tg-me").
type ChannelID string

// Principal uniquely identifies an external human actor on a specific IM channel.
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

// ChannelCapabilities statically declares what native UI/protocol features an IM adapter supports
// so the mobile kernel can adapt interactions without platform-specific branches.
type ChannelCapabilities struct {
	InPlaceUpdate       bool
	InlineForm          bool
	ModalForm           bool
	NativeConfirmDialog bool
	CallbackToast       bool
	PersistentMenu      bool
	DirectTextChat      bool
	RichCardLayout      bool
	CallbackMaxBytes    int           // 0 = unlimited; Telegram = 64; WeCom = 128
	MaxMessageBytes     int           // safe payload cap; Feishu = 28KB; Telegram = 4KB
	CallbackTimeout     time.Duration // synchronous callback deadline; e.g. Feishu = 3s
}

// MessageReceipt is returned when an adapter delivers a message or card.
type MessageReceipt struct {
	MessageID string
	ChatID    string
}

// InboundMenuEvent represents a persistent bot menu or slash command click (new/list/repos/help).
type InboundMenuEvent struct {
	EventID   string
	Principal Principal
	Route     Route
	Key       string // "new" | "list" | "repos" | "help"
}

// InboundActionEvent represents an interactive card button or form submission callback.
type InboundActionEvent struct {
	EventID   string
	Principal Principal
	Route     Route
	MessageID string
	Token     string            // optional compact/opaque token encoded by ActionCodec
	Action    string            // action name if passed directly
	Values    map[string]string // direct button key/value payload
	Form      map[string]string // submitted form field values
}

// InboundTextEvent represents an inbound direct-chat text message for discussion or micro-wizards.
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

// ActionResponse is returned synchronously from InteractionController.OnAction within the
// platform's callback deadline.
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

// ChannelAdapter is the thin edge contract implemented per IM platform (Feishu, Telegram, DingTalk, WeCom).
type ChannelAdapter interface {
	ID() ChannelID
	Platform() string
	Capabilities() ChannelCapabilities

	Start(ctx context.Context, sink InboundSink) error
	Send(ctx context.Context, target Route, doc CardDoc, idempotencyKey string) (MessageReceipt, error)
	Update(ctx context.Context, target Route, messageID string, doc CardDoc) error
	SendText(ctx context.Context, target Route, text string, idempotencyKey string) (MessageReceipt, error)
}

// WebhookMountable is an optional interface for adapters that receive inbound HTTPS callbacks
// via fuga serve's HTTP server.
type WebhookMountable interface {
	WebhookPath() string
	WebhookHandler(sink InboundSink) http.Handler
}
