package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/engine"
	"fuga/internal/serve"
	"fuga/internal/validator"
)

const defaultExportSyncWait = 1500 * time.Millisecond

// InboundCardAction is the normalized representation of a Feishu card.action.trigger callback,
// keeping security, staleness, and execution logic cleanly testable offline.
type InboundCardAction struct {
	EventID        string
	OpenMessageID  string
	OpenChatID     string
	OperatorOpenID string
	Value          map[string]string
}

// CardToast describes the synchronous toast feedback returned to the Feishu client.
type CardToast struct {
	Type    string // "info" | "success" | "warning" | "error"
	Content string
}

// CardActionResult is the synchronous response returned within Feishu's 3-second callback window.
type CardActionResult struct {
	Toast       *CardToast
	UpdatedCard map[string]any // non-nil triggers synchronous raw card replacement
}

// PatchCardFunc updates an existing Feishu interactive card message asynchronously.
type PatchCardFunc func(ctx context.Context, openMessageID, cardJSON string) error

// SendTextFunc sends a fallback plain-text message to a chat when asynchronous card patching fails.
type SendTextFunc func(ctx context.Context, chatID, text string) error

// CardActionOptions configures optional async/rendering dependencies of CardActionHandler.
type CardActionOptions struct {
	ConsoleBaseURL string
	ExportSyncWait time.Duration
	Tracker        serve.AsyncTracker
	PatchCard      PatchCardFunc
	SendText       SendTextFunc
	Now            func() time.Time
}

// CardActionHandler processes Feishu interactive card button callbacks per docs/TECH_DESIGN.md §8.2
// and Q-009: Fail-Closed whitelist, persistent event_id dedupe, transition_seq staleness guard,
// Resume/Export execution, and 3-second timeout protection for slow exports.
type CardActionHandler struct {
	allowedOpenIDs map[string]struct{}
	allowedChatIDs map[string]struct{}
	deduper        serve.EventDeduper
	svc            serve.CommandService
	consoleBaseURL string
	exportSyncWait time.Duration
	tracker        serve.AsyncTracker
	patchCard      PatchCardFunc
	sendText       SendTextFunc
	now            func() time.Time
}

// NewCardActionHandler builds a CardActionHandler sharing the same Fail-Closed whitelist semantics
// as CommandHandler.
func NewCardActionHandler(cfg CommandConfig, deduper serve.EventDeduper, svc serve.CommandService, opts CardActionOptions) *CardActionHandler {
	openSet := make(map[string]struct{}, len(cfg.AllowedOpenIDs))
	for _, id := range cfg.AllowedOpenIDs {
		if id = strings.TrimSpace(id); id != "" {
			openSet[id] = struct{}{}
		}
	}
	chatSet := make(map[string]struct{}, len(cfg.AllowedChatIDs))
	for _, id := range cfg.AllowedChatIDs {
		if id = strings.TrimSpace(id); id != "" {
			chatSet[id] = struct{}{}
		}
	}
	syncWait := opts.ExportSyncWait
	if syncWait <= 0 {
		syncWait = defaultExportSyncWait
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CardActionHandler{
		allowedOpenIDs: openSet,
		allowedChatIDs: chatSet,
		deduper:        deduper,
		svc:            svc,
		consoleBaseURL: strings.TrimRight(strings.TrimSpace(opts.ConsoleBaseURL), "/"),
		exportSyncWait: syncWait,
		tracker:        opts.Tracker,
		patchCard:      opts.PatchCard,
		sendText:       opts.SendText,
		now:            nowFn,
	}
}

// HandleCardAction executes the strict card callback pipeline:
//  1. event_id replay pre-check
//  2. Fail-Closed whitelist (allowed_open_ids + optional allowed_chat_ids)
//  3. payload validation (fuga_action / task_id / transition_seq / force)
//  4. stale card check against live state.json transition_seq
//  5. atomic event_id persistence (ClaimEvent) before write execution
//  6. Resume or Export (with 3-second callback timeout guard)
func (h *CardActionHandler) HandleCardAction(ctx context.Context, act InboundCardAction) CardActionResult {
	eventID := strings.TrimSpace(act.EventID)
	if eventID != "" && h.deduper != nil && h.deduper.HasProcessedEvent(eventID) {
		return toastResult("info", "该操作已处理，请勿重复点击")
	}

	openID := strings.TrimSpace(act.OperatorOpenID)
	chatID := strings.TrimSpace(act.OpenChatID)
	if len(h.allowedOpenIDs) == 0 {
		slog.Info("feishu: card action rejected (allowed_open_ids is empty; add open_id to ~/.fuga/config.json to enable)",
			"open_id", openID, "chat_id", chatID, "event_id", eventID)
		return toastResult("warning", "远程遥控未启用：请在全局配置设置 remote.feishu.allowed_open_ids")
	}
	if _, ok := h.allowedOpenIDs[openID]; !ok {
		slog.Warn("feishu: card action rejected (operator not in allowed_open_ids)",
			"open_id", openID, "chat_id", chatID, "event_id", eventID)
		return toastResult("error", "无权限：当前操作者不在白名单内")
	}
	if len(h.allowedChatIDs) > 0 {
		if _, ok := h.allowedChatIDs[chatID]; !ok {
			slog.Warn("feishu: card action rejected (chat not in allowed_chat_ids)",
				"open_id", openID, "chat_id", chatID, "event_id", eventID)
			return toastResult("error", "无权限：当前会话不在白名单内")
		}
	}

	action := strings.TrimSpace(act.Value["fuga_action"])
	taskID := strings.TrimSpace(act.Value["task_id"])
	seqRaw := strings.TrimSpace(act.Value["transition_seq"])
	forceRaw := strings.ToLower(strings.TrimSpace(act.Value["force"]))
	if (action != "resume" && action != "export") || taskID == "" || seqRaw == "" {
		return toastResult("error", "无效的卡片按钮载荷")
	}
	cardSeq, err := strconv.ParseInt(seqRaw, 10, 64)
	if err != nil || cardSeq < 0 {
		return toastResult("error", "无效的卡片版本号")
	}
	force := forceRaw == "true" || forceRaw == "1"

	if h.svc == nil {
		return toastResult("error", "服务尚未就绪")
	}

	detail, err := h.svc.TaskDetail(taskID)
	if err != nil {
		return toastResult("error", fmt.Sprintf("查询任务 %s 失败：%v", taskID, err))
	}
	notif := h.notificationFromDetail(detail)

	// Stale card guard (Q-009): refuse execution if state.json has advanced beyond the card's seq.
	if detail.State.TransitionSeq != cardSeq {
		note := fmt.Sprintf("卡片已过期（卡片 seq=%d，当前 seq=%d），操作已忽略。", cardSeq, detail.State.TransitionSeq)
		return CardActionResult{
			Toast:       &CardToast{Type: "warning", Content: fmt.Sprintf("卡片已过期（当前 seq=%d），请查看最新状态", detail.State.TransitionSeq)},
			UpdatedCard: BuildCardObject(notif, note),
		}
	}

	// Atomically persist event_id BEFORE any write side effects.
	if eventID != "" && h.deduper != nil {
		already, cerr := h.deduper.ClaimEvent(eventID)
		if cerr != nil {
			slog.Warn("feishu: failed to persist card event_id dedupe; refusing action", "event_id", eventID, "error", cerr)
			return toastResult("error", fmt.Sprintf("事件去重落盘失败，已拒绝执行：%v", cerr))
		}
		if already {
			return toastResult("info", "该操作已处理，请勿重复点击")
		}
	}

	switch action {
	case "resume":
		return h.handleResumeAction(taskID, openID, notif)
	case "export":
		return h.handleExportAction(act, taskID, openID, force, notif)
	default:
		return toastResult("error", "不支持的卡片动作")
	}
}

func (h *CardActionHandler) handleResumeAction(taskID, openID string, notif serve.Notification) CardActionResult {
	if err := h.svc.StartResume(taskID, ""); err != nil {
		return toastResult("error", fmt.Sprintf("恢复被拒绝：%v", err))
	}
	note := fmt.Sprintf("已受理恢复任务 %s（操作者：%s · %s）", taskID, openID, h.now().Format("15:04:05"))
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: "已受理恢复 " + taskID},
		UpdatedCard: BuildCardObject(notif, note),
	}
}

type exportOutcome struct {
	res engine.ExportResult
	err error
}

func (h *CardActionHandler) handleExportAction(act InboundCardAction, taskID, openID string, force bool, notif serve.Notification) CardActionResult {
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan exportOutcome, 1)

	run := func(bgCtx context.Context) {
		res, err := h.svc.Export(taskID, force)
		out := exportOutcome{res: res, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			h.finishAsyncExport(bgCtx, act, taskID, openID, notif, out)
		}
	}

	if h.tracker != nil {
		if !h.tracker.Go(run) {
			return toastResult("error", "服务正在停机，已拒绝导出")
		}
	} else {
		go run(context.Background())
	}

	timer := time.NewTimer(h.exportSyncWait)
	defer timer.Stop()
	select {
	case out := <-resCh:
		return h.formatSyncExportResult(notif, out)
	case <-timer.C:
		mu.Lock()
		select {
		case out := <-resCh:
			mu.Unlock()
			return h.formatSyncExportResult(notif, out)
		default:
			timedOut = true
			mu.Unlock()
		}
		note := fmt.Sprintf("正在重建并校验 candidate.patch（操作者：%s · %s），完成后将自动更新…", openID, h.now().Format("15:04:05"))
		return CardActionResult{
			Toast:       &CardToast{Type: "info", Content: "已受理导出，正在重建并校验补丁…"},
			UpdatedCard: BuildCardObject(notif, note),
		}
	}
}

func (h *CardActionHandler) formatSyncExportResult(notif serve.Notification, out exportOutcome) CardActionResult {
	if out.err != nil {
		return toastResult("error", fmt.Sprintf("导出失败：%v", out.err))
	}
	updatedNotif := applyExportResult(notif, out.res)
	note := fmt.Sprintf("导出成功：%s（task_status=%s · quality_status=%s · %s）",
		out.res.PatchPath, out.res.State.TaskStatus, out.res.State.QualityStatus, h.now().Format("15:04:05"))
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: fmt.Sprintf("导出成功（%s）", out.res.State.QualityStatus)},
		UpdatedCard: BuildCardObject(updatedNotif, note),
	}
}

func (h *CardActionHandler) finishAsyncExport(ctx context.Context, act InboundCardAction, taskID, openID string, notif serve.Notification, out exportOutcome) {
	var finalCard string
	var fallbackText string
	if out.err != nil {
		note := fmt.Sprintf("导出失败（%s）：%v", h.now().Format("15:04:05"), out.err)
		finalCard, _ = BuildResolvedCardContent(notif, note)
		fallbackText = fmt.Sprintf("任务 %s 导出失败：%v", taskID, out.err)
	} else {
		updatedNotif := applyExportResult(notif, out.res)
		note := fmt.Sprintf("导出成功：%s（task_status=%s · quality_status=%s · %s）",
			out.res.PatchPath, out.res.State.TaskStatus, out.res.State.QualityStatus, h.now().Format("15:04:05"))
		finalCard, _ = BuildResolvedCardContent(updatedNotif, note)
		fallbackText = fmt.Sprintf("任务 %s 导出成功\npatch=%s\ndelivery=%s\ntask_status=%s | quality_status=%s",
			taskID, out.res.PatchPath, out.res.DeliveryPath, out.res.State.TaskStatus, out.res.State.QualityStatus)
	}

	patchCtx, cancel := context.WithTimeout(ctx, sdkReqTimeout)
	defer cancel()

	if h.patchCard != nil && strings.TrimSpace(act.OpenMessageID) != "" && finalCard != "" {
		if err := h.patchCard(patchCtx, act.OpenMessageID, finalCard); err == nil {
			return
		} else {
			slog.Warn("feishu: async card patch failed, falling back to text message",
				"task_id", taskID, "message_id", act.OpenMessageID, "open_id", openID, "error", err)
		}
	}
	if h.sendText != nil && strings.TrimSpace(act.OpenChatID) != "" {
		if err := h.sendText(patchCtx, act.OpenChatID, fallbackText); err != nil {
			slog.Warn("feishu: async export fallback text failed", "task_id", taskID, "chat_id", act.OpenChatID, "error", err)
		}
	}
}

func (h *CardActionHandler) notificationFromDetail(d serve.TaskDetail) serve.Notification {
	st := d.State
	var blocking []serve.BlockingItem
	for _, rev := range d.ActiveReviews {
		for _, f := range rev.Findings {
			if f.Disposition == validator.StatusOpen {
				blocking = append(blocking, serve.BlockingItem{
					Stage:      rev.Stage,
					FindingID:  f.ID,
					AttemptID:  rev.AttemptID,
					ReportPath: rev.ReportPath,
					Severity:   f.Severity,
					Claim:      f.Claim,
				})
			}
		}
	}
	consoleURL := ""
	if h.consoleBaseURL != "" {
		consoleURL = h.consoleBaseURL + "/tasks/" + st.TaskID
	}
	return serve.Notification{
		TaskID:             st.TaskID,
		TransitionSeq:      st.TransitionSeq,
		Stage:              st.CurrentStage,
		Event:              "card_action",
		TaskStatus:         st.TaskStatus,
		QualityStatus:      st.QualityStatus,
		Blocking:           blocking,
		ConsoleURL:         consoleURL,
		CandidateAvailable: st.CandidateAvailable && st.CheckpointSHA != "",
	}
}

func applyExportResult(n serve.Notification, res engine.ExportResult) serve.Notification {
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	n.CandidateAvailable = res.State.CandidateAvailable && res.State.CheckpointSHA != ""
	return n
}

func toastResult(kind, content string) CardActionResult {
	return CardActionResult{
		Toast: &CardToast{Type: kind, Content: content},
	}
}

// NewSDKPatchCardFunc returns a PatchCardFunc calling Feishu's PATCH /im/v1/messages/:message_id API.
func NewSDKPatchCardFunc(client *lark.Client) PatchCardFunc {
	return func(ctx context.Context, openMessageID, cardJSON string) error {
		if client == nil || strings.TrimSpace(openMessageID) == "" {
			return nil
		}
		req := larkim.NewPatchMessageReqBuilder().
			MessageId(openMessageID).
			Body(larkim.NewPatchMessageReqBodyBuilder().
				Content(cardJSON).
				Build()).
			Build()
		resp, err := client.Im.Message.Patch(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu: patch card: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu: patch card failed: code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
}

// NewSDKSendTextFunc returns a SendTextFunc sending a plain-text notification to a chat_id/open_id.
func NewSDKSendTextFunc(client *lark.Client) SendTextFunc {
	return func(ctx context.Context, chatID, text string) error {
		if client == nil || strings.TrimSpace(chatID) == "" {
			return nil
		}
		payload, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		receiveType := receiveIDTypeOpenID
		if strings.HasPrefix(chatID, "oc_") {
			receiveType = receiveIDTypeChatID
		}
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType(receiveType).
			Body(&larkim.CreateMessageReqBody{
				ReceiveId: buildStrPtr(chatID),
				MsgType:   buildStrPtr(larkim.MsgTypeText),
				Content:   buildStrPtr(string(payload)),
			}).
			Build()
		resp, err := client.Im.Message.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu: send text: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu: send text failed: code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
}
