package serve

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"fuga/internal/state"
)

func isDeliveryEvent(name string) bool {
	return name == "local_committed" || name == "branch_committed"
}

func deliveryKey(task, recipient string, seq int64, sha string) string {
	return "delivery:" + state.SHA256String(fmt.Sprintf("%s\x00%s\x00%d\x00%s", task, recipient, seq, sha))
}

func (w *Watcher) recipient(chat string) string {
	if chat != "" {
		return chat
	}
	return strings.TrimSpace(w.feishu.NotifyChatID)
}

// BeginDelivery gives a button callback a chance to update its own card
// before the watcher emits a separate delivery alert. No cursor is advanced
// for a pending receipt. On crash or timeout the event remains deliverable.
func (w *Watcher) BeginDelivery(task, chat, user string) func(int64, string) {
	recipient := w.recipient(w.taskChatID(task))
	if recipient == "" || (recipient != chat && recipient != user) {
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
			if _, err := w.ClaimEvent(deliveryKey(task, recipient, seq, sha)); err != nil {
				slog.Warn("delivery receipt not persisted; keeping alert", "task_id", task)
			}
		}
	}
}

func (w *Watcher) deliveryAcknowledged(n Notification) bool {
	return isDeliveryEvent(n.Event) && n.DeliveryCommitSHA != "" &&
		w.HasProcessedEvent(deliveryKey(n.TaskID, w.recipient(n.TargetChatID), n.TransitionSeq, n.DeliveryCommitSHA))
}
