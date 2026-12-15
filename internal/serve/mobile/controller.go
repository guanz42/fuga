package mobile

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const defaultSyncActionWait = 1500 * time.Millisecond

// ControllerOptions configures the channel-agnostic InteractionController.
type ControllerOptions struct {
	Router         *ChannelRouter
	Deduper        serve.EventDeduper
	Actions        serve.CommandService
	Routes         serve.TaskRouteRegistrar
	Tokens         serve.ActionTokenStore
	Discussion     *serve.DiscussionService
	Tracker        serve.AsyncTracker
	Handoff        serve.HandoffIssuer
	ConsoleBaseURL string
	SyncWait       time.Duration
	Now            func() time.Time
}

// InteractionController implements InboundSink and centralizes all channel-agnostic mobile UX:
//   - Fail-Closed allowlists (per channel)
//   - Channel-namespaced persistent event deduplication
//   - Opaque short token resolution (ActionCodec)
//   - Capability degradation (two-step inline confirm & conversational micro-wizards)
//   - Self-healing stale card refresh (when transition_seq lags)
//   - Smart post-ignore resume continuity
//   - Bounded sync callback window + async in-place card patch / text fallback
type InteractionController struct {
	router         *ChannelRouter
	deduper        serve.EventDeduper
	svc            serve.CommandService
	routes         serve.TaskRouteRegistrar
	codec          *ActionCodec
	capability     *CapabilityAdapter
	discussion     *serve.DiscussionService
	tracker        serve.AsyncTracker
	handoff        serve.HandoffIssuer
	consoleBaseURL string
	syncWait       time.Duration
	now            func() time.Time
}

func NewInteractionController(opts ControllerOptions) *InteractionController {
	wait := opts.SyncWait
	if wait <= 0 {
		wait = defaultSyncActionWait
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &InteractionController{
		router:         opts.Router,
		deduper:        opts.Deduper,
		svc:            opts.Actions,
		routes:         opts.Routes,
		codec:          NewActionCodec(opts.Tokens),
		capability:     NewCapabilityAdapter(),
		discussion:     opts.Discussion,
		tracker:        opts.Tracker,
		handoff:        opts.Handoff,
		consoleBaseURL: strings.TrimRight(strings.TrimSpace(opts.ConsoleBaseURL), "/"),
		syncWait:       wait,
		now:            nowFn,
	}
}

// Codec exposes the controller's ActionCodec so adapters with byte-limited callbacks (e.g. Telegram)
// can encode CardDoc button payloads safely.
func (c *InteractionController) Codec() *ActionCodec { return c.codec }

func namespacedEventID(ch ChannelID, eventID string) string {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return ""
	}
	return string(ch) + ":" + eventID
}

func toast(kind, content string) ActionResponse {
	return ActionResponse{Toast: &ActionToast{Type: kind, Content: content}}
}

func (c *InteractionController) authorize(ch ChannelID, userID, chatID string, requireChat bool) (config.ChannelConfig, ChannelAdapter, *ActionResponse) {
	if c.router == nil {
		r := toast("error", "服务尚未就绪")
		return config.ChannelConfig{}, nil, &r
	}
	cfg, adapter, ok := c.router.Get(ch)
	if !ok || !cfg.Enabled {
		r := toast("error", "渠道未启用")
		return config.ChannelConfig{}, nil, &r
	}
	if len(cfg.Allowlist.Users) == 0 {
		slog.Info("mobile: action rejected (allowlist.users is empty)", "channel", ch, "user", userID)
		r := toast("warning", "远程遥控未启用：请在全局配置设置 remote.channels[].allowlist.users")
		return cfg, adapter, &r
	}
	if !cfg.AllowsUser(userID) {
		slog.Warn("mobile: action rejected (operator not in allowlist)", "channel", ch, "user", userID, "chat", chatID)
		r := toast("error", "无权限：当前操作者不在白名单内")
		return cfg, adapter, &r
	}
	if len(cfg.Allowlist.Chats) > 0 {
		if requireChat && !cfg.AllowsChat(chatID) {
			slog.Warn("mobile: action rejected (chat not in allowlist)", "channel", ch, "user", userID, "chat", chatID)
			r := toast("error", "无权限：当前会话不在白名单内")
			return cfg, adapter, &r
		}
		if !requireChat && chatID != "" && !cfg.AllowsChat(chatID) {
			r := toast("error", "无权限：当前会话不在白名单内")
			return cfg, adapter, &r
		}
	}
	return cfg, adapter, nil
}

func (c *InteractionController) claimEvent(ch ChannelID, eventID string) (ActionResponse, bool) {
	nsID := namespacedEventID(ch, eventID)
	if nsID == "" || c.deduper == nil {
		return ActionResponse{}, true
	}
	already, err := c.deduper.ClaimEvent(nsID)
	if err != nil {
		slog.Warn("mobile: failed to persist event dedupe; refusing action", "event_id", nsID, "error", err)
		return toast("error", fmt.Sprintf("事件去重落盘失败，已拒绝执行：%v", err)), false
	}
	if already {
		return toast("info", "该操作已处理，请勿重复点击"), false
	}
	return ActionResponse{}, true
}

// OnMenu handles persistent bot menu / slash command triggers ("new" | "list" | "repos" | "help").
func (c *InteractionController) OnMenu(_ context.Context, ev InboundMenuEvent) error {
	key := strings.TrimSpace(ev.Key)
	switch key {
	case "new", "list", "repos", "help":
	default:
		return nil
	}
	cfg, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, false)
	if denied != nil {
		return nil
	}
	if len(cfg.Allowlist.Chats) > 0 && ev.Route.ChatID == "" {
		slog.Warn("mobile: bot menu ignored because allowlist.chats requires chat_id", "channel", ev.Principal.ChannelID, "event_id", ev.EventID)
		return nil
	}
	if c.svc == nil || c.deduper == nil || c.tracker == nil {
		return nil
	}

	target := ev.Route
	if target.ChannelID == "" {
		target.ChannelID = adapter.ID()
	}
	if target.ChatID == "" {
		target.ChatID = ev.Principal.UserID
	}

	var send func(context.Context) error
	switch key {
	case "new":
		owner := principalToOwner(ev.Principal, ev.Route.ChatID)
		if c.discussion != nil && !c.discussion.Allows(owner) {
			return nil
		}
		aliases := c.svc.AllowedRepoAliases()
		if len(aliases) == 0 {
			send = func(ctx context.Context) error {
				_, err := adapter.SendText(ctx, target, "尚未配置可用于建单的仓库。请在全局 ~/.fuga/config.json 配置 remote.allowed_repos。", "")
				return err
			}
		} else if c.discussion != nil {
			send = func(ctx context.Context) error {
				return c.discussion.Entry(ctx, owner)
			}
		} else {
			send = func(ctx context.Context) error {
				doc := BuildCreateTaskCardDoc(aliases, "create_task", false)
				_, err := adapter.Send(ctx, target, doc, "")
				return err
			}
		}
	case "list":
		send = func(ctx context.Context) error {
			var pending []serve.TaskSummary
			if c.discussion != nil {
				owner := principalToOwner(ev.Principal, ev.Route.ChatID)
				pending = c.discussion.PendingTasks(&owner)
			}
			tasks, err := c.svc.ListTasks()
			if err != nil {
				return err
			}
			doc := BuildTaskListCardDoc(serve.MergeTaskStages(tasks, pending), 0, "all")
			_, err = adapter.Send(ctx, target, doc, "")
			return err
		}
	case "repos":
		send = func(ctx context.Context) error {
			_, err := adapter.SendText(ctx, target, c.reposMenuText(), "")
			return err
		}
	case "help":
		send = func(ctx context.Context) error {
			_, err := adapter.SendText(ctx, target, c.helpMenuText(), "")
			return err
		}
	}

	nsID := namespacedEventID(ev.Principal.ChannelID, ev.EventID)
	c.tracker.Go(func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		already, err := c.deduper.ClaimEvent(nsID)
		if err != nil || already {
			return
		}
		callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
		defer cancel()
		if err := send(callCtx); err != nil {
			slog.Warn("mobile: menu reply failed", "channel", ev.Principal.ChannelID, "key", key, "error", err)
		}
	})
	return nil
}

// OnText handles authorized direct-chat text for active micro-wizards and requirement/design discussion.
func (c *InteractionController) OnText(ctx context.Context, ev InboundTextEvent) error {
	_, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, true)
	if denied != nil {
		return nil
	}
	if doc, consumed := c.capability.ReceiveWizardText(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, ev.Text); consumed {
		if c.tracker != nil {
			c.tracker.Go(func(bg context.Context) {
				callCtx, cancel := context.WithTimeout(bg, perChannelDispatchTimeout)
				defer cancel()
				_, _ = adapter.Send(callCtx, ev.Route, doc, "")
			})
		}
		return nil
	}
	if c.discussion == nil {
		return nil
	}
	owner := principalToOwner(ev.Principal, ev.Route.ChatID)
	return c.discussion.ReceiveText(ctx, owner, ev.EventID, ev.MessageID, ev.ParentID, ev.Text, ev.SentAt)
}

// OnAction executes the unified card/button callback pipeline across all IM channels.
func (c *InteractionController) OnAction(ctx context.Context, ev InboundActionEvent) ActionResponse {
	nsID := namespacedEventID(ev.Principal.ChannelID, ev.EventID)
	if nsID != "" && c.deduper != nil && c.deduper.HasProcessedEvent(nsID) {
		return toast("info", "该操作已处理，请勿重复点击")
	}

	cfg, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, true)
	if denied != nil {
		return *denied
	}
	if c.svc == nil {
		return toast("error", "服务尚未就绪")
	}

	// Resolve compact/opaque token when provided by byte-constrained adapters.
	values := maps.Clone(ev.Values)
	if values == nil {
		values = map[string]string{}
	}
	action := strings.TrimSpace(ev.Action)
	if ev.Token != "" {
		resolved, ok := c.codec.Resolve(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, ev.Token)
		if !ok {
			return toast("warning", "操作已过期或无效，请刷新任务卡片")
		}
		action = resolved.Action
		maps.Copy(values, resolved.Params)
	}
	if action == "" {
		action = strings.TrimSpace(values["fuga_action"])
	}
	ev.Action = action
	ev.Values = values
	if ev.Form == nil {
		ev.Form = map[string]string{}
	}

	// Handle micro-wizard navigation callbacks.
	if strings.HasPrefix(action, "wizard_") {
		return c.handleWizardAction(ctx, ev, cfg, adapter)
	}
	if action == "create_form_toggle" {
		if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
			return res
		}
		submitAction := strings.TrimSpace(ev.Values["submit_action"])
		if submitAction == "" {
			submitAction = "create_task"
		}
		doc := BuildCreateTaskCardDoc(c.svc.AllowedRepoAliases(), submitAction, ev.Values["advanced"] == "1")
		return ActionResponse{UpdatedDoc: &doc}
	}
	if strings.HasPrefix(action, "design_chat_") {
		return c.handleDesignChat(ev)
	}
	if strings.HasPrefix(action, "discussion_") {
		return c.handleDiscussion(ev, cfg, adapter)
	}

	var res ActionResponse
	switch action {
	case "task_list", "task_open", "task_more":
		return c.handleTaskMenu(ev, action)
	case "create_task":
		return c.handleCreateTaskCallback(ev, cfg, adapter)
	case "ignore":
		res = c.handleIgnoreCallback(ev)
	case "design_feedback":
		res = c.handleDesignFeedbackCallback(ev)
	case "preview":
		return c.handlePreviewCallback(ev, adapter)
	case "resume", "export", "cancel", "commit_local":
		res = c.handleTaskButtonCallback(ev, cfg, adapter, action)
	default:
		return toast("error", "无效的卡片按钮载荷")
	}

	if res.UpdatedDoc != nil && (res.Toast == nil || res.Toast.Type != "info") {
		appendResultNavigation(res.UpdatedDoc, ev)
	}
	return res
}

func (c *InteractionController) handleWizardAction(ctx context.Context, ev InboundActionEvent, cfg config.ChannelConfig, adapter ChannelAdapter) ActionResponse {
	op := strings.TrimPrefix(ev.Action, "wizard_")
	doc, submit, values, cancelled, ok := c.capability.ApplyWizardChoice(
		ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, op, ev.Values["value"],
	)
	if !ok {
		return toast("warning", "当前填写会话已过期，请重新打开操作入口")
	}
	if cancelled {
		return ActionResponse{Toast: &ActionToast{Type: "info", Content: "已取消"}, UpdatedDoc: &doc}
	}
	if submit != nil {
		ev.Action = submit.Action
		ev.Values = maps.Clone(submit.Params)
		ev.Form = values
		return c.OnAction(ctx, ev)
	}
	_ = cfg
	_ = adapter
	return ActionResponse{UpdatedDoc: &doc}
}

func (c *InteractionController) handleTaskMenu(ev InboundActionEvent, action string) ActionResponse {
	page, err := strconv.Atoi(ev.Values["menu_page"])
	if err != nil || page < 0 {
		page = 0
	}
	filter := normalizeTaskListFilter(ev.Values["menu_filter"])

	var doc CardDoc
	switch action {
	case "task_list":
		var pending []serve.TaskSummary
		if c.discussion != nil && ev.Route.ChatID != "" {
			owner := principalToOwner(ev.Principal, ev.Route.ChatID)
			pending = c.discussion.PendingTasks(&owner)
		}
		tasks, err := c.svc.ListTasks()
		if err != nil {
			return toast("error", "读取任务列表失败。"+serve.ActionErrorText(err))
		}
		doc = BuildTaskListCardDoc(serve.MergeTaskStages(tasks, pending), page, filter)
	case "task_open", "task_more":
		taskID := strings.TrimSpace(ev.Values["task_id"])
		detail, err := c.svc.TaskDetail(taskID)
		if err != nil {
			return toast("error", "读取任务状态失败。"+serve.ActionErrorText(err))
		}
		n := c.notificationFromDetail(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
		doc = BuildTaskCardDoc(n, "", &detail, page, action == "task_more")
		if src := detail.State.DiscussionSource; src != nil && c.discussion != nil && c.discussion.HasRecord(principalToOwner(ev.Principal, ev.Route.ChatID), *src) {
			doc.Actions = append(doc.Actions, ActionGroup{
				Buttons: []ButtonSpec{{
					Label: "查看原需求讨论",
					Style: "default",
					Payload: ActionPayload{
						Action: "discussion_inspect",
						Params: map[string]string{
							"discussion_id": src.ID,
							"menu_page":     strconv.Itoa(page),
							"menu_filter":   filter,
						},
					},
				}},
			})
		}
	}
	if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
		return res
	}
	return ActionResponse{UpdatedDoc: &doc}
}

func (c *InteractionController) handleCreateTaskCallback(ev InboundActionEvent, cfg config.ChannelConfig, adapter ChannelAdapter) ActionResponse {
	repoAlias := strings.TrimSpace(ev.Form["repo_alias"])
	goal := strings.TrimSpace(ev.Form["goal"])
	if repoAlias == "" || goal == "" {
		return toast("warning", "请选择目标仓库并填写任务目标")
	}

	template := "feature"
	enableDesign := false
	pauseAfterDesign := false
	switch strings.TrimSpace(ev.Form["mode"]) {
	case "feature_design":
		enableDesign = true
	case "feature_design_pause":
		enableDesign = true
		pauseAfterDesign = true
	case "bug":
		template = "bug"
	}

	var hookEnv map[string]string
	if targetFiles := strings.TrimSpace(ev.Form["target_files"]); targetFiles != "" {
		hookEnv = map[string]string{"FUGA_TARGET_FILES": targetFiles}
	}

	req := serve.CreateTaskRequest{
		RepoAlias:        repoAlias,
		Title:            strings.TrimSpace(ev.Form["title"]),
		BaseRef:          strings.TrimSpace(ev.Form["base_ref"]),
		Template:         template,
		EnableDesign:     enableDesign,
		PauseAfterDesign: pauseAfterDesign,
		Goal:             goal,
		TestCmd:          strings.TrimSpace(ev.Form["test_cmd"]),
		HookEnv:          hookEnv,
	}

	if ev.Action != "discussion_quick_submit" {
		if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
			return res
		}
	}

	type outcome struct {
		st  state.TaskState
		err error
	}
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan outcome, 1)

	run := func(bgCtx context.Context) {
		st, err := c.svc.CreateAndStart(req)
		out := outcome{st: st, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			c.finishAsyncCreateTask(bgCtx, ev, adapter, req, out.st, out.err)
		}
	}

	if c.tracker != nil {
		if !c.tracker.Go(run) {
			return toast("error", "服务正在停机，已拒绝创建任务")
		}
	} else {
		go run(context.Background())
	}

	wait := c.effectiveSyncWait(adapter)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case out := <-resCh:
		return c.buildCreateTaskResponse(ev, cfg, req, out.st, out.err)
	case <-timer.C:
		mu.Lock()
		timedOut = true
		mu.Unlock()
		pending := BuildResultCardDoc(
			"正在创建并启动任务…",
			ToneRunning,
			fmt.Sprintf("仓库 `%s` 的独立工作区与基线正在初始化中，完成后将原地刷新此卡片。", req.RepoAlias),
			"",
			fmt.Sprintf("已由 %s 触发 · %s", ev.Principal.UserID, c.now().Format("15:04:05")),
		)
		return ActionResponse{
			Toast:      &ActionToast{Type: "info", Content: "正在创建并启动任务，请稍候…"},
			UpdatedDoc: &pending,
		}
	}
}

func (c *InteractionController) buildCreateTaskResponse(ev InboundActionEvent, cfg config.ChannelConfig, req serve.CreateTaskRequest, st state.TaskState, err error) ActionResponse {
	if err != nil {
		msg := "创建任务失败：" + serve.ActionErrorText(err)
		failed := BuildResultCardDoc("创建任务失败", ToneFailed, msg, "", fmt.Sprintf("目标仓库：%s", req.RepoAlias))
		return ActionResponse{Toast: &ActionToast{Type: "error", Content: msg}, UpdatedDoc: &failed}
	}
	if c.routes != nil && ev.Route.ChatID != "" {
		c.routes.RegisterTaskRoute(st.TaskID, string(ev.Principal.ChannelID), ev.Route.ChatID, ev.Route.ThreadID, ev.MessageID)
	}
	n := serve.Notification{
		TaskID:          st.TaskID,
		TaskTitle:       st.Title,
		RepoAlias:       req.RepoAlias,
		BaseSHA:         st.BaseSHA,
		TransitionSeq:   st.TransitionSeq,
		Stage:           st.CurrentStage,
		Event:           "task_initialized",
		DeliveryMode:    serve.DeliveryModeProgress,
		TargetChannelID: string(ev.Principal.ChannelID),
		TargetChatID:    ev.Route.ChatID,
		TaskStatus:      state.TaskRunning,
		QualityStatus:   st.QualityStatus,
		MaxRevisions:    st.MaxRevisions,
		MaxAgentCalls:   st.MaxAgentCalls,
		CanCancel:       true,
		ConsoleURL:      c.buildTaskURL(st.TaskID, "overview", ev.Principal.ChannelID, ev.Principal.UserID),
	}
	doc := BuildProgressCardDoc(n, "")
	_ = cfg
	return ActionResponse{
		Toast:      &ActionToast{Type: "success", Content: "已创建并启动任务 " + st.TaskID},
		UpdatedDoc: &doc,
	}
}

func (c *InteractionController) finishAsyncCreateTask(ctx context.Context, ev InboundActionEvent, adapter ChannelAdapter, req serve.CreateTaskRequest, st state.TaskState, err error) {
	if err != nil {
		msg := "创建任务失败：" + serve.ActionErrorText(err)
		doc := BuildResultCardDoc("创建任务失败", ToneFailed, msg, "", "")
		c.asyncPatchOrFallback(ctx, adapter, ev.Route, ev.MessageID, doc, msg)
		return
	}
	if c.routes != nil && ev.Route.ChatID != "" {
		c.routes.RegisterTaskRoute(st.TaskID, string(ev.Principal.ChannelID), ev.Route.ChatID, ev.Route.ThreadID, ev.MessageID)
	}
	n := serve.Notification{
		TaskID:          st.TaskID,
		TaskTitle:       st.Title,
		RepoAlias:       req.RepoAlias,
		BaseSHA:         st.BaseSHA,
		TransitionSeq:   st.TransitionSeq,
		Stage:           st.CurrentStage,
		Event:           "task_initialized",
		DeliveryMode:    serve.DeliveryModeProgress,
		TargetChannelID: string(ev.Principal.ChannelID),
		TargetChatID:    ev.Route.ChatID,
		TaskStatus:      state.TaskRunning,
		QualityStatus:   st.QualityStatus,
		MaxRevisions:    st.MaxRevisions,
		MaxAgentCalls:   st.MaxAgentCalls,
		CanCancel:       true,
		ConsoleURL:      c.buildTaskURL(st.TaskID, "overview", ev.Principal.ChannelID, ev.Principal.UserID),
	}
	doc := BuildProgressCardDoc(n, "")
	c.asyncPatchOrFallback(ctx, adapter, ev.Route, ev.MessageID, doc, "已创建并启动任务 "+st.TaskID)
}

func (c *InteractionController) handleIgnoreCallback(ev InboundActionEvent) ActionResponse {
	taskID := strings.TrimSpace(ev.Values["task_id"])
	cardSeq, err := strconv.ParseInt(strings.TrimSpace(ev.Values["transition_seq"]), 10, 64)
	if taskID == "" || err != nil || cardSeq < 0 {
		return toast("error", "无效的卡片按钮载荷")
	}

	target := strings.TrimSpace(ev.Form["finding_target"])
	preset := strings.TrimSpace(ev.Form["reason_preset"])
	customReason := strings.TrimSpace(ev.Form["reason"])
	reason := customReason
	if preset != "" {
		if customReason != "" {
			reason = preset + "：" + customReason
		} else {
			reason = preset
		}
	}
	if target == "" || reason == "" {
		return toast("warning", "请选择阻塞项并选择快捷原因或填写忽略说明")
	}
	attemptID, findingID, ok := strings.Cut(target, "|")
	attemptID = strings.TrimSpace(attemptID)
	findingID = strings.TrimSpace(findingID)
	if !ok || attemptID == "" || findingID == "" {
		return toast("error", "无效的阻塞项标识")
	}

	detail, err := c.svc.TaskDetail(taskID)
	if err != nil {
		return toast("error", "读取任务状态失败。"+serve.ActionErrorText(err))
	}
	if detail.State.TransitionSeq != cardSeq {
		return c.selfHealStaleCard(ev, detail, cardSeq)
	}
	if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
		return res
	}

	if _, err := c.svc.Ignore(taskID, attemptID, findingID, reason); err != nil {
		return toast("error", "忽略阻塞项失败。"+serve.ActionErrorText(err))
	}
	refreshed, rerr := c.svc.TaskDetail(taskID)
	if rerr != nil {
		return toast("success", fmt.Sprintf("已忽略阻塞项 %s", findingID))
	}
	n := c.notificationFromDetail(refreshed, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
	page, _ := strconv.Atoi(ev.Values["menu_page"])
	doc := BuildTaskCardDoc(n, "", &refreshed, max(0, page), false)

	// UX Continuity: when the last blocking item is resolved, give an unmistakable next-step verdict.
	if len(n.Blocking) == 0 {
		doc.Verdict = fmt.Sprintf("已忽略 %s，当前全部阻塞项已清零！点击下方「恢复任务」即可继续执行。", findingID)
		return ActionResponse{
			Toast:      &ActionToast{Type: "success", Content: fmt.Sprintf("已忽略 %s，全部阻塞已清零", findingID)},
			UpdatedDoc: &doc,
		}
	}
	doc.Verdict = fmt.Sprintf("已忽略 %s，还剩 %d 项阻塞待处置。", findingID, len(n.Blocking))
	return ActionResponse{
		Toast:      &ActionToast{Type: "success", Content: fmt.Sprintf("已忽略 %s，剩余 %d 项阻塞", findingID, len(n.Blocking))},
		UpdatedDoc: &doc,
	}
}

func (c *InteractionController) handleDesignFeedbackCallback(ev InboundActionEvent) ActionResponse {
	taskID := strings.TrimSpace(ev.Values["task_id"])
	cardSeq, err := strconv.ParseInt(strings.TrimSpace(ev.Values["transition_seq"]), 10, 64)
	if taskID == "" || err != nil || cardSeq < 0 {
		return toast("error", "无效的卡片按钮载荷")
	}
	feedback := strings.TrimSpace(ev.Form["feedback"])
	if feedback == "" {
		return toast("warning", "请填写设计修改意见")
	}
	detail, err := c.svc.TaskDetail(taskID)
	if err != nil {
		return toast("error", "读取任务状态失败。"+serve.ActionErrorText(err))
	}
	if detail.State.TransitionSeq != cardSeq {
		return c.selfHealStaleCard(ev, detail, cardSeq)
	}
	if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
		return res
	}
	if err := c.svc.SubmitDecisionAndResume(taskID, feedback); err != nil {
		return toast("error", "提交设计意见失败。"+serve.ActionErrorText(err))
	}
	n := c.notificationFromDetail(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
	note := fmt.Sprintf("已由 %s 提交设计意见并启动重写 · %s", ev.Principal.UserID, c.now().Format("15:04:05"))
	doc := BuildTaskCardDoc(n, note, nil, 0, false)
	return ActionResponse{
		Toast:      &ActionToast{Type: "success", Content: "已写入设计意见并启动重写"},
		UpdatedDoc: &doc,
	}
}

func (c *InteractionController) handlePreviewCallback(ev InboundActionEvent, adapter ChannelAdapter) ActionResponse {
	taskID := strings.TrimSpace(ev.Values["task_id"])
	kind := strings.TrimSpace(ev.Values["kind"])
	if taskID == "" || kind != "design" {
		return toast("warning", "当前仅支持查看设计稿预览，完整 Diff 与验证日志请在控制台查看")
	}
	if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
		return res
	}
	content, err := c.svc.TaskDesignPreview(taskID)
	if err != nil {
		return toast("error", "读取设计稿失败。"+serve.ActionErrorText(err))
	}
	chunks := splitText(content, serve.DesignPreviewPageRunes)
	send := func(bgCtx context.Context) {
		for i, chunk := range chunks {
			title := fmt.Sprintf("设计稿 · %s", taskID)
			if len(chunks) > 1 {
				title += fmt.Sprintf("（%d/%d）", i+1, len(chunks))
			}
			doc := BuildPreviewCardDoc(title, chunk, "只读设计预览 · 完整审阅请打开移动 Web 控制台")
			callCtx, cancel := context.WithTimeout(bgCtx, perChannelDispatchTimeout)
			_, err := adapter.Send(callCtx, ev.Route, doc, "")
			cancel()
			if err != nil {
				callCtx2, cancel2 := context.WithTimeout(bgCtx, perChannelDispatchTimeout)
				_, _ = adapter.SendText(callCtx2, ev.Route, title+"\n\n"+chunk, "")
				cancel2()
			}
		}
	}
	if c.tracker != nil {
		c.tracker.Go(send)
	} else {
		go send(context.Background())
	}
	return toast("info", fmt.Sprintf("正在发送设计稿（共 %d 段）…", len(chunks)))
}

func (c *InteractionController) handleTaskButtonCallback(ev InboundActionEvent, cfg config.ChannelConfig, adapter ChannelAdapter, action string) ActionResponse {
	taskID := strings.TrimSpace(ev.Values["task_id"])
	cardSeq, err := strconv.ParseInt(strings.TrimSpace(ev.Values["transition_seq"]), 10, 64)
	if taskID == "" || err != nil || cardSeq < 0 {
		return toast("error", "无效的卡片按钮载荷")
	}

	detail, err := c.svc.TaskDetail(taskID)
	if err != nil {
		return toast("error", "读取任务状态失败。"+serve.ActionErrorText(err))
	}
	if detail.State.TransitionSeq != cardSeq {
		return c.selfHealStaleCard(ev, detail, cardSeq)
	}

	// Capability degradation: two-step inline confirmation for channels without native confirm popups.
	if confirm := confirmSpecForTaskAction(action, taskID, ev.Values); NeedsTwoStepConfirm(adapter.Capabilities(), confirm, ev.Values) {
		page, _ := strconv.Atoi(ev.Values["menu_page"])
		cancelAct := ActionPayload{Action: "task_open", Params: map[string]string{"task_id": taskID, "menu_page": strconv.Itoa(max(0, page))}}
		doc := BuildTwoStepConfirmCard(*confirm, ActionPayload{Action: action, Params: ev.Values}, cancelAct)
		return ActionResponse{
			Toast:      &ActionToast{Type: "warning", Content: "请再次确认此操作"},
			UpdatedDoc: &doc,
		}
	}

	if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
		return res
	}

	n := c.notificationFromDetail(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
	switch action {
	case "resume":
		fromStage := strings.TrimSpace(ev.Form["from_stage"])
		if fromStage == "auto" {
			fromStage = ""
		}
		rebind := strings.EqualFold(strings.TrimSpace(ev.Form["rebind_models"]), "true")
		if err := c.svc.StartResumeWithOptions(taskID, engine.ResumeOptions{FromStage: fromStage, RebindModels: rebind}); err != nil {
			return toast("error", "恢复任务失败。"+serve.ActionErrorText(err))
		}
		note := fmt.Sprintf("已由 %s 受理恢复执行 · %s", ev.Principal.UserID, c.now().Format("15:04:05"))
		doc := BuildTaskCardDoc(n, note, nil, 0, false)
		return ActionResponse{Toast: &ActionToast{Type: "success", Content: "已受理恢复任务 " + taskID}, UpdatedDoc: &doc}

	case "cancel":
		if err := c.svc.Cancel(taskID); err != nil {
			return toast("error", "中止任务失败。"+serve.ActionErrorText(err))
		}
		note := fmt.Sprintf("已由 %s 请求中止任务 · %s", ev.Principal.UserID, c.now().Format("15:04:05"))
		doc := BuildProgressCardDoc(n, note)
		return ActionResponse{Toast: &ActionToast{Type: "success", Content: "已发送中止信号，等待子进程组安全退出"}, UpdatedDoc: &doc}

	case "export":
		force := strings.EqualFold(strings.TrimSpace(ev.Values["force"]), "true")
		return c.runAsyncExport(ev, adapter, n, taskID, force)

	case "commit_local":
		mode := strings.TrimSpace(ev.Form["mode"])
		if mode == "" {
			mode = strings.TrimSpace(ev.Values["mode"])
		}
		opts := engine.CommitOptions{
			NewBranch: mode == "branch",
			Branch:    strings.TrimSpace(ev.Form["branch"]),
			Message:   strings.TrimSpace(ev.Form["message"]),
		}
		return c.runAsyncCommitLocal(ev, cfg, adapter, n, taskID, opts)
	}
	return toast("error", "不支持的操作")
}

func (c *InteractionController) runAsyncExport(ev InboundActionEvent, adapter ChannelAdapter, n serve.Notification, taskID string, force bool) ActionResponse {
	type outcome struct {
		res engine.ExportResult
		err error
	}
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan outcome, 1)

	run := func(bgCtx context.Context) {
		res, err := c.svc.Export(taskID, force)
		out := outcome{res: res, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			doc, text := c.exportResultDoc(ev, n, out.res, out.err, force)
			c.asyncPatchOrFallback(bgCtx, adapter, ev.Route, ev.MessageID, doc, text)
		}
	}
	if c.tracker != nil {
		if !c.tracker.Go(run) {
			return toast("error", "服务正在停机，已拒绝导出")
		}
	} else {
		go run(context.Background())
	}

	timer := time.NewTimer(c.effectiveSyncWait(adapter))
	defer timer.Stop()
	select {
	case out := <-resCh:
		doc, text := c.exportResultDoc(ev, n, out.res, out.err, force)
		kind := "success"
		if out.err != nil {
			kind = "error"
		}
		return ActionResponse{Toast: &ActionToast{Type: kind, Content: text}, UpdatedDoc: &doc}
	case <-timer.C:
		mu.Lock()
		timedOut = true
		mu.Unlock()
		pending := BuildTaskCardDoc(n, "正在重建并校验候选补丁，完成后将原地刷新…", nil, 0, false)
		return ActionResponse{Toast: &ActionToast{Type: "info", Content: "正在导出补丁，请稍候…"}, UpdatedDoc: &pending}
	}
}

func (c *InteractionController) exportResultDoc(ev InboundActionEvent, n serve.Notification, res engine.ExportResult, err error, force bool) (CardDoc, string) {
	if err != nil {
		msg := "导出失败：" + serve.ActionErrorText(err)
		doc := BuildTaskCardDoc(n, msg, nil, 0, false)
		appendResultNavigation(&doc, ev)
		return doc, msg
	}
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	prefix := "补丁已导出并校验通过"
	if force {
		prefix = "已强制导出候选补丁（已如实记录质量结论）"
	}
	note := fmt.Sprintf("%s · %s\n补丁：%s", prefix, c.now().Format("15:04:05"), res.PatchPath)
	doc := BuildTaskCardDoc(n, note, nil, 0, false)
	appendResultNavigation(&doc, ev)
	return doc, prefix
}

func (c *InteractionController) runAsyncCommitLocal(ev InboundActionEvent, cfg config.ChannelConfig, adapter ChannelAdapter, n serve.Notification, taskID string, opts engine.CommitOptions) ActionResponse {
	var finishDelivery func(int64, string)
	if c.routes != nil {
		finishDelivery = c.routes.BeginDelivery(taskID, string(ev.Principal.ChannelID), ev.Route.ChatID, ev.Principal.UserID)
	}
	ack := func(seq int64, sha string) {
		if finishDelivery != nil {
			finishDelivery(seq, sha)
			finishDelivery = nil
		}
	}

	type outcome struct {
		res engine.CommitResult
		err error
	}
	var mu sync.Mutex
	timedOut := false
	resCh := make(chan outcome, 1)

	run := func(bgCtx context.Context) {
		res, err := c.svc.CommitLocal(taskID, opts)
		out := outcome{res: res, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			doc, text := c.commitResultDoc(ev, n, out.res, out.err)
			if out.err == nil && c.asyncPatchOrFallback(bgCtx, adapter, ev.Route, ev.MessageID, doc, text) {
				ack(out.res.State.TransitionSeq, out.res.CommitSHA)
			} else {
				ack(0, "")
			}
		}
	}
	if c.tracker != nil {
		if !c.tracker.Go(run) {
			ack(0, "")
			return toast("error", "服务正在停机，已拒绝本地提交")
		}
	} else {
		go run(context.Background())
	}

	_ = cfg
	timer := time.NewTimer(c.effectiveSyncWait(adapter))
	defer timer.Stop()
	select {
	case out := <-resCh:
		doc, text := c.commitResultDoc(ev, n, out.res, out.err)
		if out.err != nil {
			ack(0, "")
			return ActionResponse{Toast: &ActionToast{Type: "error", Content: text}, UpdatedDoc: &doc}
		}
		ack(out.res.State.TransitionSeq, out.res.CommitSHA)
		return ActionResponse{Toast: &ActionToast{Type: "success", Content: text}, UpdatedDoc: &doc}
	case <-timer.C:
		mu.Lock()
		timedOut = true
		mu.Unlock()
		pending := BuildTaskCardDoc(n, "正在执行本地 Git 提交（绝不 push），完成后将原地刷新…", nil, 0, false)
		return ActionResponse{Toast: &ActionToast{Type: "info", Content: "正在执行本地提交，请稍候…"}, UpdatedDoc: &pending}
	}
}

func (c *InteractionController) commitResultDoc(ev InboundActionEvent, n serve.Notification, res engine.CommitResult, err error) (CardDoc, string) {
	if err != nil {
		msg := "本地提交失败：" + serve.ActionErrorText(err)
		doc := BuildTaskCardDoc(n, msg, nil, 0, false)
		appendResultNavigation(&doc, ev)
		return doc, msg
	}
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	n.DeliveryModeLabel = res.Mode
	n.DeliveryBranch = res.Branch
	n.DeliveryCommitSHA = res.CommitSHA
	msg := fmt.Sprintf("已本地提交至分支 %s（%s，未 push）", res.Branch, shortSHA(res.CommitSHA, 12))
	if res.AlreadyCommitted {
		msg = fmt.Sprintf("该任务此前已提交至分支 %s（%s）", res.Branch, shortSHA(res.CommitSHA, 12))
	}
	doc := BuildTaskCardDoc(n, msg, nil, 0, false)
	appendResultNavigation(&doc, ev)
	return doc, msg
}

// selfHealStaleCard refreshes an outdated card in place with the task's latest real state and
// actionable controls rather than stranding the user on a dead card.
func (c *InteractionController) selfHealStaleCard(ev InboundActionEvent, detail serve.TaskDetail, cardSeq int64) ActionResponse {
	n := c.notificationFromDetail(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
	page, _ := strconv.Atoi(ev.Values["menu_page"])
	doc := BuildTaskCardDoc(n, "", &detail, max(0, page), false)
	return ActionResponse{
		Toast: &ActionToast{
			Type:    "warning",
			Content: fmt.Sprintf("卡片状态已变化（旧 #%d → 最新 #%d），已自动刷新为最新状态，请核对后再操作", cardSeq, detail.State.TransitionSeq),
		},
		UpdatedDoc: &doc,
	}
}

func (c *InteractionController) handleDiscussion(ev InboundActionEvent, cfg config.ChannelConfig, adapter ChannelAdapter) ActionResponse {
	if c.discussion == nil {
		return toast("warning", "需求讨论未启用")
	}
	act := serve.DiscussionAction{
		Owner:   principalToOwner(ev.Principal, ev.Route.ChatID),
		Event:   ev.EventID,
		Message: ev.MessageID,
		Action:  strings.TrimPrefix(ev.Action, "discussion_"),
		ID:      ev.Values["discussion_id"],
		Digest:  ev.Values["digest"],
		Form:    maps.Clone(ev.Form),
	}
	if act.Form == nil {
		act.Form = map[string]string{}
	}
	act.Form["page"] = ev.Values["page"]
	if act.Action == "start" && ev.Values["alias"] != "" {
		act.Form["alias"] = ev.Values["alias"]
	}
	act.Revision, _ = strconv.Atoi(ev.Values["revision"])
	v, err := c.discussion.Apply(act)
	if err != nil {
		var feedback serve.DiscussionFeedback
		if errors.As(err, &feedback) {
			return toast("warning", feedback.Error())
		}
		return toast("warning", "处理失败，请从需求讨论入口重试")
	}
	if act.Action == "quick_submit" {
		return c.handleCreateTaskCallback(ev, cfg, adapter)
	}
	if v == nil {
		return toast("info", "正在更新当前卡片")
	}
	var doc CardDoc
	if v.Panel == "inspect" {
		menuPage, _ := strconv.Atoi(ev.Values["menu_page"])
		doc = BuildDiscussionInspectCardDoc(*v, max(0, menuPage))
	} else {
		doc = BuildDiscussionCardDoc(*v)
	}
	return ActionResponse{UpdatedDoc: &doc}
}

func (c *InteractionController) handleDesignChat(ev InboundActionEvent) ActionResponse {
	if c.discussion == nil {
		return toast("warning", "单聊讨论未启用，请刷新任务")
	}
	seq, _ := strconv.ParseInt(ev.Values["transition_seq"], 10, 64)
	act := serve.DiscussionAction{
		Owner:   principalToOwner(ev.Principal, ev.Route.ChatID),
		Event:   ev.EventID,
		Message: ev.MessageID,
		Action:  strings.TrimPrefix(ev.Action, "design_chat_"),
		ID:      ev.Values["task_id"],
		Digest:  ev.Values["review"],
	}
	d, err := c.discussion.ApplyDesignChat(act, seq, ev.Values["session"])
	if err != nil {
		var feedback serve.DiscussionFeedback
		if errors.As(err, &feedback) {
			return toast("warning", feedback.Error())
		}
		return toast("error", "无法保存设计意见，请从任务列表重试")
	}
	if d != nil {
		doc := BuildDesignChatCardDoc(*d, ev.Values["menu_page"])
		return ActionResponse{UpdatedDoc: &doc}
	}
	verdict := "已退出设计讨论，未提交修改意见。"
	tone := ToneNeutral
	if act.Action == "submit" {
		verdict = "已写入设计意见并受理重写，进度将在任务卡原地刷新。"
		tone = ToneRunning
	}
	doc := BuildResultCardDoc("设计讨论 · "+act.ID, tone, verdict, "", "")
	page, _ := strconv.Atoi(ev.Values["menu_page"])
	appendTaskMenuNavigation(&doc, act.ID, max(0, page))
	return ActionResponse{UpdatedDoc: &doc}
}

func (c *InteractionController) notificationFromDetail(detail serve.TaskDetail, ch ChannelID, chatID, userID string) serve.Notification {
	st := detail.State
	n := serve.Notification{
		TaskID:                 st.TaskID,
		TransitionSeq:          st.TransitionSeq,
		Stage:                  st.CurrentStage,
		Event:                  "card_action",
		TargetChannelID:        string(ch),
		TargetChatID:           chatID,
		TaskStatus:             st.TaskStatus,
		QualityStatus:          st.QualityStatus,
		DesignChat:             c.discussion != nil && chatID != "",
		ConsoleURL:             c.buildTaskURL(st.TaskID, "overview", ch, userID),
		ConsoleDiffURL:         c.buildTaskURL(st.TaskID, "diff", ch, userID),
		ConsoleEvidenceURL:     c.buildTaskURL(st.TaskID, "evidence", ch, userID),
		VerificationConclusion: serve.VerificationConclusionForState(st),
	}
	serve.PopulateNotificationFromState("", st, &n, func(string) bool { return detail.ActiveJob })
	n.Blocking = detail.OpenBlockingItems()
	return n
}

func (c *InteractionController) buildTaskURL(taskID, tab string, ch ChannelID, userID string) string {
	if c.consoleBaseURL == "" {
		return ""
	}
	if c.handoff != nil {
		return c.handoff.BuildTaskURL(c.consoleBaseURL, taskID, tab, string(ch), userID)
	}
	target := c.consoleBaseURL + "/tasks/" + taskID
	if tab != "" && tab != "overview" {
		target += "#" + tab
	}
	return target
}

func (c *InteractionController) effectiveSyncWait(adapter ChannelAdapter) time.Duration {
	if adapter != nil {
		if timeout := adapter.Capabilities().CallbackTimeout; timeout > 0 && timeout/2 < c.syncWait {
			return timeout / 2
		}
	}
	return c.syncWait
}

func (c *InteractionController) asyncPatchOrFallback(ctx context.Context, adapter ChannelAdapter, route Route, messageID string, doc CardDoc, fallbackText string) bool {
	if adapter == nil {
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
	defer cancel()
	if messageID != "" && adapter.Capabilities().InPlaceUpdate {
		if err := adapter.Update(callCtx, route, messageID, doc); err == nil {
			return true
		}
	}
	if route.ChatID != "" && fallbackText != "" {
		if _, err := adapter.SendText(callCtx, route, fallbackText, ""); err == nil {
			return true
		}
	}
	return false
}

func appendResultNavigation(doc *CardDoc, ev InboundActionEvent) {
	if page, err := strconv.Atoi(ev.Values["menu_page"]); err == nil && page >= 0 {
		if taskID := strings.TrimSpace(ev.Values["task_id"]); taskID != "" {
			appendTaskMenuNavigation(doc, taskID, page)
		}
	}
}

func confirmSpecForTaskAction(action, taskID string, values map[string]string) *ConfirmSpec {
	switch action {
	case "cancel":
		return &ConfirmSpec{Title: "确认中止正在运行的任务？", Text: "将安全停止当前阶段子进程组并暂停任务，后续可随时恢复。"}
	case "export":
		if strings.EqualFold(values["force"], "true") {
			return &ConfirmSpec{Title: "确认强制导出候选？", Text: "将重建并校验候选补丁，交付报告会如实记录当前质量结论。"}
		}
	case "commit_local":
		if values["mode"] == "branch" {
			return &ConfirmSpec{Title: "确认新建本地分支？", Text: "将在原仓库创建本地分支 fuga/" + taskID + " 并提交（绝不 push）。"}
		}
		return &ConfirmSpec{Title: "确认本地合并提交？", Text: "将已校验补丁合入原仓库当前本地分支并执行 git commit（绝不 push）。"}
	}
	return nil
}

func principalToOwner(p Principal, chatID string) serve.DiscussionOwner {
	return serve.DiscussionOwner{
		Channel:  string(p.ChannelID),
		Platform: p.Platform,
		App:      p.AppID,
		Tenant:   p.TenantID,
		User:     p.UserID,
		Chat:     chatID,
	}
}

func (c *InteractionController) reposMenuText() string {
	aliases := c.svc.AllowedRepoAliases()
	if len(aliases) == 0 {
		return "尚未配置可用于建单的仓库。请在全局 ~/.fuga/config.json 配置 remote.allowed_repos。"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "已注册仓库别名（共 %d 个）：", len(aliases))
	for _, alias := range aliases {
		fmt.Fprintf(&b, "\n- %s", alias)
	}
	return b.String()
}

func (c *InteractionController) helpMenuText() string {
	base := "「任务列表」支持按待决策/运行中/已结束筛选、查看进度和处理待办。指定恢复阶段、重绑模型或自定义提交，请点任务详情中的「更多操作」。\n「仓库列表」可查看授权仓库。"
	if c.discussion != nil {
		return "只有一个授权仓库时，直接发需求即可。多个仓库请点「新建任务」选择仓库。发“按建议整理”生成草稿，发“查看草稿”编辑或暂存。核对后点击「确认需求并启动」，也可选择「快速创建」。\n设计评审后，点「讨论这版设计」后发建议或提问，发“核对意见”检查后提交。\n" + base
	}
	return "点击「新建任务」打开快速建单表单。\n" + base
}
