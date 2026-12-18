package mobile

import (
	"context"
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
)

const defaultSyncActionWait = 1500 * time.Millisecond

// ControllerOptions configures the stateless IM doorbell InteractionController.
type ControllerOptions struct {
	Router         *ChannelRouter
	Deduper        serve.EventDeduper
	Actions        serve.CommandService
	Routes         serve.TaskRouteRegistrar
	Tracker        serve.AsyncTracker
	Handoff        serve.HandoffIssuer
	ConsoleBaseURL string
	SyncWait       time.Duration
	Now            func() time.Time
}

// InteractionController implements InboundSink for stateless IM doorbell channels:
//   - Fail-Closed allowlist checks per channel
//   - Channel-namespaced persistent event deduplication
//   - Direct chat / menu -> 1-screen magic portal card into Mobile PWA Workbench
//   - Zero-input deterministic quick approvals (approve_design, commit_merge, cancel)
//   - Self-healing refresh when clicking an outdated card
type InteractionController struct {
	router         *ChannelRouter
	deduper        serve.EventDeduper
	svc            serve.CommandService
	routes         serve.TaskRouteRegistrar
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
		tracker:        opts.Tracker,
		handoff:        opts.Handoff,
		consoleBaseURL: strings.TrimRight(strings.TrimSpace(opts.ConsoleBaseURL), "/"),
		syncWait:       wait,
		now:            nowFn,
	}
}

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
		r := toast("warning", "远程门铃未启用：请在全局配置设置 remote.channels[].allowlist.users")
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

// OnMenu responds to any authorized bot menu tap with a single magic portal card to the Mobile PWA.
func (c *InteractionController) OnMenu(_ context.Context, ev InboundMenuEvent) error {
	cfg, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, false)
	if denied != nil || (len(cfg.Allowlist.Chats) > 0 && ev.Route.ChatID == "") {
		return nil
	}
	target := ev.Route
	if target.ChannelID == "" {
		target.ChannelID = adapter.ID()
	}
	if target.ChatID == "" {
		target.ChatID = ev.Principal.UserID
	}
	c.dispatchPortalCard(ev.Principal, target, ev.EventID, adapter)
	return nil
}

// OnText responds to any authorized direct-chat message with a magic portal card to the Mobile PWA.
func (c *InteractionController) OnText(_ context.Context, ev InboundTextEvent) error {
	_, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, true)
	if denied != nil {
		return nil
	}
	c.dispatchPortalCard(ev.Principal, ev.Route, ev.EventID, adapter)
	return nil
}

func (c *InteractionController) dispatchPortalCard(p Principal, target Route, eventID string, adapter ChannelAdapter) {
	nsID := namespacedEventID(p.ChannelID, eventID)
	sendFn := func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		if nsID != "" && c.deduper != nil {
			if already, err := c.deduper.ClaimEvent(nsID); err != nil || already {
				return
			}
		}
		portalURL := c.buildRootURL(p.ChannelID, p.UserID)
		doc := BuildPortalCardDoc(portalURL)
		callCtx, cancel := context.WithTimeout(ctx, perChannelDispatchTimeout)
		defer cancel()
		if _, err := adapter.Send(callCtx, target, doc, ""); err != nil {
			slog.Warn("mobile: portal card send failed", "channel", p.ChannelID, "error", err)
		}
	}
	if c.tracker != nil {
		c.tracker.Go(sendFn)
	} else {
		go sendFn(context.Background())
	}
}

// OnAction handles zero-input quick approvals on doorbell cards (approve_design, commit_merge, cancel, refresh).
func (c *InteractionController) OnAction(_ context.Context, ev InboundActionEvent) ActionResponse {
	nsID := namespacedEventID(ev.Principal.ChannelID, ev.EventID)
	if nsID != "" && c.deduper != nil && c.deduper.HasProcessedEvent(nsID) {
		return toast("info", "该操作已处理，请勿重复点击")
	}

	_, adapter, denied := c.authorize(ev.Principal.ChannelID, ev.Principal.UserID, ev.Route.ChatID, true)
	if denied != nil {
		return *denied
	}
	if c.svc == nil {
		return toast("error", "服务尚未就绪")
	}

	values := maps.Clone(ev.Values)
	if values == nil {
		values = map[string]string{}
	}
	action := strings.TrimSpace(ev.Action)
	if action == "" {
		action = strings.TrimSpace(values["fuga_action"])
	}
	taskID := strings.TrimSpace(values["task_id"])
	if taskID == "" {
		return toast("error", "无效的卡片按钮载荷")
	}

	detail, err := c.svc.TaskDetail(taskID)
	if err != nil {
		return toast("error", "读取任务状态失败。"+serve.ActionErrorText(err))
	}

	if action == "refresh" {
		if res, ok := c.claimEvent(ev.Principal.ChannelID, ev.EventID); !ok {
			return res
		}
		n := c.notificationFromDetail(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID)
		doc := BuildTaskCardDoc(n, "")
		return ActionResponse{UpdatedDoc: &doc}
	}

	cardSeq, err := strconv.ParseInt(strings.TrimSpace(values["transition_seq"]), 10, 64)
	if err != nil || cardSeq < 0 {
		return toast("error", "无效的卡片状态序号")
	}
	if detail.State.TransitionSeq != cardSeq {
		return c.selfHealStaleCard(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID, cardSeq)
	}

	if confirm := confirmForAction(action); confirm != nil && !adapter.Capabilities().NativeConfirmDialog && values["confirmed"] != "1" {
		cancelAct := ActionPayload{Action: "refresh", Params: map[string]string{"task_id": taskID}}
		doc := BuildTwoStepConfirmCard(*confirm, ActionPayload{Action: action, Params: values}, cancelAct)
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
	case "approve_design", "resume":
		if action == "approve_design" && (!n.IsDesignConfirm || len(n.Blocking) > 0) {
			return c.selfHealStaleCard(detail, ev.Principal.ChannelID, ev.Route.ChatID, ev.Principal.UserID, cardSeq)
		}
		if err := c.svc.StartResumeWithOptions(taskID, engine.ResumeOptions{}); err != nil {
			return toast("error", "确认启动失败。"+serve.ActionErrorText(err))
		}
		note := fmt.Sprintf("已确认进入下一阶段 · %s", c.now().Format("15:04:05"))
		doc := BuildTaskCardDoc(n, note)
		return ActionResponse{Toast: &ActionToast{Type: "success", Content: "已受理继续执行 " + taskID}, UpdatedDoc: &doc}

	case "cancel":
		if err := c.svc.Cancel(taskID); err != nil {
			return toast("error", "中止任务失败。"+serve.ActionErrorText(err))
		}
		note := fmt.Sprintf("已发送安全中止信号 · %s", c.now().Format("15:04:05"))
		doc := BuildTaskCardDoc(n, note)
		return ActionResponse{Toast: &ActionToast{Type: "success", Content: "已发送中止请求"}, UpdatedDoc: &doc}

	case "commit_merge", "commit_local":
		return c.runAsyncCommitMerge(ev, adapter, n, taskID)

	default:
		return toast("warning", "请在 Fuga 移动工作台执行此操作")
	}
}

func (c *InteractionController) runAsyncCommitMerge(ev InboundActionEvent, adapter ChannelAdapter, n serve.Notification, taskID string) ActionResponse {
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
		res, err := c.svc.CommitLocal(taskID, engine.CommitOptions{NewBranch: false})
		out := outcome{res: res, err: err}
		mu.Lock()
		isAsync := timedOut
		if !isAsync {
			resCh <- out
		}
		mu.Unlock()
		if isAsync {
			doc, text := c.commitResultDoc(n, out.res, out.err)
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

	wait := c.syncWait
	if adapter != nil && adapter.Capabilities().CallbackTimeout > 0 && adapter.Capabilities().CallbackTimeout/2 < wait {
		wait = adapter.Capabilities().CallbackTimeout / 2
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case out := <-resCh:
		doc, text := c.commitResultDoc(n, out.res, out.err)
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
		pending := BuildTaskCardDoc(n, "正在执行本地合并提交（绝不 push），完成后原地更新…")
		return ActionResponse{Toast: &ActionToast{Type: "info", Content: "正在本地提交，请稍候…"}, UpdatedDoc: &pending}
	}
}

func (c *InteractionController) commitResultDoc(n serve.Notification, res engine.CommitResult, err error) (CardDoc, string) {
	if err != nil {
		msg := "本地提交未成功（请在工作台改用新建本地分支）：" + serve.ActionErrorText(err)
		return BuildTaskCardDoc(n, msg), msg
	}
	n.TaskStatus = res.State.TaskStatus
	n.QualityStatus = res.State.QualityStatus
	n.TransitionSeq = res.State.TransitionSeq
	n.DeliveryModeLabel = res.Mode
	n.DeliveryBranch = res.Branch
	n.DeliveryCommitSHA = res.CommitSHA
	msg := fmt.Sprintf("已本地合入分支 %s（%s，未 push）", res.Branch, shortSHA(res.CommitSHA, 12))
	if res.AlreadyCommitted {
		msg = fmt.Sprintf("此前已提交至本地分支 %s（%s）", res.Branch, shortSHA(res.CommitSHA, 12))
	}
	return BuildTaskCardDoc(n, msg), msg
}

func (c *InteractionController) selfHealStaleCard(detail serve.TaskDetail, ch ChannelID, chatID, userID string, cardSeq int64) ActionResponse {
	n := c.notificationFromDetail(detail, ch, chatID, userID)
	doc := BuildTaskCardDoc(n, "")
	return ActionResponse{
		Toast: &ActionToast{
			Type:    "warning",
			Content: fmt.Sprintf("卡片已更新至最新状态（#%d → #%d），请核对后再操作", cardSeq, detail.State.TransitionSeq),
		},
		UpdatedDoc: &doc,
	}
}

func (c *InteractionController) notificationFromDetail(detail serve.TaskDetail, ch ChannelID, chatID, userID string) serve.Notification {
	st := detail.State
	n := serve.Notification{
		TaskID:                 st.TaskID,
		RepoAlias:              detail.RepoAlias,
		TransitionSeq:          st.TransitionSeq,
		Stage:                  st.CurrentStage,
		Event:                  "card_action",
		TargetChannelID:        string(ch),
		TargetChatID:           chatID,
		TaskStatus:             st.TaskStatus,
		QualityStatus:          st.QualityStatus,
		ConsoleURL:             c.buildTaskURL(st.TaskID, "overview", ch, userID),
		ConsoleDiffURL:         c.buildTaskURL(st.TaskID, "diff", ch, userID),
		ConsoleEvidenceURL:     c.buildTaskURL(st.TaskID, "evidence", ch, userID),
		VerificationConclusion: serve.VerificationConclusionForState(st),
		DiffStat:               detail.DiffStat,
		DeliveryReadiness:      detail.DeliveryReadiness,
	}
	serve.PopulateNotificationFromState("", st, &n, func(string) bool { return detail.ActiveJob })
	n.Blocking = detail.OpenBlockingItems()
	return n
}

func (c *InteractionController) buildRootURL(ch ChannelID, userID string) string {
	if c.consoleBaseURL == "" {
		return ""
	}
	if c.handoff != nil {
		return c.handoff.BuildRootURL(c.consoleBaseURL, string(ch), userID)
	}
	return c.consoleBaseURL + "/"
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

func confirmForAction(action string) *ConfirmSpec {
	switch action {
	case "approve_design", "resume":
		return &ConfirmSpec{Title: "确认设计并进入开发？", Text: "将按当前通过评审的设计稿启动代码实现与独立评审。"}
	case "cancel":
		return &ConfirmSpec{Title: "确认中止正在运行的任务？", Text: "将安全停止当前阶段子进程组并暂停任务。"}
	case "commit_merge", "commit_local":
		return &ConfirmSpec{Title: "确认本地合并提交？", Text: "将已校验补丁合入原仓库当前本地分支并执行 git commit（绝不 push）。"}
	default:
		return nil
	}
}
