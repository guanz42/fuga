package serve

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"fuga/internal/state"
)

func isDeliveryEvent(name string) bool {
	return name == "local_committed" || name == "branch_committed"
}

func deliveryKey(task, channelID, recipient string, seq int64, sha string) string {
	return "delivery:" + state.SHA256String(fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", task, channelID, recipient, seq, sha))
}

func (w *Watcher) deliveryRecipient(channelID, chatID string) (string, string) {
	if channelID != "" && chatID != "" {
		return channelID, chatID
	}
	if channelID != "" {
		if ch, ok := w.remote.ChannelByID(channelID); ok {
			if target := ch.DefaultNotifyChat(); target != "" {
				return ch.ID, target
			}
		}
		return channelID, ""
	}
	for _, ch := range w.remote.EnabledChannels() {
		if ch.DefaultNotify {
			if target := ch.DefaultNotifyChat(); target != "" {
				return ch.ID, target
			}
		}
	}
	return "", ""
}

// BeginDelivery gives an IM button callback a chance to update its own card
// before the watcher emits a separate delivery alert. No cursor is advanced
// for a pending receipt. On crash or timeout the event remains deliverable.
func (w *Watcher) BeginDelivery(task, channelID, chat, user string) func(int64, string) {
	route := w.taskRoute(task)
	chID, recipient := w.deliveryRecipient(route.ChannelID, route.ChatID)
	if chID == "" && channelID != "" {
		chID, recipient = w.deliveryRecipient(channelID, "")
	}
	if chID == "" || recipient == "" || chID != channelID || (recipient != chat && recipient != user) {
		return func(int64, string) {}
	}
	w.mu.Lock()
	if w.pendingDelivery == nil {
		w.pendingDelivery = make(map[string]int)
	}
	w.pendingDelivery[task]++
	w.mu.Unlock()
	release := sync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.pendingDelivery[task]--
		if w.pendingDelivery[task] == 0 {
			delete(w.pendingDelivery, task)
		}
	})
	timer := time.AfterFunc(time.Minute, release)
	return func(seq int64, sha string) {
		defer release()
		timer.Stop()
		if seq > 0 && sha != "" {
			if _, err := w.ClaimEvent(deliveryKey(task, chID, recipient, seq, sha)); err != nil {
				slog.Warn("delivery receipt not persisted; keeping alert", "task_id", task)
			}
		}
	}
}

func (w *Watcher) deliveryAcknowledged(n Notification) bool {
	if !isDeliveryEvent(n.Event) || n.DeliveryCommitSHA == "" {
		return false
	}
	chID, recipient := w.deliveryRecipient(n.TargetChannelID, n.TargetChatID)
	if chID == "" || recipient == "" {
		return false
	}
	return w.HasProcessedEvent(deliveryKey(n.TaskID, chID, recipient, n.TransitionSeq, n.DeliveryCommitSHA))
}
