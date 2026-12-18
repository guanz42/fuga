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

// ChannelRouter fans out high-signal doorbell alerts across registered IM ChannelAdapters
// with per-channel timeout and fault isolation.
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

func (r *ChannelRouter) Get(id ChannelID) (config.ChannelConfig, ChannelAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.channels[id]
	return entry.cfg, entry.adapter, ok
}

func (r *ChannelRouter) Name() string { return "mobile-doorbell-router" }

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

// DispatchAlert sends stateless doorbell cards for human decision checkpoints, failures, and deliveries.
func (r *ChannelRouter) DispatchAlert(ctx context.Context, n serve.Notification) error {
	targets := r.resolveTargets(n)
	if len(targets) == 0 {
		return nil
	}
	doc := BuildTaskCardDoc(n, "")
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
				slog.Warn("mobile: doorbell alert send failed", "channel", t.entry.adapter.ID(), "task_id", n.TaskID, "event", n.Event, "error", err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", t.entry.adapter.ID(), err))
				mu.Unlock()
			}
		}(t)
	}
	wg.Wait()
	return errors.Join(errs...)
}
