package feishu

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"

	"fuga/internal/serve"
)

// PushCardFunc sends an interactive card to a user by open_id and reports transport or API errors.
type PushCardFunc func(ctx context.Context, openID, cardJSON string) error

// SetMenuPush configures proactive menu replies before building the dispatcher.
func (h *CommandHandler) SetMenuPush(card PushCardFunc, text SendTextFunc, tracker serve.AsyncTracker) {
	h.menuPushCard = card
	h.menuPushText = text
	h.menuTracker = tracker
	if (card != nil || text != nil) && h.menuChatRestricted {
		slog.Warn("feishu: bot menu replies disabled (allowed_chat_ids is non-empty; use new or list in an allowed chat)")
	}
}

func (h *CommandHandler) handleSDKBotMenu(_ context.Context, req *larkevent.EventReq) error {
	// The platform sends a string timestamp that the SDK's P2BotMenuV6 int64 field rejects.
	var ev struct {
		Header struct {
			EventID string `json:"event_id"`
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
	if err := json.Unmarshal(req.Body, &ev); err != nil {
		slog.Warn("feishu: invalid bot menu event", "event_id", ev.Header.EventID, "error", err)
		return nil
	}
	eventID := strings.TrimSpace(ev.Header.EventID)
	key := ev.Event.Key
	if key == "" {
		slog.Warn("feishu: bot menu event missing event_key", "event_id", eventID)
		return nil
	}
	if key != "new" && key != "list" {
		return nil
	}
	openID := strings.TrimSpace(ev.Event.Operator.ID.OpenID)
	if eventID == "" || openID == "" {
		slog.Warn("feishu: bot menu event missing event_id or open_id", "event_id", eventID)
		return nil
	}
	if _, allowed := h.allowedOpenIDs[openID]; !allowed {
		slog.Warn("feishu: bot menu operator not in allowed_open_ids", "event_id", eventID, "open_id", openID)
		return nil
	}
	if h.menuChatRestricted {
		slog.Warn("feishu: bot menu event has no chat_id for allowed_chat_ids", "event_id", eventID)
		return nil
	}
	if h.svc == nil || h.deduper == nil || h.menuTracker == nil {
		slog.Warn("feishu: bot menu replies are not configured", "event_id", eventID)
		return nil
	}

	var send func(context.Context) error
	switch key {
	case "new":
		if h.menuPushCard == nil {
			return nil
		}
		aliases := h.svc.AllowedRepoAliases()
		if len(aliases) == 0 {
			slog.Warn("feishu: bot menu card push requires remote.allowed_repos", "event_id", eventID)
			return nil
		}
		send = func(ctx context.Context) error {
			cardJSON, err := BuildCreateTaskCard(aliases)
			if err != nil {
				return err
			}
			return h.menuPushCard(ctx, openID, cardJSON)
		}
	case "list":
		if h.menuPushText == nil {
			return nil
		}
		send = func(ctx context.Context) error {
			return h.menuPushText(ctx, openID, h.executeCommand(ParsedCommand{Name: "list"}))
		}
	}

	// Disk and REST work belong to the service lifetime, outside the event acknowledgement window.
	if !h.menuTracker.Go(func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		already, err := h.deduper.ClaimEvent(eventID)
		if err != nil {
			slog.Warn("feishu: failed to persist bot menu event", "event_id", eventID, "error", err)
			return
		}
		if already {
			return
		}
		if err := send(ctx); err != nil {
			slog.Warn("feishu: bot menu reply failed", "event_id", eventID, "event_key", key, "error", err)
		}
	}) {
		slog.Info("feishu: bot menu reply skipped during shutdown", "event_id", eventID, "event_key", key)
	}
	return nil
}
