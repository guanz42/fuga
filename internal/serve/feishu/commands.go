package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"fuga/internal/engine"
	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/validator"
)

// InboundMessage is the normalized representation of a Feishu im.message.receive_v1 text message,
// decoupling command security guards and parsing from the SDK wire structs for offline testing.
type InboundMessage struct {
	EventID    string
	MessageID  string
	ChatID     string
	OpenID     string
	SenderType string
	Text       string
}

// ReplyFunc delivers a text reply back to the originating Feishu message/chat.
type ReplyFunc func(ctx context.Context, messageID, chatID, text string) error

// ReplyCardFunc delivers an interactive card JSON reply back to the originating Feishu message/chat.
type ReplyCardFunc func(ctx context.Context, messageID, chatID, cardJSON string) error

// CommandConfig controls whitelist authorization for inbound Feishu remote commands (Q-008).
type CommandConfig struct {
	AllowedOpenIDs []string
	AllowedChatIDs []string
}

// CommandHandler authorizes, deduplicates, parses, and dispatches inbound Feishu remote commands
// per docs/TECH_DESIGN.md §8.2 and R-AC-06.
type CommandHandler struct {
	allowedOpenIDs     map[string]struct{}
	allowedChatIDs     map[string]struct{}
	deduper            serve.EventDeduper
	svc                serve.CommandService
	reply              ReplyFunc
	replyCard          ReplyCardFunc
	menuChatRestricted bool
	menuPushCard       PushCardFunc
	menuPushText       SendTextFunc
	menuTracker        serve.AsyncTracker
}

// SetCardReply configures the interactive card reply callback used by commands such as `new`.
func (h *CommandHandler) SetCardReply(fn ReplyCardFunc) {
	if h != nil {
		h.replyCard = fn
	}
}

// NewCommandHandler constructs a CommandHandler with Fail-Closed whitelists.
func NewCommandHandler(cfg CommandConfig, deduper serve.EventDeduper, svc serve.CommandService, reply ReplyFunc) *CommandHandler {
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
	return &CommandHandler{
		allowedOpenIDs:     openSet,
		allowedChatIDs:     chatSet,
		deduper:            deduper,
		svc:                svc,
		reply:              reply,
		menuChatRestricted: len(cfg.AllowedChatIDs) > 0,
	}
}

// HandleMessage runs the strict security pipeline:
//  1. event_id replay check
//  2. sender type filter
//  3. allowed_open_ids (Fail-Closed when empty) & optional allowed_chat_ids check
//  4. persistent event_id claim before any command execution
//  5. parse & dispatch
func (h *CommandHandler) HandleMessage(ctx context.Context, msg InboundMessage) error {
	eventID := strings.TrimSpace(msg.EventID)
	if eventID != "" && h.deduper != nil && h.deduper.HasProcessedEvent(eventID) {
		return nil
	}
	if msg.SenderType != "" && msg.SenderType != "user" {
		return nil
	}

	// Fail-Closed whitelist: empty AllowedOpenIDs disables ALL remote commands (including list/status).
	// Log sender/chat IDs to local stderr so the owner can easily copy them into ~/.fuga/config.json
	// on initial setup without leaking them back into the Feishu chat.
	openID := strings.TrimSpace(msg.OpenID)
	chatID := strings.TrimSpace(msg.ChatID)
	if len(h.allowedOpenIDs) == 0 {
		slog.Info("feishu: inbound message rejected (allowed_open_ids is empty; add open_id to ~/.fuga/config.json to enable)",
			"open_id", openID, "chat_id", chatID, "event_id", eventID)
		return h.sendReply(ctx, msg, "远程遥控未启用：请在全局配置设置 remote.feishu.allowed_open_ids")
	}
	if _, ok := h.allowedOpenIDs[openID]; !ok {
		slog.Warn("feishu: inbound message rejected (sender not in allowed_open_ids)",
			"open_id", openID, "chat_id", chatID, "event_id", eventID)
		return h.sendReply(ctx, msg, "无权限：当前发送者不在 remote.feishu.allowed_open_ids 白名单内")
	}
	if len(h.allowedChatIDs) > 0 {
		if _, ok := h.allowedChatIDs[chatID]; !ok {
			slog.Warn("feishu: inbound message rejected (chat not in allowed_chat_ids)",
				"open_id", openID, "chat_id", chatID, "event_id", eventID)
			return h.sendReply(ctx, msg, "无权限：当前会话不在 remote.feishu.allowed_chat_ids 白名单内")
		}
	}

	// Persist event_id atomically BEFORE executing the command to prevent duplicate writes on reconnect.
	if eventID != "" && h.deduper != nil {
		already, err := h.deduper.ClaimEvent(eventID)
		if err != nil {
			slog.Warn("feishu: failed to persist event_id dedupe; refusing command", "event_id", eventID, "error", err)
			return h.sendReply(ctx, msg, fmt.Sprintf("事件去重落盘失败，已拒绝执行：%v", err))
		}
		if already {
			return nil
		}
	}

	return h.dispatchCommand(ctx, msg)
}

func (h *CommandHandler) sendReply(ctx context.Context, msg InboundMessage, text string) error {
	if h.reply == nil {
		return nil
	}
	return h.reply(ctx, msg.MessageID, msg.ChatID, text)
}

func (h *CommandHandler) dispatchCommand(ctx context.Context, msg InboundMessage) error {
	cmd, err := ParseCommand(msg.Text)
	if err != nil {
		return h.sendReply(ctx, msg, fmt.Sprintf("指令格式错误：%v\n\n%s", err, commandHelp()))
	}
	if h.svc == nil {
		return h.sendReply(ctx, msg, "服务尚未就绪")
	}
	if cmd.Name == "new" {
		aliases := h.svc.AllowedRepoAliases()
		if len(aliases) == 0 {
			return h.sendReply(ctx, msg, "远程建单未启用：请在全局 ~/.fuga/config.json 配置 remote.allowed_repos")
		}
		if h.replyCard != nil {
			cardJSON, cerr := BuildCreateTaskCard(aliases)
			if cerr != nil {
				return h.sendReply(ctx, msg, fmt.Sprintf("生成新建任务表单卡片失败：%v", cerr))
			}
			return h.replyCard(ctx, msg.MessageID, msg.ChatID, cardJSON)
		}
		return h.sendReply(ctx, msg, "当前可用仓库别名："+strings.Join(aliases, ", "))
	}
	return h.sendReply(ctx, msg, h.executeCommand(cmd))
}

func (h *CommandHandler) executeCommand(cmd ParsedCommand) string {
	switch cmd.Name {
	case "help":
		return commandHelp()

	case "repos":
		aliases := h.svc.AllowedRepoAliases()
		if len(aliases) == 0 {
			return "当前未配置 remote.allowed_repos，请在全局 ~/.fuga/config.json 中配置后再远程建单。"
		}
		var b strings.Builder
		b.WriteString(fmt.Sprintf("已注册仓库别名（共 %d 个）：\n", len(aliases)))
		for _, alias := range aliases {
			b.WriteString("- " + alias + "\n")
		}
		return strings.TrimRight(b.String(), "\n")

	case "list":
		tasks, err := h.svc.ListTasks()
		if err != nil {
			return fmt.Sprintf("读取任务列表失败。%s", serve.ActionErrorText(err))
		}
		if len(tasks) == 0 {
			return "暂无任务。"
		}
		var b strings.Builder
		b.WriteString(fmt.Sprintf("任务列表（共 %d 个）：\n", len(tasks)))
		for _, t := range tasks {
			if t.Corrupt {
				b.WriteString(fmt.Sprintf("- %s：任务状态无法读取\n", t.TaskID))
				continue
			}
			label := t.TaskID
			if strings.TrimSpace(t.Title) != "" {
				label = fmt.Sprintf("%s（%s）", t.Title, t.TaskID)
			}
			b.WriteString(fmt.Sprintf("- %s | %s | 质量结论 %s | 当前阶段 %s | 模型调用 %d/%d\n",
				label, taskStatus(t.TaskStatus), qualityStatus(t.QualityStatus),
				presentation.WithRaw(presentation.StageLabel(t.CurrentStage), t.CurrentStage), t.AgentCallsUsed, t.MaxAgentCalls))
		}
		return strings.TrimRight(b.String(), "\n")

	case "status":
		d, err := h.svc.TaskDetail(cmd.TaskID)
		if err != nil {
			return fmt.Sprintf("查询任务 %s 失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		var b strings.Builder
		st := d.State
		if strings.TrimSpace(st.Title) != "" {
			b.WriteString(fmt.Sprintf("任务 %s（%s）\n", st.Title, st.TaskID))
		} else {
			b.WriteString(fmt.Sprintf("任务 %s\n", st.TaskID))
		}
		b.WriteString(fmt.Sprintf("任务状态 %s | 质量结论 %s | 当前阶段 %s | 进程状态 %s\n",
			taskStatus(st.TaskStatus), qualityStatus(st.QualityStatus),
			presentation.WithRaw(presentation.StageLabel(st.CurrentStage), st.CurrentStage),
			presentation.WithRaw(presentation.ProcessStateLabel(st.ProcessState), st.ProcessState)))
		if devM, revM := serve.FormatModelBinding(st.Models.Dev), serve.FormatModelBinding(st.Models.Review); devM != "" || revM != "" {
			b.WriteString(fmt.Sprintf("Agent 模型：开发 %s | 评审 %s\n", fallbackDash(devM), fallbackDash(revM)))
		}
		b.WriteString(fmt.Sprintf("修订次数：设计 %d/%d，代码 %d/%d | 模型调用 %d/%d | 运行托管中：%s\n",
			st.DesignRevisionCount, st.MaxRevisions, st.CodeRevisionCount, st.MaxRevisions,
			st.AgentCallsUsed, st.MaxAgentCalls, presentation.YesNo(d.ActiveJob)))
		if del := st.Evidence.Delivery; del != nil && del.CommitSHA != "" {
			b.WriteString(fmt.Sprintf("本地提交：分支 %s（%s，未 push）\n", del.Branch, shortCommitSHA(del.CommitSHA)))
		}
		var blockingLines []string
		for _, rev := range d.ActiveReviews {
			if rev.Error != "" {
				fmt.Fprintf(&b, "评审报告无法读取（%s，--report %s）\n", rev.ReportPath, rev.AttemptID)
				continue
			}
			for _, f := range rev.Findings {
				if f.Disposition == validator.StatusOpen {
					blockingLines = append(blockingLines, fmt.Sprintf("- [%s] %s (%s) --report %s: %s",
						presentation.SeverityLabel(f.Severity), f.ID, presentation.StageLabel(rev.Stage), rev.AttemptID, f.Claim))
				}
			}
		}
		if len(blockingLines) > 0 {
			b.WriteString("阻塞项：\n")
			for _, l := range blockingLines {
				b.WriteString(l + "\n")
			}
		}
		return strings.TrimRight(b.String(), "\n")

	case "resume":
		var err error
		if cmd.RebindModels {
			err = h.svc.StartResumeWithOptions(cmd.TaskID, engine.ResumeOptions{
				FromStage:    cmd.FromStage,
				RebindModels: true,
			})
		} else {
			err = h.svc.StartResume(cmd.TaskID, cmd.FromStage)
		}
		if err != nil {
			return fmt.Sprintf("恢复任务 %s 被拒绝。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		var opts []string
		if cmd.FromStage != "" {
			opts = append(opts, "起始阶段 "+cmd.FromStage)
		}
		if cmd.RebindModels {
			opts = append(opts, "已请求重绑模型")
		}
		if len(opts) > 0 {
			return fmt.Sprintf("已受理恢复任务 %s（%s），后续进度将通过卡片通知。", cmd.TaskID, strings.Join(opts, "，"))
		}
		return fmt.Sprintf("已受理恢复任务 %s，后续进度将通过卡片通知。", cmd.TaskID)

	case "ignore":
		st, err := h.svc.Ignore(cmd.TaskID, cmd.ReportID, cmd.FindingID, cmd.Reason)
		if err != nil {
			return fmt.Sprintf("忽略 %s/%s 失败。%s", cmd.TaskID, cmd.FindingID, serve.ActionErrorText(err))
		}
		return fmt.Sprintf("已记录忽略 %s（任务 %s，任务状态 %s，质量结论 %s）",
			cmd.FindingID, st.TaskID, taskStatus(st.TaskStatus), qualityStatus(st.QualityStatus))

	case "export":
		res, err := h.svc.Export(cmd.TaskID, cmd.Force)
		if err != nil {
			return fmt.Sprintf("导出任务 %s 失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		return exportText(res.State.TaskID, res)

	case "commit":
		res, err := h.svc.CommitLocal(cmd.TaskID, engine.CommitOptions{
			Branch:    cmd.Branch,
			Message:   cmd.Message,
			NewBranch: cmd.NewBranch,
		})
		if err != nil {
			return fmt.Sprintf("本地提交任务 %s 失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		return commitText(res)

	case "cancel":
		if err := h.svc.Cancel(cmd.TaskID); err != nil {
			return fmt.Sprintf("中止任务 %s 失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		return fmt.Sprintf("已请求中止任务 %s，正在安全停止当前阶段子进程组。", cmd.TaskID)

	case "diff":
		preview, err := h.svc.TaskPreview(cmd.TaskID, "diff")
		if err != nil {
			return fmt.Sprintf("查看任务 %s 变更失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		return fmt.Sprintf("任务 %s 代码变更：\n%s", cmd.TaskID, preview)

	case "show":
		preview, err := h.svc.TaskPreview(cmd.TaskID, cmd.PreviewKind)
		if err != nil {
			return fmt.Sprintf("查看任务 %s %s 失败。%s", cmd.TaskID, cmd.PreviewKind, serve.ActionErrorText(err))
		}
		return fmt.Sprintf("任务 %s（%s）：\n%s", cmd.TaskID, cmd.PreviewKind, preview)

	case "feedback":
		if err := h.svc.SubmitDecisionAndResume(cmd.TaskID, cmd.Reason); err != nil {
			return fmt.Sprintf("提交任务 %s 修改意见失败。%s", cmd.TaskID, serve.ActionErrorText(err))
		}
		return fmt.Sprintf("已写入任务 %s 的设计修改意见并开始重写设计，后续进度将在主卡片实时更新。", cmd.TaskID)

	default:
		return commandHelp()
	}
}

func fallbackDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "未绑定"
	}
	return s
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
	nextHint := "现在可直接发送 new 开启下一轮本地迭代。"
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

func commandHelp() string {
	return strings.TrimSpace(`可用指令：
- new / 新建（弹出新建任务表单卡片）
- repos（查看已注册仓库别名）
- list
- status <task-id>
- diff <task-id>（查看代码变更统计与摘要）
- show <task-id> <design|delivery|logs>（查看设计稿/交付报告/日志摘要）
- feedback <task-id> "<意见>"（写入 decision.md 并自动重跑设计/开发）
- cancel <task-id>（中止运行中的托管任务）
- resume <task-id> [--from <stage>] [--rebind-models]
- ignore <task-id> <finding-id> --reason "<text>" [--report <attempt-id>]
- export <task-id> [--force]
- commit <task-id> [--message "<text>"] [--branch <name> | --new-branch]（仅本地提交，不 push）`)
}

// ParsedCommand is the structured result of parsing a Feishu remote text command.
type ParsedCommand struct {
	Name         string
	TaskID       string
	FromStage    string
	FindingID    string
	Reason       string
	ReportID     string
	PreviewKind  string
	Branch       string
	Message      string
	NewBranch    bool
	Force        bool
	RebindModels bool
}

// ParseCommand strips leading @mentions and tokenizes a shell-like Fuga remote command.
func ParseCommand(raw string) (ParsedCommand, error) {
	tokens, err := splitShellTokens(raw)
	if err != nil {
		return ParsedCommand{}, err
	}
	// Strip leading Feishu @mention placeholders such as "@_user_1" or "@fuga-bot".
	for len(tokens) > 0 && strings.HasPrefix(tokens[0], "@") {
		tokens = tokens[1:]
	}
	// Allow optional leading "fuga" prefix for ergonomics.
	if len(tokens) > 0 && strings.EqualFold(tokens[0], "fuga") {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return ParsedCommand{Name: "help"}, nil
	}

	verb := strings.ToLower(tokens[0])
	args := tokens[1:]

	switch verb {
	case "help", "-h", "--help":
		return ParsedCommand{Name: "help"}, nil

	case "new", "新建":
		if len(args) != 0 {
			return ParsedCommand{}, fmt.Errorf("new 不接受额外参数")
		}
		return ParsedCommand{Name: "new"}, nil

	case "repos":
		if len(args) != 0 {
			return ParsedCommand{}, fmt.Errorf("repos 不接受额外参数")
		}
		return ParsedCommand{Name: "repos"}, nil

	case "list":
		if len(args) != 0 {
			return ParsedCommand{}, fmt.Errorf("list 不接受额外参数")
		}
		return ParsedCommand{Name: "list"}, nil

	case "status":
		if len(args) != 1 {
			return ParsedCommand{}, fmt.Errorf("用法：status <task-id>")
		}
		return ParsedCommand{Name: "status", TaskID: args[0]}, nil

	case "resume":
		if len(args) < 1 {
			return ParsedCommand{}, fmt.Errorf("用法：resume <task-id> [--from <stage>] [--rebind-models]")
		}
		cmd := ParsedCommand{Name: "resume", TaskID: args[0]}
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--from":
				if i+1 >= len(args) {
					return ParsedCommand{}, fmt.Errorf("--from 缺少阶段参数")
				}
				i++
				cmd.FromStage = args[i]
			case "--rebind-models":
				cmd.RebindModels = true
			default:
				if strings.HasPrefix(args[i], "--from=") {
					cmd.FromStage = strings.TrimPrefix(args[i], "--from=")
				} else {
					return ParsedCommand{}, fmt.Errorf("resume 未知参数 %q", args[i])
				}
			}
		}
		return cmd, nil

	case "ignore":
		if len(args) < 2 {
			return ParsedCommand{}, fmt.Errorf(`用法：ignore <task-id> <finding-id> --reason "<text>" [--report <attempt-id>]`)
		}
		cmd := ParsedCommand{Name: "ignore", TaskID: args[0], FindingID: args[1]}
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--reason":
				if i+1 >= len(args) {
					return ParsedCommand{}, fmt.Errorf("--reason 缺少原因文本")
				}
				i++
				cmd.Reason = args[i]
			case "--report":
				if i+1 >= len(args) {
					return ParsedCommand{}, fmt.Errorf("--report 缺少 attempt_id")
				}
				i++
				cmd.ReportID = args[i]
			default:
				switch {
				case strings.HasPrefix(args[i], "--reason="):
					cmd.Reason = strings.TrimPrefix(args[i], "--reason=")
				case strings.HasPrefix(args[i], "--report="):
					cmd.ReportID = strings.TrimPrefix(args[i], "--report=")
				default:
					return ParsedCommand{}, fmt.Errorf("ignore 未知参数 %q", args[i])
				}
			}
		}
		if strings.TrimSpace(cmd.Reason) == "" {
			return ParsedCommand{}, fmt.Errorf("ignore 必须提供非空 --reason")
		}
		return cmd, nil

	case "export":
		if len(args) < 1 {
			return ParsedCommand{}, fmt.Errorf("用法：export <task-id> [--force]")
		}
		cmd := ParsedCommand{Name: "export", TaskID: args[0]}
		for i := 1; i < len(args); i++ {
			if args[i] == "--force" {
				cmd.Force = true
			} else {
				return ParsedCommand{}, fmt.Errorf("export 未知参数 %q", args[i])
			}
		}
		return cmd, nil

	case "commit":
		if len(args) < 1 {
			return ParsedCommand{}, fmt.Errorf(`用法：commit <task-id> [--message "<text>"] [--branch <name> | --new-branch]`)
		}
		cmd := ParsedCommand{Name: "commit", TaskID: args[0]}
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--message", "-m":
				if i+1 >= len(args) {
					return ParsedCommand{}, fmt.Errorf("--message 缺少提交说明")
				}
				i++
				cmd.Message = args[i]
			case "--branch":
				if i+1 >= len(args) {
					return ParsedCommand{}, fmt.Errorf("--branch 缺少分支名称")
				}
				i++
				cmd.Branch = args[i]
			case "--new-branch":
				cmd.NewBranch = true
			default:
				switch {
				case strings.HasPrefix(args[i], "--message="):
					cmd.Message = strings.TrimPrefix(args[i], "--message=")
				case strings.HasPrefix(args[i], "--branch="):
					cmd.Branch = strings.TrimPrefix(args[i], "--branch=")
				default:
					return ParsedCommand{}, fmt.Errorf("commit 未知参数 %q", args[i])
				}
			}
		}
		return cmd, nil

	case "cancel":
		if len(args) != 1 {
			return ParsedCommand{}, fmt.Errorf("用法：cancel <task-id>")
		}
		return ParsedCommand{Name: "cancel", TaskID: args[0]}, nil

	case "diff":
		if len(args) != 1 {
			return ParsedCommand{}, fmt.Errorf("用法：diff <task-id>")
		}
		return ParsedCommand{Name: "diff", TaskID: args[0]}, nil

	case "show":
		if len(args) != 2 {
			return ParsedCommand{}, fmt.Errorf("用法：show <task-id> <design|delivery|logs>")
		}
		kind := strings.ToLower(strings.TrimSpace(args[1]))
		switch kind {
		case "design", "delivery", "logs":
			return ParsedCommand{Name: "show", TaskID: args[0], PreviewKind: kind}, nil
		default:
			return ParsedCommand{}, fmt.Errorf("show 类型仅支持 design / delivery / logs，收到 %q", args[1])
		}

	case "feedback", "decide":
		if len(args) < 2 {
			return ParsedCommand{}, fmt.Errorf(`用法：feedback <task-id> "<修改意见>"`)
		}
		text := strings.TrimSpace(strings.Join(args[1:], " "))
		if text == "" {
			return ParsedCommand{}, fmt.Errorf("修改意见不能为空")
		}
		return ParsedCommand{Name: "feedback", TaskID: args[0], Reason: text}, nil

	default:
		return ParsedCommand{Name: "help"}, nil
	}
}

// splitShellTokens splits s by whitespace while respecting single/double quotes and backslash escapes.
func splitShellTokens(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	var quote rune
	escaped := false

	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}
		if quote != 0 {
			if quote == '"' && r == '\\' {
				escaped = true
				continue
			}
			if r == quote {
				quote = 0
				continue
			}
			cur.WriteRune(r)
			inToken = true
			continue
		}
		switch r {
		case '\\':
			escaped = true
			inToken = true
		case '"', '\'':
			quote = r
			inToken = true
		case ' ', '\t', '\n', '\r':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if escaped || quote != 0 {
		return nil, fmt.Errorf("引号或转义未闭合")
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

// BuildEventDispatcher registers Feishu text messages, configured bot menu pushes, and optional card actions.
func BuildEventDispatcher(h *CommandHandler, cardHandlers ...*CardActionHandler) *dispatcher.EventDispatcher {
	disp := dispatcher.NewEventDispatcher("", "").OnP2MessageReceiveV1(func(ctx context.Context, ev *larkim.P2MessageReceiveV1) error {
		if h == nil || ev == nil || ev.Event == nil || ev.Event.Message == nil {
			return nil
		}
		msg := ev.Event.Message
		if msg.MessageType == nil || *msg.MessageType != "text" {
			return nil
		}
		var body struct {
			Text string `json:"text"`
		}
		if msg.Content != nil {
			if err := json.Unmarshal([]byte(*msg.Content), &body); err != nil {
				return nil
			}
		}
		in := InboundMessage{
			MessageID: deref(msg.MessageId),
			ChatID:    deref(msg.ChatId),
			Text:      body.Text,
		}
		if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
			in.EventID = ev.EventV2Base.Header.EventID
		}
		if ev.Event.Sender != nil {
			in.SenderType = deref(ev.Event.Sender.SenderType)
			if ev.Event.Sender.SenderId != nil {
				in.OpenID = deref(ev.Event.Sender.SenderId.OpenId)
			}
		}
		if err := h.HandleMessage(ctx, in); err != nil {
			slog.Warn("feishu: handle inbound message failed", "event_id", in.EventID, "error", err)
		}
		return nil
	})
	if h != nil && (h.menuPushCard != nil || h.menuPushText != nil) {
		disp.OnCustomizedEvent("application.bot.menu_v6", h.handleSDKBotMenu)
	}
	if len(cardHandlers) > 0 && cardHandlers[0] != nil {
		ch := cardHandlers[0]
		disp.OnP2CardActionTrigger(func(ctx context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			return handleSDKCardAction(ctx, ch, ev), nil
		})
	}
	return disp
}

func handleSDKCardAction(ctx context.Context, ch *CardActionHandler, ev *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
	in := InboundCardAction{
		Value:     map[string]string{},
		FormValue: map[string]string{},
	}
	if ev != nil {
		if ev.EventV2Base != nil && ev.EventV2Base.Header != nil {
			in.EventID = ev.EventV2Base.Header.EventID
		}
		if ev.Event != nil {
			if ev.Event.Operator != nil {
				in.OperatorOpenID = ev.Event.Operator.OpenID
			}
			if ev.Event.Context != nil {
				in.OpenMessageID = ev.Event.Context.OpenMessageID
				in.OpenChatID = ev.Event.Context.OpenChatID
			}
			if ev.Event.Action != nil {
				for k, v := range ev.Event.Action.Value {
					if v == nil {
						in.Value[k] = ""
					} else {
						in.Value[k] = fmt.Sprint(v)
					}
				}
				for k, v := range ev.Event.Action.FormValue {
					if v == nil {
						in.FormValue[k] = ""
					} else {
						in.FormValue[k] = fmt.Sprint(v)
					}
				}
			}
		}
	}
	res := ch.HandleCardAction(ctx, in)
	resp := &callback.CardActionTriggerResponse{}
	if res.Toast != nil {
		resp.Toast = &callback.Toast{
			Type:    res.Toast.Type,
			Content: res.Toast.Content,
		}
	}
	if res.UpdatedCard != nil {
		resp.Card = &callback.Card{
			Type: "raw",
			Data: res.UpdatedCard,
		}
	}
	return resp
}

// NewSDKReplyFunc returns a ReplyFunc that sends plain text replies using the Feishu IM Reply API.
func NewSDKReplyFunc(client *lark.Client) ReplyFunc {
	return func(ctx context.Context, messageID, _ string, text string) error {
		if client == nil || strings.TrimSpace(messageID) == "" {
			return nil
		}
		payload, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(messageID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType(larkim.MsgTypeText).
				Content(string(payload)).
				Build()).
			Build()
		resp, err := client.Im.Message.Reply(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu: reply message: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu: reply message failed: code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
}

// NewSDKReplyCardFunc returns a ReplyCardFunc that replies with an interactive card JSON message
// using the Feishu IM Reply API.
func NewSDKReplyCardFunc(client *lark.Client) ReplyCardFunc {
	return func(ctx context.Context, messageID, _ string, cardJSON string) error {
		if client == nil || strings.TrimSpace(messageID) == "" {
			return nil
		}
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(messageID).
			Body(larkim.NewReplyMessageReqBodyBuilder().
				MsgType(larkim.MsgTypeInteractive).
				Content(cardJSON).
				Build()).
			Build()
		resp, err := client.Im.Message.Reply(ctx, req)
		if err != nil {
			return fmt.Errorf("feishu: reply card: %w", err)
		}
		if !resp.Success() {
			return fmt.Errorf("feishu: reply card failed: code=%d msg=%s", resp.Code, resp.Msg)
		}
		return nil
	}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
