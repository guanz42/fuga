package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/presentation"
	"fuga/internal/provider"
	"fuga/internal/report"
	"fuga/internal/serve"
	"fuga/internal/state"
)

const version = "0.3.0"

const (
	exitOK        = 0
	exitFailed    = 1
	exitUsageOrBl = 2
)

func usage(w io.Writer) {
	fmt.Fprintln(w, `fuga — 个人多智能体研发协作工具

用法
  fuga <command> [options]

命令
  agents init  从全局配置生成独立的 agents.json（不覆盖已有文件）
  init <repo> --base <sha> --template <bug|feature> (--goal <text> | --goal-file <path>)
      [--title <text>] [--decision-file <path>] [--env KEY=VAL ...] [--design] [--pause-after-design]
      [--test-cmd <cmd>] [--accept <text> ...] [--non-goal <text> ...]
  run <task-id>
  resume <task-id> [--from <stage>] [--rebind-models]
  ignore <task-id> <finding-id> --reason <text> [--report <attempt-id>]
  status <task-id> [--raw]
  list [--raw] [--runs-root <path>] [--status <RUNNING|WAITING_USER|COMPLETED|FAILED>]
  prune [--runs-root <path>] [--older-than 14d] [--status COMPLETED,FAILED] [--dry-run]
  export <task-id> [--force]
  commit <task-id> [--message <text>] [--branch <name>] [--new-branch]
  serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--init-token] [--no-im] [--channel <id>]
  version

若原仓库设置了项目级 runs_root，请在该仓库中运行任务命令。

选项
  -h, --help     显示帮助
  -v, --version  显示 Fuga 版本`)
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsageOrBl
	}

	switch args[0] {
	case "-h", "--help", "help":
		usage(stdout)
		return exitOK
	case "-v", "--version", "version":
		fmt.Fprintf(stdout, "fuga %s\n", version)
		return exitOK
	case "init", "run", "resume", "ignore", "status", "export", "commit":
		return runCommand(args, stdout, stderr)
	case "list", "prune":
		return runTaskMaintenance(args, stdout, stderr)
	case "agents":
		if len(args) != 2 || args[1] != "init" {
			fmt.Fprintln(stderr, "用法  fuga agents init")
			return exitUsageOrBl
		}
		path, err := config.InitAgents()
		if err != nil {
			return cliError(stderr, "agents init", err, exitUsageOrBl)
		}
		fmt.Fprintln(stdout, path)
		return exitOK
	case "serve":
		return runServeCommand(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "fuga: 未知命令 %q\n\n", args[0])
		usage(stderr)
		return exitUsageOrBl
	}
}

func runCommand(args []string, stdout, stderr io.Writer) int {
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}

	var initReq engine.InitRequest
	var goalFile, decisionFile string
	var from, reason, reportID string
	var commitBranch, commitMessage string
	var force, raw, rebindModels, newBranch bool
	switch command {
	case "init":
		flags.StringVar(&initReq.BaseSHA, "base", "", "基线 Git 提交或引用")
		flags.StringVar(&initReq.Template, "template", "", "流程模板（bug 或 feature）")
		flags.StringVar(&initReq.Title, "title", "", "任务标题（可选，留空自动取任务目标首行）")
		flags.StringVar(&initReq.Goal, "goal", "", "任务目标")
		flags.StringVar(&goalFile, "goal-file", "", "从文件读取任务目标")
		flags.StringVar(&decisionFile, "decision-file", "", "将文件复制为 decision.md")
		flags.Func("env", "任务钩子环境变量 KEY=VAL（可重复）", func(entry string) error {
			key, value, ok := strings.Cut(entry, "=")
			if !ok {
				return errors.New("应使用 KEY=VAL 格式")
			}
			if initReq.HookEnv == nil {
				initReq.HookEnv = make(map[string]string)
			}
			initReq.HookEnv[key] = value
			return nil
		})
		flags.BoolVar(&initReq.EnableDesignStage, "design", false, "启用设计和设计评审")
		flags.BoolVar(&initReq.PauseAfterDesign, "pause-after-design", false, "设计评审后暂停")
		flags.StringVar(&initReq.TestCmd, "test-cmd", "", "工程验证命令")
		flags.Func("accept", "验收条件（可重复）", func(value string) error {
			initReq.AcceptanceCriteria = append(initReq.AcceptanceCriteria, value)
			return nil
		})
		flags.Func("non-goal", "不做事项（可重复）", func(value string) error {
			initReq.NonGoals = append(initReq.NonGoals, value)
			return nil
		})
	case "resume":
		flags.StringVar(&from, "from", "", "恢复起始阶段")
		flags.BoolVar(&rebindModels, "rebind-models", false, "重新探测并绑定当前配置的开发/评审后端和模型")
	case "ignore":
		flags.StringVar(&reason, "reason", "", "忽略评审问题的理由")
		flags.StringVar(&reportID, "report", "", "当前评审报告尝试 ID")
	case "status":
		flags.BoolVar(&raw, "raw", false, "保留原有的脚本输出格式")
	case "export":
		flags.BoolVar(&force, "force", false, "强制重建和校验补丁，并导出交付报告")
	case "commit":
		flags.StringVar(&commitMessage, "message", "", "本地提交说明（可选，默认使用任务标题）")
		flags.StringVar(&commitBranch, "branch", "", "在原仓库创建指定名称的独立本地分支（不修改原仓工作区，不 push）")
		flags.BoolVar(&newBranch, "new-branch", false, "在原仓库创建 fuga/<task-id> 独立本地分支（不修改原仓工作区，不 push）")
	}

	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		printCommandHelp(stdout, flags)
		return exitOK
	}
	requiredArgs := 1
	if command == "ignore" {
		requiredArgs++
	}
	if len(args) <= requiredArgs {
		fmt.Fprintf(stderr, "fuga %s: 缺少必填参数\n", command)
		return exitUsageOrBl
	}
	if err := flags.Parse(args[1+requiredArgs:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCommandHelp(stdout, flags)
			return exitOK
		}
		printCommandHelp(stderr, flags)
		return cliError(stderr, command, fmt.Errorf("参数无效：%w", err), exitUsageOrBl)
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "fuga %s: 多余的参数 %q\n", command, flags.Arg(0))
		return exitUsageOrBl
	}

	operand := args[1]
	var cfg config.Config
	var err error
	if command == "init" {
		initReq.OrigRepo = operand
		if err := readInitFiles(flags, &initReq, goalFile, decisionFile); err != nil {
			return cliError(stderr, command, err, exitUsageOrBl)
		}
		cfg, err = config.Load(operand)
	} else {
		cfg, err = loadTaskConfig()
	}
	if err != nil {
		return cliError(stderr, command, err, exitUsageOrBl)
	}

	e := engine.New(cfg, nil, nil)
	if command == "run" || command == "resume" {
		st, err := e.Status(operand)
		if err != nil {
			return cliError(stderr, command, err, engine.ExitCode(st, err))
		}
		taskConfig, err := config.Load(st.OrigRepo)
		if err != nil {
			return cliError(stderr, command, err, exitUsageOrBl)
		}
		taskConfig.RunsRoot = cfg.RunsRoot
		cfg = taskConfig
	}
	if command == "init" || command == "run" || command == "resume" {
		var optFns []func(*engine.Options)
		if command == "run" || command == "resume" {
			optFns = append(optFns, cliProgressOptions(stderr))
		}
		var err error
		e, err = workflowEngine(cfg, optFns...)
		if err != nil {
			return cliError(stderr, command, err, exitUsageOrBl)
		}
	}

	var st state.TaskState
	switch command {
	case "init":
		var id [6]byte
		if _, err := rand.Read(id[:]); err != nil {
			return cliError(stderr, command, err, exitFailed)
		}
		initReq.TaskID = "task-" + hex.EncodeToString(id[:])
		st, err = e.Init(initReq)
		if err == nil {
			fmt.Fprintf(stdout, "task_id = %s\ntask_dir = %s\n", st.TaskID, e.TaskDir(st.TaskID))
			return exitOK
		}
	case "run", "resume":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if command == "run" {
			st, err = e.Run(ctx, operand)
		} else {
			st, err = e.ResumeWithOptions(ctx, operand, engine.ResumeOptions{
				FromStage:    from,
				RebindModels: rebindModels,
			})
		}
		if st.TaskID != "" {
			fmt.Fprintf(stdout, "task_status = %s\nquality_status = %s\n", st.TaskStatus, st.QualityStatus)
		}
	case "ignore":
		findingID := args[2]
		st, err = e.Ignore(operand, reportID, findingID, reason)
		if err == nil {
			fmt.Fprintf(stdout, "%s = IGNORED\n", findingID)
			return exitOK
		}
	case "status":
		if strings.HasPrefix(operand, "disc-") {
			for _, t := range serve.LocalDiscussionTasks(cfg) {
				if t.TaskID != operand {
					continue
				}
				if _, statErr := os.Lstat(state.StatePath(e.TaskDir(operand))); !os.IsNotExist(statErr) && t.Discussion.Phase != "UNCERTAIN" {
					break
				}
				return discussionStatus(stdout, t, raw)
			}
		}
		st, err = e.Status(operand)
		if err == nil {
			formatStatus := report.Status
			if raw {
				formatStatus = report.StatusRaw
			}
			if err := formatStatus(stdout, e.TaskDir(st.TaskID), st); err != nil {
				return cliError(stderr, command, err, exitFailed)
			}
			return exitOK
		}
	case "export":
		var result engine.ExportResult
		result, err = e.Export(operand, force)
		st = result.State
		if err == nil {
			fmt.Fprintf(stdout, "candidate.patch = %s\ndelivery.md = %s\ntask_status = %s\nquality_status = %s\n",
				result.PatchPath, result.DeliveryPath, st.TaskStatus, st.QualityStatus)
		}
	case "commit":
		var result engine.CommitResult
		result, err = e.CommitLocal(operand, engine.CommitOptions{
			Branch:    commitBranch,
			Message:   commitMessage,
			NewBranch: newBranch,
		})
		st = result.State
		if err == nil {
			fmt.Fprintf(stdout, "mode = %s\nbranch = %s\ncommit_sha = %s\ncommit_message = %s\nalready_committed = %t\n",
				result.Mode, result.Branch, result.CommitSHA, result.CommitMessage, result.AlreadyCommitted)
		}
	}

	return cliError(stderr, command, err, engine.ExitCode(st, err))
}

func printCommandHelp(w io.Writer, flags *flag.FlagSet) {
	usage(w)
	flags.VisitAll(func(f *flag.Flag) {
		fmt.Fprintf(w, "  --%s  %s\n", f.Name, f.Usage)
	})
}

func readInitFiles(flags *flag.FlagSet, req *engine.InitRequest, goalFile, decisionFile string) error {
	supplied := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { supplied[f.Name] = true })
	if supplied["goal"] == supplied["goal-file"] {
		return errors.New("请提供 --goal 或 --goal-file，两者只能选一项")
	}
	if supplied["goal-file"] {
		data, err := os.ReadFile(goalFile)
		if err != nil {
			return fmt.Errorf("读取 --goal-file 失败： %w", err)
		}
		req.Goal = string(data)
	}
	if strings.TrimSpace(req.Goal) == "" {
		return errors.New("任务目标不能为空")
	}
	if supplied["decision-file"] {
		data, err := os.ReadFile(decisionFile)
		if err != nil {
			return fmt.Errorf("读取 --decision-file 失败： %w", err)
		}
		req.DecisionContent = string(data)
		req.HasDecisionContent = true
	}
	return nil
}

func loadTaskConfig() (config.Config, error) {
	// A project-specific runs_root is discoverable from its originating repository.
	if _, err := os.Stat(filepath.Join(".", ".fuga.json")); err == nil {
		return config.Load(".")
	} else if !errors.Is(err, os.ErrNotExist) {
		return config.Config{}, err
	}
	return config.Load("")
}

func workflowEngine(cfg config.Config, extraOpts ...func(*engine.Options)) (*engine.Engine, error) {
	return engine.NewConfigured(cfg, extraOpts...)
}

func cliProgressOptions(w io.Writer) func(*engine.Options) {
	var mu sync.Mutex
	var lastDeltaAt time.Time
	return func(o *engine.Options) {
		o.OnTransition = func(ev state.Event) {
			if w == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ts := time.Now().Format("15:04:05")
			fmt.Fprintf(w, "[%s] %s · %s",
				ts, presentation.StageLabel(ev.Stage), presentation.EventLabel(ev.Event))
			if diagnosis := presentation.Diagnostic(ev.ReasonCode, ev.Summary); diagnosis != "" {
				fmt.Fprintf(w, "。%s", diagnosis)
			}
			fmt.Fprintln(w)
		}
		o.OnStageEvent = func(stage, _ string, ev provider.StreamEvent) {
			if w == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ev.Type == provider.EventTextDelta {
				if time.Since(lastDeltaAt) < 3*time.Second {
					return
				}
				lastDeltaAt = time.Now()
			}
			var action string
			var detail string
			switch ev.Type {
			case provider.EventTurnStarted:
				action = "会话已开始"
			case provider.EventToolStart:
				action, detail = "调用工具", ev.Summary
			case provider.EventToolEnd:
				action, detail = "工具调用结束", ev.Summary
			case provider.EventModelResolved:
				action, detail = "已识别模型", ev.RawModel
			case provider.EventTextDelta:
				action, detail = "模型输出", ev.Summary
				if strings.TrimSpace(detail) == "" {
					return
				}
			case provider.EventUsageUpdate:
				action = "更新用量"
			case provider.EventResult:
				action = "后端执行结束"
			case provider.EventWarning:
				action, detail = "后端警告", ev.Summary
			case provider.EventError:
				action, detail = "后端错误", ev.Summary
			default:
				return
			}
			if ev.Type == provider.EventResult || ev.Type == provider.EventUsageUpdate {
				tokens, cost := "未知", "未知"
				if ev.TokensUsed != nil {
					tokens = fmt.Sprint(*ev.TokensUsed)
				}
				if ev.CostUSD != nil {
					cost = fmt.Sprintf("$%.4f", *ev.CostUSD)
				}
				detail = fmt.Sprintf("词元 %s，费用 %s", tokens, cost)
			}
			fmt.Fprintf(w, "[%s]   %s · %s", time.Now().Format("15:04:05"), presentation.StageLabel(stage), action)
			if detail != "" {
				fmt.Fprintf(w, "：%s", detail)
			}
			fmt.Fprintln(w)
		}
	}
}

func cliError(stderr io.Writer, command string, err error, code int) int {
	if err != nil {
		var engineErr *engine.EngineError
		if errors.As(err, &engineErr) {
			if diagnosis := serve.ActionCodeText(engineErr.Code); diagnosis != "" {
				fmt.Fprintf(stderr, "fuga %s [%s] %s\n", command, engineErr.Code, diagnosis)
				if msg := strings.TrimSpace(engineErr.Message); msg != "" {
					fmt.Fprintf(stderr, "详情：%s\n", msg)
				}
				if engineErr.Cause != nil {
					fmt.Fprintf(stderr, "原始原因：%v\n", engineErr.Cause)
				}
				return code
			}
		}
		fmt.Fprintf(stderr, "fuga %s 执行失败：%v\n", command, err)
	}
	return code
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}
