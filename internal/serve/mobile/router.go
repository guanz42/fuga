package mobile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/serve"
)

const perChannelDispatchTimeout = 10 * time.Second

type registeredChannel struct {
	cfg     config.ChannelConfig
	adapter ChannelAdapter
}

// ChannelRouter routes outbound task progress, alerts, and discussion views across all
// registered IM ChannelAdapters with per-channel timeout & fault isolation.
type ChannelRouter struct {
	mu       sync.RWMutex
	order    []ChannelID
	channels map[ChannelID]registeredChannel
}

func NewChannelRouter() *ChannelRouter {
	return &ChannelRouter{
		channels: make(map[ChannelID]registeredChannel),
	}
}

// Register adds an active channel adapter and its global config.
func (r *ChannelRouter) Register(cfg config.ChannelConfig, adapter ChannelAdapter) {
	if adapter == nil {
		return
	}
	id := adapter.ID()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.channels[id]; !exists {
		r.order = append(r.order, id)
	}
	r.channels[id] = registeredChannel{cfg: cfg, adapter: adapter}
}

// Get returns a registered channel adapter and its config.
func (r *ChannelRouter) Get(id ChannelID) (config.ChannelConfig, ChannelAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.channels[id]
	return entry.cfg, entry.adapter, ok
}

// Name implements serve.NotificationRouter.
func (r *ChannelRouter) Name() string { return "mobile-channel-router" }

type dispatchTarget struct {
	entry registeredChannel
	route Route
}

func (r *ChannelRouter) resolveTargets(n serve.Notification) []dispatchTarget {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if n.TargetChannelID != "" {
		entry, ok := r.channels[ChannelID(n.TargetChannelID)]
		if !ok {
			return nil
		}
		chatID := strings.TrimSpace(n.TargetChatID)
		if chatID == "" {
			chatID = entry.cfg.DefaultNotifyChat()
		}
		if chatID == "" {
			return nil
		}
		return []dispatchTarget{{
			entry: entry,
			route: Route{ChannelID: entry.adapter.ID(), ChatID: chatID, ThreadID: n.TargetThreadID},
		}}
	}

	var targets []dispatchTarget
	for _, id := range r.order {
		entry := r.channels[id]
		if !entry.cfg.DefaultNotify {
			continue
		}
		chatID := entry.cfg.DefaultNotifyChat()
		if chatID == "" {
			continue
		}
		targets = append(targets, dispatchTarget{
			entry: entry,
			route: Route{ChannelID: entry.adapter.ID(), ChatID: chatID},
		})
	}
	return targets
}

// DispatchProgress implements serve.NotificationRouter. It updates live progress cards in place on
// capable channels and creates initial tracked progress cards when needed.
func (r *ChannelRouter) DispatchProgress(ctx context.Context, n serve.Notification, existingMsgIDs map[string]string) map[string]string {
	targets := r.resolveTargets(n)
	if len(targets) == 0 {
		return nil
	}
	doc := BuildProgressCardDoc(n, "")
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		updated = make(map[string]string)
	)
	for _, t := range targets {
		caps := t.entry.adapter.Capabilities()
		// Never spam non-patching channels with periodic activity heartbeats.
		if n.Event == "stage_pulse" && !caps.InPlaceUpdate {
			continue
		}
		chKey := string(t.entry.adapter.ID())
		msgID := strings.TrimSpace(existingMsgIDs[chKey])
		wg.Add(1)
		go func(t dispatchTarget, caps ChannelCapabilities, chKey, msgID string) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
			defer cancel()
			if msgID != "" && caps.InPlaceUpdate {
				if err := t.entry.adapter.Update(callCtx, t.route, msgID, doc); err == nil {
					return
				} else if n.Event == "stage_pulse" {
					slog.Warn("mobile: pulse progress update failed", "channel", chKey, "task_id", n.TaskID, "error", err)
					return
				}
			}
			receipt, err := t.entry.adapter.Send(callCtx, t.route, doc, "")
			if err != nil {
				slog.Warn("mobile: progress card send failed", "channel", chKey, "task_id", n.TaskID, "error", err)
				return
			}
			if receipt.MessageID != "" {
				mu.Lock()
				updated[chKey] = receipt.MessageID
				mu.Unlock()
			}
		}(t, caps, chKey, msgID)
	}
	wg.Wait()
	if len(updated) == 0 {
		return nil
	}
	return updated
}

// DispatchAlert implements serve.NotificationRouter by sending fresh decision/terminal alert cards
// across all target channels with fault isolation.
func (r *ChannelRouter) DispatchAlert(ctx context.Context, n serve.Notification) error {
	targets := r.resolveTargets(n)
	if len(targets) == 0 {
		return nil
	}
	doc := BuildTaskCardDoc(n, "", nil, 0, false)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, t := range targets {
		wg.Add(1)
		go func(t dispatchTarget) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
			defer cancel()
			if _, err := t.entry.adapter.Send(callCtx, t.route, doc, ""); err != nil {
				slog.Warn("mobile: alert card send failed", "channel", t.entry.adapter.ID(), "task_id", n.TaskID, "event", n.Event, "error", err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", t.entry.adapter.ID(), err))
				mu.Unlock()
			}
		}(t)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// DiscussionSender returns a channel-routed serve.DiscussionSend callback that delivers discussion
// text replies and semantic cards through the owning channel's adapter.
func (r *ChannelRouter) DiscussionSender() serve.DiscussionSend {
	return func(ctx context.Context, o serve.DiscussionOwner, v serve.DiscussionView, idempotencyKey string) (serve.DiscussionReceipt, error) {
		_, adapter, ok := r.Get(ChannelID(o.Channel))
		if !ok {
			return serve.DiscussionReceipt{}, fmt.Errorf("mobile: unknown channel %q", o.Channel)
		}
		target := Route{
			ChannelID: adapter.ID(),
			ChatID:    o.Chat,
			ChatType:  "direct",
		}
		if target.ChatID == "" {
			// Proactive menu entry without chat_id addresses the operator directly.
			target.ChatID = o.User
		}
		callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
		defer cancel()

		if v.IsText() {
			rec, err := adapter.SendText(callCtx, target, BuildDiscussionText(v), idempotencyKey)
			return serve.DiscussionReceipt{Message: rec.MessageID, Chat: rec.ChatID}, err
		}

		var doc CardDoc
		if v.Design != nil {
			doc = BuildDesignChatCardDoc(*v.Design, "0")
		} else {
			doc = BuildDiscussionCardDoc(v)
		}

		if v.PatchID != "" && o.Chat != "" && adapter.Capabilities().InPlaceUpdate {
			if err := adapter.Update(callCtx, target, v.PatchID, doc); err == nil {
				return serve.DiscussionReceipt{Message: v.PatchID, Chat: o.Chat}, nil
			}
			if ctx.Err() != nil {
				return serve.DiscussionReceipt{}, ctx.Err()
			}
		}

		rec, err := adapter.Send(callCtx, target, doc, idempotencyKey)
		return serve.DiscussionReceipt{Message: rec.MessageID, Chat: rec.ChatID}, err
	}
}
