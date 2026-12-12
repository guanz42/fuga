package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"

	"fuga/internal/serve"
)

// PushCardFunc sends an interactive card to a user by open_id and reports transport or API errors.
type PushCardFunc func(ctx context.Context, openID, cardJSON string) error

// CommandConfig controls Feishu menu and card authorization.
type CommandConfig struct {
	AllowedOpenIDs []string
	AllowedChatIDs []string
}

type MenuHandler struct {
	Discussion         *serve.DiscussionService
	allowedOpenIDs     map[string]struct{}
	deduper            serve.EventDeduper
	svc                serve.CommandService
	menuChatRestricted bool
	menuPushCard       PushCardFunc
	menuPushText       SendTextFunc
	menuTracker        serve.AsyncTracker
}

// NewMenuHandler creates a menu handler with the configured operator whitelist.
func NewMenuHandler(cfg CommandConfig, deduper serve.EventDeduper, svc serve.CommandService) *MenuHandler {
	allowed := make(map[string]struct{}, len(cfg.AllowedOpenIDs))
	for _, id := range cfg.AllowedOpenIDs {
		if id = strings.TrimSpace(id); id != "" {
			allowed[id] = struct{}{}
		}
	}
	return &MenuHandler{
		allowedOpenIDs:     allowed,
		deduper:            deduper,
		svc:                svc,
		menuChatRestricted: len(cfg.AllowedChatIDs) > 0,
	}
}

// SetMenuPush configures proactive menu replies before building the dispatcher.
func (h *MenuHandler) SetMenuPush(card PushCardFunc, text SendTextFunc, tracker serve.AsyncTracker) {
	h.menuPushCard = card
	h.menuPushText = text
	h.menuTracker = tracker
	if (card != nil || text != nil) && h.menuChatRestricted {
		slog.Warn("feishu: bot menu replies disabled (allowed_chat_ids is non-empty)")
	}
}

func (h *MenuHandler) handleSDKBotMenu(_ context.Context, req *larkevent.EventReq) error {
	// The platform sends a string timestamp that the SDK's P2BotMenuV6 int64 field rejects.
	var ev struct {
		Header struct {
			EventID string `json:"event_id"`
			AppID   string `json:"app_id"`
			Tenant  string `json:"tenant_key"`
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
	switch key {
	case "new", "list", "help", "repos":
	default:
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
		owner := serve.DiscussionOwner{App: ev.Header.AppID, Tenant: ev.Header.Tenant, User: openID}
		if h.Discussion != nil && !h.Discussion.Allows(owner) {
			return nil
		}
		if h.menuPushCard == nil {
			return nil
		}
		aliases := h.svc.AllowedRepoAliases()
		if len(aliases) == 0 {
			slog.Warn("feishu: bot menu card push requires remote.allowed_repos", "event_id", eventID)
			return nil
		}
		send = func(ctx context.Context) error {
			if h.Discussion != nil {
				return h.Discussion.Entry(ctx, owner)
			}
			cardJSON, err := BuildCreateTaskCard(aliases)
			if err != nil {
				return err
			}
			return h.menuPushCard(ctx, openID, cardJSON)
		}
	case "list":
		if h.menuPushCard == nil {
			return nil
		}
		send = func(ctx context.Context) error {
			var pending []serve.TaskSummary
			if h.Discussion != nil {
				pending = h.Discussion.PendingTasks(&serve.DiscussionOwner{App: ev.Header.AppID, Tenant: ev.Header.Tenant, User: openID})
			}
			tasks, err := h.svc.ListTasks()
			if err != nil {
				return err
			}
			cardJSON, err := marshalCard(buildTaskListCard(serve.MergeTaskStages(tasks, pending), 0))
			if err != nil {
				return err
			}
			return h.menuPushCard(ctx, openID, cardJSON)
		}
	case "help", "repos":
		if h.menuPushText == nil {
			return nil
		}
		send = func(ctx context.Context) error {
			if key == "repos" {
				return h.menuPushText(ctx, openID, h.reposMenuText())
			}
			if h.Discussion != nil {
				return h.menuPushText(ctx, openID, "只有一个授权仓库时，直接发需求即可。多个仓库请点「新建任务」选择仓库。发“按建议整理”生成草稿，发“查看草稿”编辑或暂存。核对后点击「确认需求并启动」。也可选择「快速创建」。\n设计评审后，点「讨论这版设计」后发建议或提问。发“核对意见”检查后提交。\n"+taskMenuHelp)
			}
			return h.menuPushText(ctx, openID, menuHelp)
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

const menuHelp = "点击「新建任务」打开建单表单。" + taskMenuHelp
const taskMenuHelp = "「任务列表」可继续讨论、查看进度和处理待办。指定恢复阶段、重绑模型或自定义提交，请点任务详情中的「更多操作」。\n「仓库列表」可查看授权仓库。"

func (h *MenuHandler) reposMenuText() string {
	aliases := h.svc.AllowedRepoAliases()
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
