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
	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const defaultExportSyncWait = 1500 * time.Millisecond

// InboundCardAction is the normalized representation of a Feishu card.action.trigger callback,
// keeping security, staleness, and execution logic cleanly testable offline.
type InboundCardAction struct {
	AppID          string
	Tenant         string
	EventID        string
	OpenMessageID  string
	OpenChatID     string
	OperatorOpenID string
	Value          map[string]string
	FormValue      map[string]string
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

// SendCardFunc sends a standalone interactive card message to a chat_id or open_id (e.g. full design preview).
type SendCardFunc func(ctx context.Context, chatID, cardJSON string) error

// CardActionOptions configures optional async/rendering dependencies of CardActionHandler.
type CardActionOptions struct {
	Discussion     *serve.DiscussionService
	ConsoleBaseURL string
	ExportSyncWait time.Duration
	Tracker        serve.AsyncTracker
	TaskChats      serve.TaskChatRegistrar
	HasNotifyChat  bool
	PatchCard      PatchCardFunc
	SendText       SendTextFunc
	SendCard       SendCardFunc
	Now            func() time.Time
}

// CardActionHandler processes Feishu interactive card button callbacks per docs/TECH_DESIGN.md §8.2
// and Q-009: Fail-Closed whitelist, persistent event_id dedupe, transition_seq staleness guard,
// Resume/Export/Cancel/CommitLocal/Preview/DesignFeedback execution, and 3-second timeout protection.
type CardActionHandler struct {
	discussion     *serve.DiscussionService
	allowedOpenIDs map[string]struct{}
	allowedChatIDs map[string]struct{}
	deduper        serve.EventDeduper
	svc            serve.CommandService
	consoleBaseURL string
	exportSyncWait time.Duration
	tracker        serve.AsyncTracker
	taskChats      serve.TaskChatRegistrar
	hasNotifyChat  bool
	patchCard      PatchCardFunc
	sendText       SendTextFunc
	sendCard       SendCardFunc
	now            func() time.Time
}

// NewCardActionHandler builds a CardActionHandler with Fail-Closed operator and chat whitelists.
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
		discussion:     opts.Discussion,
		allowedOpenIDs: openSet,
		allowedChatIDs: chatSet,
		deduper:        deduper,
		svc:            svc,
		consoleBaseURL: strings.TrimRight(strings.TrimSpace(opts.ConsoleBaseURL), "/"),
		exportSyncWait: syncWait,
		tracker:        opts.Tracker,
		taskChats:      opts.TaskChats,
		hasNotifyChat:  opts.HasNotifyChat,
		patchCard:      opts.PatchCard,
		sendText:       opts.SendText,
		sendCard:       opts.SendCard,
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

	if h.svc == nil {
		return toastResult("error", "服务尚未就绪")
	}

	action := strings.TrimSpace(act.Value["fuga_action"])
	if strings.HasPrefix(action, "design_chat_") {
		return h.handleDesignChat(act)
	}
	if strings.HasPrefix(action, "discussion_") {
		return h.handleDiscussion(act)
	}
	var result CardActionResult
	switch action {
	case "task_list", "task_open", "task_more":
		return h.handleTaskMenu(act, eventID, action)
	case "create_task":
		return h.handleCreateTaskCallback(act, eventID, openID)
	case "ignore":
		result = h.handleIgnoreCallback(act, eventID)
	case "design_feedback":
		result = h.handleDesignFeedbackCallback(act, eventID, openID)
	case "preview":
		return h.handlePreviewCallback(act, eventID)
	case "resume", "export", "cancel", "commit_local":
		result = h.handleTaskButtonCallback(act, eventID, openID, action)
	default:
		return toastResult("error", "无效的卡片按钮载荷")
	}
	// Pending async operations will add the navigation when they patch the final card.
	if result.UpdatedCard != nil && (result.Toast == nil || result.Toast.Type != "info") {
		addTaskMenuResultNavigation(result.UpdatedCard, act)
	}
	return result
}

func (h *CardActionHandler) claimEvent(eventID string) (CardActionResult, bool) {
	if eventID == "" || h.deduper == nil {
		return CardActionResult{}, true
	}
	already, cerr := h.deduper.ClaimEvent(eventID)
	if cerr != nil {
		slog.Warn("feishu: failed to persist card event_id dedupe; refusing action", "event_id", eventID, "error", cerr)
		return toastResult("error", fmt.Sprintf("事件去重落盘失败，已拒绝执行：%v", cerr)), false
	}
	if already {
		return toastResult("info", "该操作已处理，请勿重复点击"), false
	}
	return CardActionResult{}, true
}

func (h *CardActionHandler) handleCreateTaskCallback(act InboundCardAction, eventID, openID string) CardActionResult {
	repoAlias := strings.TrimSpace(act.FormValue["repo_alias"])
	goal := strings.TrimSpace(act.FormValue["goal"])
	if repoAlias == "" || goal == "" {
		// Do not claim event_id so the user can fill the missing fields and resubmit on the same card.
		return toastResult("warning", "请选择目标仓库并填写任务目标")
	}

	template := "feature"
	enableDesign := false
	pauseAfterDesign := false
	switch strings.TrimSpace(act.FormValue["mode"]) {
	case "feature_design":
		template = "feature"
		enableDesign = true
	case "feature_design_pause":
		template = "feature"
		enableDesign = true
		pauseAfterDesign = true
	case "bug":
		template = "bug"
	default:
		template = "feature"
	}

	var hookEnv map[string]string
	if targetFiles := strings.TrimSpace(act.FormValue["target_files"]); targetFiles != "" {
		hookEnv = map[string]string{"FUGA_TARGET_FILES": targetFiles}
	}

	req := serve.CreateTaskRequest{
		RepoAlias:        repoAlias,
		Title:            strings.TrimSpace(act.FormValue["title"]),
		BaseRef:          strings.TrimSpace(act.FormValue["base_ref"]),
		Template:         template,
		EnableDesign:     enableDesign,
		PauseAfterDesign: pauseAfterDesign,
		Goal:             goal,
		TestCmd:          strings.TrimSpace(act.FormValue["test_cmd"]),
		HookEnv:          hookEnv,
	}

	// Discussion submission already consumed its owner-bound entry and event atomically.
	if act.Value["fuga_action"] != "discussion_quick_submit" {
		if res, ok := h.claimEvent(eventID); !ok {
			return res
		}
	}
	return h.handleCreateTaskAction(act, openID, req)
}

type createTaskOutcome struct {
	st  state.TaskState
	err error
}

func (h *CardActionHandler) handleCreateTaskAction(act InboundCardAction, openID string, req serve.CreateTaskRequest) CardActionResult {
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan createTaskOutcome, 1)

	run := func(bgCtx context.Context) {
		st, err := h.svc.CreateAndStart(req)
		out := createTaskOutcome{st: st, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			h.finishAsyncCreateTask(bgCtx, act, openID, req, out)
		}
	}

	if h.tracker != nil {
		if !h.tracker.Go(run) {
			return toastResult("error", "服务正在停机，已拒绝创建任务")
		}
	} else {
		go run(context.Background())
	}

	timer := time.NewTimer(h.exportSyncWait)
	defer timer.Stop()
	select {
	case out := <-resCh:
		if out.err == nil && h.taskChats != nil && out.st.TaskID != "" {
			h.taskChats.RegisterTaskChat(out.st.TaskID, strings.TrimSpace(act.OpenChatID), strings.TrimSpace(act.OpenMessageID))
		}
		return h.formatSyncCreateTaskResult(act, req, openID, out)
	case <-timer.C:
		mu.Lock()
		select {
		case out := <-resCh:
			mu.Unlock()
			if out.err == nil && h.taskChats != nil && out.st.TaskID != "" {
				h.taskChats.RegisterTaskChat(out.st.TaskID, strings.TrimSpace(act.OpenChatID), strings.TrimSpace(act.OpenMessageID))
			}
			return h.formatSyncCreateTaskResult(act, req, openID, out)
		default:
			timedOut = true
			mu.Unlock()
		}
		body := formatCreateTaskBody(req, "", "")
		note := fmt.Sprintf("正在初始化隔离仓库并启动任务（操作者：%s · %s），完成后将自动更新…", openID, h.now().Format("15:04:05"))
		return CardActionResult{
			Toast:       &CardToast{Type: "info", Content: "正在初始化隔离仓库并启动任务…"},
			UpdatedCard: BuildCreateTaskResultCard("正在创建 Fuga 任务…", "blue", body, note),
		}
	}
}

func (h *CardActionHandler) formatSyncCreateTaskResult(act InboundCardAction, req serve.CreateTaskRequest, openID string, out createTaskOutcome) CardActionResult {
	if out.err != nil {
		return toastResult("error", fmt.Sprintf("创建任务失败。%s", serve.ActionErrorText(out.err)))
	}
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: "已创建并启动 " + out.st.TaskID},
		UpdatedCard: h.buildCreateSuccessCard(act, req, out.st, openID),
	}
}

func (h *CardActionHandler) finishAsyncCreateTask(ctx context.Context, act InboundCardAction, openID string, req serve.CreateTaskRequest, out createTaskOutcome) {
	var finalCard string
	var fallbackText string
	if out.err != nil {
		body := formatCreateTaskBody(req, out.st.TaskID, "") + fmt.Sprintf("\n**错误**：%s", escapeMarkdown(serve.ActionErrorText(out.err)))
		note := fmt.Sprintf("创建任务失败（操作者：%s · %s）", openID, h.now().Format("15:04:05"))
		finalCard, _ = marshalCard(BuildCreateTaskResultCard("创建任务失败", "red", body, note))
		fallbackText = fmt.Sprintf("创建任务失败（repo=%s）。%s", req.RepoAlias, serve.ActionErrorText(out.err))
	} else {
		if h.taskChats != nil && out.st.TaskID != "" {
			h.taskChats.RegisterTaskChat(out.st.TaskID, strings.TrimSpace(act.OpenChatID), strings.TrimSpace(act.OpenMessageID))
		}
		finalCard, _ = marshalCard(h.buildCreateSuccessCard(act, req, out.st, openID))
		fallbackText = fmt.Sprintf("已创建并启动任务 %s（仓库 %s）", out.st.TaskID, req.RepoAlias)
		if h.consoleBaseURL != "" {
			fallbackText += "\n控制台：" + h.consoleBaseURL + "/tasks/" + out.st.TaskID
		}
	}

	patchCtx, cancel := context.WithTimeout(ctx, sdkReqTimeout)
	defer cancel()

	if h.patchCard != nil && strings.TrimSpace(act.OpenMessageID) != "" && finalCard != "" {
		if err := h.patchCard(patchCtx, act.OpenMessageID, finalCard); err == nil {
			return
		} else {
			slog.Warn("feishu: async create_task card patch failed, falling back to text message",
				"repo", req.RepoAlias, "task_id", out.st.TaskID, "message_id", act.OpenMessageID, "open_id", openID, "error", err)
		}
	}
	if h.sendText != nil && strings.TrimSpace(act.OpenChatID) != "" {
		if err := h.sendText(patchCtx, act.OpenChatID, fallbackText); err != nil {
			slog.Warn("feishu: async create_task fallback text failed",
				"repo", req.RepoAlias, "task_id", out.st.TaskID, "chat_id", act.OpenChatID, "error", err)
		}
	}
}

func (h *CardActionHandler) buildCreateSuccessCard(act InboundCardAction, req serve.CreateTaskRequest, st state.TaskState, openID string) map[string]any {
	consoleURL := ""
	if h.consoleBaseURL != "" && st.TaskID != "" {
		consoleURL = h.consoleBaseURL + "/tasks/" + st.TaskID
	}
	body := formatCreateTaskBody(req, st.TaskID, consoleURL)
	titleText := st.TaskID
	if t := strings.TrimSpace(st.Title); t != "" {
		titleText = truncateRunes(t, 36)
	}
	noteSuffix := "后续进度将在本卡片实时更新。"
	if !h.hasNotifyChat && strings.TrimSpace(act.OpenChatID) == "" {
		noteSuffix = "提示：未配置 notify_chat_id，不会推送阶段通知卡片。"
	}
	note := fmt.Sprintf("已创建并启动（操作者：%s · %s），%s", openID, h.now().Format("15:04:05"), noteSuffix)
	return BuildCreateTaskResultCard(fmt.Sprintf("已创建任务 · %s", titleText), "green", body, note)
}

func formatCreateTaskBody(req serve.CreateTaskRequest, taskID, consoleURL string) string {
	var b strings.Builder
	if taskID != "" {
		b.WriteString(fmt.Sprintf("**任务 ID**：`%s`\n", escapeMarkdown(taskID)))
	}
	if t := strings.TrimSpace(req.Title); t != "" {
		b.WriteString(fmt.Sprintf("**任务标题**：%s\n", escapeMarkdown(t)))
	}
	b.WriteString(fmt.Sprintf("**目标仓库**：`%s`\n", escapeMarkdown(req.RepoAlias)))
	modeLabel := "功能开发"
	switch {
	case req.Template == "bug":
		modeLabel = "缺陷修复"
	case req.EnableDesign && req.PauseAfterDesign:
		modeLabel = "功能开发（设计评审后暂停确认）"
	case req.EnableDesign:
		modeLabel = "功能开发（含设计评审）"
	}
	b.WriteString(fmt.Sprintf("**流程模板**：%s\n", escapeMarkdown(modeLabel)))
	if br := strings.TrimSpace(req.BaseRef); br != "" {
		b.WriteString(fmt.Sprintf("**基线引用**：`%s`\n", escapeMarkdown(br)))
	}
	if tc := strings.TrimSpace(req.TestCmd); tc != "" {
		b.WriteString(fmt.Sprintf("**验证命令**：`%s`\n", escapeMarkdown(tc)))
	}
	if tf := strings.TrimSpace(req.HookEnv["FUGA_TARGET_FILES"]); tf != "" {
		b.WriteString(fmt.Sprintf("**涉及路径**：`%s`\n", escapeMarkdown(tf)))
	}
	b.WriteString(fmt.Sprintf("**任务目标**：%s", escapeMarkdown(truncateRunes(req.Goal, 200))))
	if isAbsoluteURL(consoleURL) {
		b.WriteString("\n\n[打开控制台](" + consoleURL + ")")
	}
	return b.String()
}

func (h *CardActionHandler) handleIgnoreCallback(act InboundCardAction, eventID string) CardActionResult {
	taskID := strings.TrimSpace(act.Value["task_id"])
	seqRaw := strings.TrimSpace(act.Value["transition_seq"])
	if taskID == "" || seqRaw == "" {
		return toastResult("error", "无效的卡片按钮载荷")
	}
	cardSeq, err := strconv.ParseInt(seqRaw, 10, 64)
	if err != nil || cardSeq < 0 {
		return toastResult("error", "无效的卡片版本号")
	}

	detail, err := h.svc.TaskDetail(taskID)
	if err != nil {
		return toastResult("error", fmt.Sprintf("查询任务 %s 失败。%s", taskID, serve.ActionErrorText(err)))
	}
	notif := h.notificationFromDetail(detail)
	if detail.State.TransitionSeq != cardSeq {
		note := fmt.Sprintf("卡片已过期（卡片 seq=%d，当前 seq=%d），操作已忽略。", cardSeq, detail.State.TransitionSeq)
		return CardActionResult{
			Toast:       &CardToast{Type: "warning", Content: fmt.Sprintf("卡片已过期（当前 seq=%d），请查看最新状态", detail.State.TransitionSeq)},
			UpdatedCard: BuildCardObject(notif, note),
		}
	}

	rawTarget := strings.TrimSpace(act.FormValue["finding_target"])
	attemptID, findingID, hasSep := strings.Cut(rawTarget, "|")
	attemptID = strings.TrimSpace(attemptID)
	findingID = strings.TrimSpace(findingID)
	reason := strings.TrimSpace(act.FormValue["reason"])
	if !hasSep || attemptID == "" || findingID == "" || reason == "" {
		// Do not claim event_id or replace card so user can complete the form and retry.
		return toastResult("warning", "请选择阻塞项并填写忽略原因")
	}

	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}

	if _, err := h.svc.Ignore(taskID, attemptID, findingID, reason); err != nil {
		return toastResult("error", fmt.Sprintf("忽略失败。%s", serve.ActionErrorText(err)))
	}

	updatedDetail, err := h.svc.TaskDetail(taskID)
	if err != nil {
		return toastResult("success", fmt.Sprintf("已忽略 %s，但刷新卡片失败。%s", findingID, serve.ActionErrorText(err)))
	}
	updatedNotif := h.notificationFromDetail(updatedDetail)
	if len(updatedNotif.Blocking) > 0 {
		return CardActionResult{
			Toast:       &CardToast{Type: "success", Content: fmt.Sprintf("已忽略 %s，剩余 %d 条阻塞项", findingID, len(updatedNotif.Blocking))},
			UpdatedCard: BuildCardObject(updatedNotif, ""),
		}
	}
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: fmt.Sprintf("已忽略 %s，所有阻塞项已清空，可点击恢复任务", findingID)},
		UpdatedCard: BuildCardObject(updatedNotif, ""),
	}
}

func (h *CardActionHandler) handleDesignFeedbackCallback(act InboundCardAction, eventID, openID string) CardActionResult {
	taskID := strings.TrimSpace(act.Value["task_id"])
	seqRaw := strings.TrimSpace(act.Value["transition_seq"])
	if taskID == "" || seqRaw == "" {
		return toastResult("error", "无效的卡片按钮载荷")
	}
	cardSeq, err := strconv.ParseInt(seqRaw, 10, 64)
	if err != nil || cardSeq < 0 {
		return toastResult("error", "无效的卡片版本号")
	}

	detail, err := h.svc.TaskDetail(taskID)
	if err != nil {
		return toastResult("error", fmt.Sprintf("查询任务 %s 失败。%s", taskID, serve.ActionErrorText(err)))
	}
	notif := h.notificationFromDetail(detail)
	if detail.State.TransitionSeq != cardSeq {
		note := fmt.Sprintf("卡片已过期（卡片 seq=%d，当前 seq=%d），操作已忽略。", cardSeq, detail.State.TransitionSeq)
		return CardActionResult{
			Toast:       &CardToast{Type: "warning", Content: fmt.Sprintf("卡片已过期（当前 seq=%d），请查看最新状态", detail.State.TransitionSeq)},
			UpdatedCard: BuildCardObject(notif, note),
		}
	}

	feedback := strings.TrimSpace(act.FormValue["feedback"])
	if feedback == "" {
		// Do not claim event_id or replace card so user can fill feedback and retry.
		return toastResult("warning", "请填写设计修改意见")
	}
	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}
	if err := h.svc.SubmitDecisionAndResume(taskID, feedback); err != nil {
		return toastResult("error", fmt.Sprintf("提交设计意见失败。%s", serve.ActionErrorText(err)))
	}
	note := fmt.Sprintf("已写入设计意见并触发重写设计（操作者：%s · %s）：%s",
		openID, h.now().Format("15:04:05"), truncateRunes(feedback, 100))
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: "已提交设计意见，正在重写设计稿"},
		UpdatedCard: BuildCardObject(notif, note),
	}
}

const previewDisabledText = "此预览已停用。请在「任务列表」打开任务查看结论，或前往控制台查看详细证据。"

func (h *CardActionHandler) handlePreviewCallback(act InboundCardAction, eventID string) CardActionResult {
	taskID := strings.TrimSpace(act.Value["task_id"])
	kind := strings.ToLower(strings.TrimSpace(act.Value["kind"]))
	switch kind {
	case "diff", "delivery", "logs":
		return toastResult("info", previewDisabledText)
	case "design":
		if taskID == "" {
			return toastResult("error", "无效的预览按钮载荷")
		}
	default:
		return toastResult("error", "无效的预览按钮载荷")
	}
	targetChat := strings.TrimSpace(act.OpenChatID)
	if targetChat == "" {
		targetChat = strings.TrimSpace(act.OperatorOpenID)
	}
	if targetChat == "" || (h.sendCard == nil && h.sendText == nil) {
		return toastResult("warning", "当前无法向聊天发送预览")
	}
	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}

	title := taskID + " · 设计稿"
	sendAll := func(bgCtx context.Context) {
		content, err := h.svc.TaskDesignPreview(taskID)
		if err != nil {
			content = "读取内容失败。" + serve.ActionErrorText(err)
		}
		chunks := splitTextChunks(content, serve.DesignPreviewPageRunes)
		for idx, chunk := range chunks {
			sendCtx, cancel := context.WithTimeout(bgCtx, sdkReqTimeout)
			note := fmt.Sprintf("第 %d/%d 段", idx+1, len(chunks))
			if len(chunks) == 1 {
				note = "完整内容"
			}
			sent := false
			if h.sendCard != nil {
				if cardJSON, merr := BuildDocumentPreviewCard(title, chunk, note); merr == nil {
					if serr := h.sendCard(sendCtx, targetChat, cardJSON); serr == nil {
						sent = true
					} else {
						slog.Warn("feishu: send preview card failed, falling back to text",
							"task_id", taskID, "chunk", idx+1, "error", serr)
					}
				}
			}
			if !sent && h.sendText != nil {
				text := fmt.Sprintf("%s（%s）\n\n%s", title, note, chunk)
				if serr := h.sendText(sendCtx, targetChat, text); serr != nil {
					slog.Warn("feishu: send preview text failed",
						"task_id", taskID, "chunk", idx+1, "error", serr)
				}
			}
			cancel()
		}
	}

	if h.tracker != nil {
		if !h.tracker.Go(sendAll) {
			return toastResult("error", "服务正在停机，暂无法发送预览")
		}
	} else {
		go sendAll(context.Background())
	}

	// Keep the original confirmation/completion card intact so the user can act right after reading.
	return toastResult("info", "正在向当前聊天发送设计稿")
}

func splitTextChunks(s string, maxRunes int) []string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return []string{"（内容为空）"}
	}
	var chunks []string
	var cur strings.Builder
	curLen := 0
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, strings.TrimRight(cur.String(), "\n"))
			cur.Reset()
			curLen = 0
		}
	}
	for _, line := range strings.Split(s, "\n") {
		lineRunes := []rune(line)
		if len(lineRunes) > maxRunes {
			flush()
			for len(lineRunes) > maxRunes {
				chunks = append(chunks, string(lineRunes[:maxRunes]))
				lineRunes = lineRunes[maxRunes:]
			}
			if len(lineRunes) > 0 {
				cur.WriteString(string(lineRunes))
				curLen = len(lineRunes)
			}
			continue
		}
		if curLen > 0 && curLen+1+len(lineRunes) > maxRunes {
			flush()
		}
		if curLen > 0 {
			cur.WriteByte('\n')
			curLen++
		}
		cur.WriteString(line)
		curLen += len(lineRunes)
	}
	flush()
	if len(chunks) == 0 {
		return []string{s}
	}
	return chunks
}

func (h *CardActionHandler) handleTaskButtonCallback(act InboundCardAction, eventID, openID, action string) CardActionResult {
	taskID := strings.TrimSpace(act.Value["task_id"])
	seqRaw := strings.TrimSpace(act.Value["transition_seq"])
	forceRaw := strings.ToLower(strings.TrimSpace(act.Value["force"]))
	if taskID == "" || seqRaw == "" {
		return toastResult("error", "无效的卡片按钮载荷")
	}
	cardSeq, err := strconv.ParseInt(seqRaw, 10, 64)
	if err != nil || cardSeq < 0 {
		return toastResult("error", "无效的卡片版本号")
	}
	force := forceRaw == "true" || forceRaw == "1"

	detail, err := h.svc.TaskDetail(taskID)
	if err != nil {
		return toastResult("error", fmt.Sprintf("查询任务 %s 失败。%s", taskID, serve.ActionErrorText(err)))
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

	resumeOpts := engine.ResumeOptions{}
	commitOpts := engine.CommitOptions{}
	switch action {
	case "resume":
		fromStage := strings.TrimSpace(act.FormValue["from_stage"])
		if fromStage == "auto" {
			fromStage = ""
		}
		if fromStage != "" && !state.IsValidStage(fromStage) {
			return toastResult("warning", "请选择有效的恢复阶段")
		}
		rebind := strings.TrimSpace(act.FormValue["rebind_models"])
		if rebind != "" && rebind != "false" && rebind != "true" {
			return toastResult("warning", "请选择有效的模型选项")
		}
		resumeOpts = engine.ResumeOptions{FromStage: fromStage, RebindModels: rebind == "true"}
	case "commit_local":
		mode := strings.TrimSpace(act.FormValue["mode"])
		if mode == "" {
			mode = strings.ToLower(strings.TrimSpace(act.Value["mode"]))
		}
		branch := strings.TrimSpace(act.FormValue["branch"])
		if (mode != "" && mode != "merge" && mode != "branch") || (branch != "" && mode != "branch") {
			return toastResult("warning", "请先选择新建本地分支，再填写分支名")
		}
		commitOpts = engine.CommitOptions{
			NewBranch: mode == "branch",
			Branch:    branch,
			Message:   strings.TrimSpace(act.FormValue["message"]),
		}
	}

	// Atomically persist event_id BEFORE any write side effects.
	if res, ok := h.claimEvent(eventID); !ok {
		return res
	}

	switch action {
	case "resume":
		return h.handleResumeAction(taskID, openID, notif, resumeOpts)
	case "export":
		return h.handleExportAction(act, taskID, openID, force, notif)
	case "cancel":
		return h.handleCancelAction(taskID, openID, notif)
	case "commit_local":
		return h.handleCommitLocalAction(act, taskID, openID, commitOpts, notif)
	default:
		return toastResult("error", "不支持的卡片动作")
	}
}

func (h *CardActionHandler) handleCancelAction(taskID, openID string, notif serve.Notification) CardActionResult {
	if err := h.svc.Cancel(taskID); err != nil {
		return toastResult("error", fmt.Sprintf("中止任务失败。%s", serve.ActionErrorText(err)))
	}
	note := fmt.Sprintf("已请求中止任务 %s（操作者：%s · %s）", taskID, openID, h.now().Format("15:04:05"))
	return CardActionResult{
		Toast:       &CardToast{Type: "warning", Content: "正在中止任务 " + taskID},
		UpdatedCard: BuildProgressCardObject(notif, note),
	}
}

type commitLocalOutcome struct {
	res    engine.CommitResult
	err    error
	finish func(int64, string)
}

func (out commitLocalOutcome) acknowledge(ok bool) {
	if out.finish == nil {
		return
	}
	if ok && out.err == nil && !out.res.AlreadyCommitted {
		out.finish(out.res.State.TransitionSeq, out.res.CommitSHA)
	} else {
		out.finish(0, "")
	}
}

func (h *CardActionHandler) handleCommitLocalAction(act InboundCardAction, taskID, openID string, opts engine.CommitOptions, notif serve.Notification) CardActionResult {
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan commitLocalOutcome, 1)

	run := func(bgCtx context.Context) {
		var out commitLocalOutcome
		if h.taskChats != nil {
			out.finish = h.taskChats.BeginDelivery(taskID, act.OpenChatID, openID)
		}
		out.res, out.err = h.svc.CommitLocal(taskID, opts)
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			out.acknowledge(h.finishAsyncCommitLocal(bgCtx, act, taskID, openID, notif, out))
		}
	}

	if h.tracker != nil {
		if !h.tracker.Go(run) {
			return toastResult("error", "服务正在停机，已拒绝本地提交")
		}
	} else {
		go run(context.Background())
	}

	timer := time.NewTimer(h.exportSyncWait)
	defer timer.Stop()
	select {
	case out := <-resCh:
		return h.formatSyncCommitLocalResult(notif, out)
	case <-timer.C:
		mu.Lock()
		select {
		case out := <-resCh:
			mu.Unlock()
			return h.formatSyncCommitLocalResult(notif, out)
		default:
			timedOut = true
			mu.Unlock()
		}
		note := fmt.Sprintf("正在执行本地提交（操作者：%s · %s，不执行 push），完成后将自动更新…", openID, h.now().Format("15:04:05"))
		return CardActionResult{
			Toast:       &CardToast{Type: "info", Content: "已受理本地提交，正在写入原仓库…"},
			UpdatedCard: BuildCardObject(notif, note),
		}
	}
}

func (h *CardActionHandler) formatSyncCommitLocalResult(notif serve.Notification, out commitLocalOutcome) CardActionResult {
	defer out.acknowledge(true)
	if out.err != nil {
		return toastResult("error", fmt.Sprintf("本地提交失败。%s", serve.ActionErrorText(out.err)))
	}
	updatedNotif := applyCommitResult(notif, out.res)
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: fmt.Sprintf("已本地提交至 %s（未 push）", out.res.Branch)},
		UpdatedCard: BuildCardObject(updatedNotif, ""),
	}
}

func (h *CardActionHandler) finishAsyncCommitLocal(ctx context.Context, act InboundCardAction, taskID, openID string, notif serve.Notification, out commitLocalOutcome) bool {
	var finalCard string
	var fallbackText string
	if out.err != nil {
		note := fmt.Sprintf("本地提交失败（%s）。%s", h.now().Format("15:04:05"), serve.ActionErrorText(out.err))
		finalCard, _ = resolvedTaskActionCard(act, notif, note)
		fallbackText = fmt.Sprintf("任务 %s 本地提交失败。%s", taskID, serve.ActionErrorText(out.err))
	} else {
		updatedNotif := applyCommitResult(notif, out.res)
		finalCard, _ = resolvedTaskActionCard(act, updatedNotif, "")
		fallbackText = commitText(out.res)
	}

	patchCtx, cancel := context.WithTimeout(ctx, sdkReqTimeout)
	defer cancel()

	if h.patchCard != nil && strings.TrimSpace(act.OpenMessageID) != "" && finalCard != "" {
		if err := h.patchCard(patchCtx, act.OpenMessageID, finalCard); err == nil {
			return true
		} else {
			slog.Warn("feishu: async commit card patch failed, falling back to text message",
				"task_id", taskID, "message_id", act.OpenMessageID, "open_id", openID, "error", err)
		}
	}
	if h.sendText != nil && strings.TrimSpace(act.OpenChatID) != "" {
		textCtx, stop := context.WithTimeout(ctx, sdkReqTimeout)
		defer stop()
		if err := h.sendText(textCtx, act.OpenChatID, fallbackText); err != nil {
			slog.Warn("feishu: async commit fallback text failed", "task_id", taskID, "chat_id", act.OpenChatID, "error", err)
			return false
		}
		return true
	}
	return false
}

func applyCommitResult(n serve.Notification, res engine.CommitResult) serve.Notification {
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	n.VerificationConclusion = serve.VerificationConclusionForState(res.State)
	n.DeliveryModeLabel = res.Mode
	n.DeliveryBranch = res.Branch
	n.DeliveryCommitSHA = res.CommitSHA
	return n
}

func (h *CardActionHandler) handleResumeAction(
	taskID, openID string, notif serve.Notification, opts engine.ResumeOptions,
) CardActionResult {
	if err := h.svc.StartResumeWithOptions(taskID, opts); err != nil {
		return toastResult("error", fmt.Sprintf("恢复被拒绝。%s", serve.ActionErrorText(err)))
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
		return toastResult("error", fmt.Sprintf("导出失败。%s", serve.ActionErrorText(out.err)))
	}
	updatedNotif := applyExportResult(notif, out.res)
	note := exportText(out.res.State.TaskID, out.res)
	return CardActionResult{
		Toast:       &CardToast{Type: "success", Content: fmt.Sprintf("导出成功（%s）", qualityStatus(out.res.State.QualityStatus))},
		UpdatedCard: BuildCardObject(updatedNotif, note),
	}
}

func (h *CardActionHandler) finishAsyncExport(ctx context.Context, act InboundCardAction, taskID, openID string, notif serve.Notification, out exportOutcome) {
	var finalCard string
	var fallbackText string
	if out.err != nil {
		note := fmt.Sprintf("导出失败（%s）。%s", h.now().Format("15:04:05"), serve.ActionErrorText(out.err))
		finalCard, _ = resolvedTaskActionCard(act, notif, note)
		fallbackText = fmt.Sprintf("任务 %s 导出失败。%s", taskID, serve.ActionErrorText(out.err))
	} else {
		updatedNotif := applyExportResult(notif, out.res)
		note := exportText(taskID, out.res)
		finalCard, _ = resolvedTaskActionCard(act, updatedNotif, note)
		fallbackText = exportText(taskID, out.res)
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
	consoleURL := ""
	if h.consoleBaseURL != "" {
		consoleURL = h.consoleBaseURL + "/tasks/" + st.TaskID
	}
	n := serve.Notification{
		TaskID:             st.TaskID,
		TaskTitle:          st.Title,
		TransitionSeq:      st.TransitionSeq,
		Stage:              st.CurrentStage,
		Event:              "card_action",
		TaskStatus:         st.TaskStatus,
		QualityStatus:      st.QualityStatus,
		Blocking:           d.OpenBlockingItems(),
		ConsoleURL:         consoleURL,
		CandidateAvailable: st.CandidateAvailable && st.CheckpointSHA != "",
	}
	serve.PopulateNotificationFromState("", st, &n, func(string) bool { return d.ActiveJob })
	n.VerificationConclusion = serve.VerificationConclusionForState(st)
	n.DesignChat = h.discussion != nil
	return n
}

func applyExportResult(n serve.Notification, res engine.ExportResult) serve.Notification {
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	n.VerificationConclusion = serve.VerificationConclusionForState(res.State)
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

// NewSDKSendCardFunc returns a SendCardFunc sending an interactive card message to a chat_id/open_id.
func NewSDKSendCardFunc(client *lark.Client) SendCardFunc {
	return func(ctx context.Context, chatID, cardJSON string) error {
		if client == nil || strings.TrimSpace(chatID) == "" {
			return nil
		}
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType(receiveIDTypeFor(chatID)).
			Body(&larkim.CreateMessageReqBody{
				ReceiveId: buildStrPtr(chatID),
				MsgType:   buildStrPtr(larkim.MsgTypeInteractive),
				Content:   buildStrPtr(cardJSON),
			}).
			Build()
		resp, err := client.Im.Message.Create(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu: send card: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu: send card failed: code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
}

func commitText(res engine.CommitResult) string {
	modeLabel := "本地合并提交"
	if res.Mode == engine.CommitModeBranch {
		modeLabel = "新建本地分支"
	}
	prefix := fmt.Sprintf("任务 %s %s成功（未 push）", res.State.TaskID, modeLabel)
	if res.AlreadyCommitted {
		prefix = fmt.Sprintf("任务 %s 当前快照已完成%s（幂等返回，未 push）", res.State.TaskID, modeLabel)
	}
	nextHint := "可点击「新建任务」开启下一轮本地迭代。"
	if res.Mode == engine.CommitModeBranch {
		nextHint = fmt.Sprintf("新建迭代任务时可将基线引用填为 %s。", res.Branch)
	}
	return fmt.Sprintf("%s\n分支：%s\n提交：%s\n说明：%s\n%s",
		prefix, res.Branch, shortCommitSHA(res.CommitSHA), res.CommitMessage, nextHint)
}

func taskStatus(value string) string {
	return presentation.WithRaw(presentation.TaskStatusLabel(value), value)
}

func qualityStatus(value string) string {
	return presentation.WithRaw(presentation.QualityStatusLabel(value), value)
}

func exportText(taskID string, result engine.ExportResult) string {
	return fmt.Sprintf(
		"任务 %s 导出成功\n补丁：%s\n交付报告：%s\n任务状态 %s | 质量结论 %s",
		taskID, result.PatchPath, result.DeliveryPath,
		taskStatus(result.State.TaskStatus), qualityStatus(result.State.QualityStatus),
	)
}
