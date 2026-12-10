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
	"fuga/internal/provider"
	"fuga/internal/report"
	"fuga/internal/state"
)

const version = "0.3.0"

const (
	exitOK        = 0
	exitFailed    = 1
	exitUsageOrBl = 2
)

func usage(w io.Writer) {
	fmt.Fprintln(w, `fuga — personal multi-agent R&D collaboration CLI

Usage:
  fuga <command> [options]

Commands:
  init <repo> --base <sha> --template <bug|feature> (--goal <text> | --goal-file <path>)
      [--decision-file <path>] [--env KEY=VAL ...] [--design] [--pause-after-design]
      [--test-cmd <cmd>] [--accept <text> ...] [--non-goal <text> ...]
  run <task-id>
  resume <task-id> [--from <stage>] [--rebind-models]
  ignore <task-id> <finding-id> --reason <text> [--report <attempt-id>]
  status <task-id>
  list [--runs-root <path>] [--status <RUNNING|WAITING_USER|COMPLETED|FAILED>]
  prune [--runs-root <path>] [--older-than 14d] [--status COMPLETED,FAILED] [--dry-run]
  export <task-id> [--force]
  serve [--listen 127.0.0.1:7788] [--runs-root <path>] [--token-file ~/.fuga/serve.token] [--no-feishu]
  version

Run task commands from the source repository when it sets a project-specific runs_root.

Flags:
  -h, --help     Show this help message
  -v, --version  Print fuga version`)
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
	case "init", "run", "resume", "ignore", "status", "export":
		return runCommand(args, stdout, stderr)
	case "list", "prune":
		return runTaskMaintenance(args, stdout, stderr)
	case "serve":
		return runServeCommand(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "fuga: unknown command %q\n\n", args[0])
		usage(stderr)
		return exitUsageOrBl
	}
}

func runCommand(args []string, stdout, stderr io.Writer) int {
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)

	var initReq engine.InitRequest
	var goalFile, decisionFile string
	var from, reason, reportID string
	var force, rebindModels bool
	switch command {
	case "init":
		flags.StringVar(&initReq.BaseSHA, "base", "", "base Git commit or ref")
		flags.StringVar(&initReq.Template, "template", "", "bug or feature")
		flags.StringVar(&initReq.Goal, "goal", "", "task goal")
		flags.StringVar(&goalFile, "goal-file", "", "read the task goal from a file")
		flags.StringVar(&decisionFile, "decision-file", "", "copy a file to decision.md")
		flags.Func("env", "task hook environment KEY=VAL (repeatable)", func(entry string) error {
			key, value, ok := strings.Cut(entry, "=")
			if !ok {
				return errors.New("expected KEY=VAL")
			}
			if initReq.HookEnv == nil {
				initReq.HookEnv = make(map[string]string)
			}
			initReq.HookEnv[key] = value
			return nil
		})
		flags.BoolVar(&initReq.EnableDesignStage, "design", false, "enable design and design review")
		flags.BoolVar(&initReq.PauseAfterDesign, "pause-after-design", false, "pause after design review")
		flags.StringVar(&initReq.TestCmd, "test-cmd", "", "engineering verification command")
		flags.Func("accept", "acceptance criterion (repeatable)", func(value string) error {
			initReq.AcceptanceCriteria = append(initReq.AcceptanceCriteria, value)
			return nil
		})
		flags.Func("non-goal", "out-of-scope item (repeatable)", func(value string) error {
			initReq.NonGoals = append(initReq.NonGoals, value)
			return nil
		})
	case "resume":
		flags.StringVar(&from, "from", "", "resume stage")
		flags.BoolVar(&rebindModels, "rebind-models", false, "re-probe and rebind configured dev/review providers and models")
	case "ignore":
		flags.StringVar(&reason, "reason", "", "reason for accepting the finding")
		flags.StringVar(&reportID, "report", "", "current review attempt ID")
	case "export":
		flags.BoolVar(&force, "force", false, "export a verified patch even when candidate quality has not passed")
	}

	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		flags.SetOutput(stdout)
		usage(stdout)
		flags.PrintDefaults()
		return exitOK
	}
	requiredArgs := 1
	if command == "ignore" {
		requiredArgs++
	}
	if len(args) <= requiredArgs {
		fmt.Fprintf(stderr, "fuga %s: missing required argument\n", command)
		return exitUsageOrBl
	}
	if err := flags.Parse(args[1+requiredArgs:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsageOrBl
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "fuga %s: unexpected argument %q\n", command, flags.Arg(0))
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
		st, err = e.Status(operand)
		if err == nil {
			if err := report.Status(stdout, e.TaskDir(st.TaskID), st); err != nil {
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
	}

	return cliError(stderr, command, err, engine.ExitCode(st, err))
}

func readInitFiles(flags *flag.FlagSet, req *engine.InitRequest, goalFile, decisionFile string) error {
	supplied := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { supplied[f.Name] = true })
	if supplied["goal"] == supplied["goal-file"] {
		return errors.New("supply exactly one of --goal or --goal-file")
	}
	if supplied["goal-file"] {
		data, err := os.ReadFile(goalFile)
		if err != nil {
			return fmt.Errorf("read --goal-file: %w", err)
		}
		req.Goal = string(data)
	}
	if strings.TrimSpace(req.Goal) == "" {
		return errors.New("goal is required")
	}
	if supplied["decision-file"] {
		data, err := os.ReadFile(decisionFile)
		if err != nil {
			return fmt.Errorf("read --decision-file: %w", err)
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
	dev, err := provider.NewFromConfig(provider.RoleDev, cfg.DevProvider)
	if err != nil {
		return nil, err
	}
	reviewer, err := provider.NewFromConfig(provider.RoleReview, cfg.ReviewProvider)
	if err != nil {
		return nil, err
	}
	// The CLI has already resolved the original repository's configuration for this invocation.
	opts := make([]func(*engine.Options), 0, 1+len(extraOpts))
	opts = append(opts, func(o *engine.Options) {
		o.SkipConfigReload = true
	})
	opts = append(opts, extraOpts...)
	return engine.New(cfg, dev, reviewer, opts...), nil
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
			fmt.Fprintf(w, "[%s] %s · %s: %s\n", ts, ev.Stage, ev.Event, ev.Summary)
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
			ts := time.Now().Format("15:04:05")
			switch ev.Type {
			case provider.EventToolStart:
				fmt.Fprintf(w, "[%s]   %s · tool %s\n", ts, stage, ev.Summary)
			case provider.EventModelResolved:
				fmt.Fprintf(w, "[%s]   %s · model %s\n", ts, stage, ev.RawModel)
			case provider.EventUsageUpdate:
				if ev.TokensUsed != nil {
					fmt.Fprintf(w, "[%s]   %s · tokens=%d\n", ts, stage, *ev.TokensUsed)
				}
			case provider.EventResult:
				if ev.TokensUsed != nil && ev.CostUSD != nil {
					fmt.Fprintf(w, "[%s]   %s · done (tokens=%d, cost=$%.4f)\n", ts, stage, *ev.TokensUsed, *ev.CostUSD)
				} else if ev.TokensUsed != nil {
					fmt.Fprintf(w, "[%s]   %s · done (tokens=%d)\n", ts, stage, *ev.TokensUsed)
				}
			case provider.EventTurnStarted, provider.EventTextDelta, provider.EventWarning, provider.EventError:
				if strings.TrimSpace(ev.Summary) != "" {
					fmt.Fprintf(w, "[%s]   %s · %s\n", ts, stage, ev.Summary)
				}
			}
		}
	}
}

func cliError(stderr io.Writer, command string, err error, code int) int {
	if err != nil {
		fmt.Fprintf(stderr, "fuga %s: %v\n", command, err)
	}
	return code
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}
