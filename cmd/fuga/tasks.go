package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/presentation"
	"fuga/internal/serve"
	"fuga/internal/state"
)

func runTaskMaintenance(args []string, stdout, stderr io.Writer) int {
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {}

	var status, olderThan, runsRoot string
	var dryRun, raw bool
	flags.StringVar(&runsRoot, "runs-root", "", "覆盖 runs_root 目录")
	if command == "prune" {
		flags.StringVar(&status, "status", "COMPLETED,FAILED", "以逗号分隔的终态")
		flags.StringVar(&olderThan, "older-than", "14d", "距最后更新的最短时间（如 14d 或 48h）")
		flags.BoolVar(&dryRun, "dry-run", false, "预览将清理的任务目录")
	} else {
		flags.StringVar(&status, "status", "", "按任务状态筛选")
		flags.BoolVar(&raw, "raw", false, "保留原有的脚本输出格式")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCommandHelp(stdout, flags)
			return exitOK
		}
		printCommandHelp(stderr, flags)
		return cliError(stderr, command, fmt.Errorf("参数无效：%w", err), exitUsageOrBl)
	}
	if flags.NArg() > 0 {
		return cliError(stderr, command, fmt.Errorf("多余的参数 %q", flags.Arg(0)), exitUsageOrBl)
	}

	var opts engine.PruneOptions
	if command == "prune" {
		age, err := parsePruneAge(olderThan)
		if err != nil {
			return cliError(stderr, command, err, exitUsageOrBl)
		}
		opts = engine.PruneOptions{Before: time.Now().Add(-age), DryRun: dryRun}
		for _, raw := range strings.Split(status, ",") {
			value := strings.TrimSpace(raw)
			if value != state.TaskCompleted && value != state.TaskFailed {
				err := fmt.Errorf("不支持清理状态 %q，请使用 COMPLETED 或 FAILED", value)
				return cliError(stderr, command, err, exitUsageOrBl)
			}
			opts.Statuses = append(opts.Statuses, value)
		}
	} else {
		switch status {
		case "", state.TaskRunning, state.TaskWaitingUser, state.TaskCompleted, state.TaskFailed:
		default:
			return cliError(stderr, command, fmt.Errorf("未知任务状态 %q", status), exitUsageOrBl)
		}
	}

	var cfg config.Config
	var err error
	if runsRoot == "" {
		cfg, err = loadTaskConfig()
	} else {
		cfg.RunsRoot, err = config.ValidateRunsRoot(runsRoot, "")
	}
	if err != nil {
		return cliError(stderr, command, err, exitUsageOrBl)
	}
	var pending []serve.TaskSummary
	if command == "list" && runsRoot == "" {
		pending = serve.LocalDiscussionTasks(cfg)
	}
	tasks, err := serve.ListTasks(cfg.RunsRoot)
	if err != nil {
		return cliError(stderr, command, err, exitFailed)
	}
	if command == "list" {
		if err := writeTaskList(stdout, serve.MergeTaskStages(tasks, pending), status, raw); err != nil {
			return cliError(stderr, command, err, exitFailed)
		}
		return exitOK
	}
	return pruneTasks(engine.New(cfg, nil, nil), tasks, opts, stdout, stderr)
}

func writeTaskList(stdout io.Writer, tasks []serve.TaskSummary, status string, raw bool) error {
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	if raw {
		fmt.Fprintln(w, "TASK_ID\tTASK_STATUS\tQUALITY_STATUS\tCURRENT_STAGE\tUPDATED_AT\tORIG_REPO")
	} else {
		fmt.Fprintln(w, "任务 ID\t标题\t任务状态\t质量状态\t当前阶段\t更新时间\t原仓库")
	}
	var shown bool
	for _, task := range tasks {
		if status != "" && task.TaskStatus != status {
			continue
		}
		shown = true
		if task.Corrupt {
			if raw {
				fmt.Fprintf(w, "%s\tCORRUPT\t-\t-\t-\t%s\n", task.TaskID, task.Error)
			} else {
				fmt.Fprintf(w, "%s\t-\t任务状态无法读取\t-\t-\t-\t-\n", task.TaskID)
			}
			continue
		}
		taskStatus, quality, stage := task.TaskStatus, task.QualityStatus, task.CurrentStage
		if !raw {
			taskStatus = presentation.WithRaw(presentation.TaskStatusLabel(taskStatus), taskStatus)
			quality = presentation.WithRaw(presentation.QualityStatusLabel(quality), quality)
			stage = presentation.WithRaw(presentation.StageLabel(stage), stage)
			if task.Discussion != nil {
				stage += " · " + presentation.DiscussionPhaseLabel(task.Discussion.Phase)
			}
			title := task.Title
			if strings.TrimSpace(title) == "" {
				title = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", task.TaskID, title, taskStatus, quality, stage, task.UpdatedAt, task.OrigRepo)
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", task.TaskID, taskStatus, quality, stage, task.UpdatedAt, task.OrigRepo)
	}
	if !shown && !raw {
		fmt.Fprintln(w, "暂无任务")
	}
	return w.Flush()
}

func pruneTasks(e *engine.Engine, tasks []serve.TaskSummary, opts engine.PruneOptions, stdout, stderr io.Writer) int {
	exit := exitOK
	var count int
	var total int64
	verb := "已清理"
	if opts.DryRun {
		verb = "将清理"
	}
	for _, task := range tasks {
		if task.Corrupt || task.ProcessState != state.ProcessIdle || !slices.Contains(opts.Statuses, task.TaskStatus) {
			continue
		}
		updated, err := time.Parse(time.RFC3339, task.UpdatedAt)
		if err != nil || !updated.Before(opts.Before) {
			continue
		}
		path, bytes, err := e.PruneTask(task.TaskID, opts)
		if err != nil {
			exit = cliError(stderr, "prune", err, exitFailed)
			continue
		}
		if path != "" {
			fmt.Fprintf(stdout, "%s %s（%d 字节）\n", verb, path, bytes)
			count++
			total += bytes
		}
	}
	fmt.Fprintf(stdout, "%s %d 个任务，共 %d 字节\n", verb, count, total)
	return exit
}

func parsePruneAge(value string) (time.Duration, error) {
	const day = 24 * time.Hour
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 64)
		if err == nil && n > 0 && n <= uint64(math.MaxInt64/day) {
			return time.Duration(n) * day, nil
		}
	} else if age, err := time.ParseDuration(value); err == nil && age > 0 {
		return age, nil
	}
	return 0, fmt.Errorf("--older-than %q 无效，请指定正时长，例如 14d 或 48h", value)
}

func discussionStatus(w io.Writer, t serve.TaskSummary, raw bool) int {
	enum := func(v string, label func(string) string) string {
		if raw {
			return v
		}
		return presentation.WithRaw(label(v), v)
	}
	_, err := fmt.Fprintf(w, "task_id = %s\ntask_status = %s\nquality_status = %s\ncurrent_stage = %s\nprocess_state = %s\ndiscussion_phase = %s\nrepo_alias = %s\ndiscussion_version = %d\ninputs = %d\ndiscussion_calls = %d/%d\nupdated_at = %s\n",
		t.TaskID, enum(t.TaskStatus, presentation.TaskStatusLabel), enum(t.QualityStatus, presentation.QualityStatusLabel),
		enum(t.CurrentStage, presentation.StageLabel), enum(t.ProcessState, presentation.ProcessStateLabel),
		enum(t.Discussion.Phase, presentation.DiscussionPhaseLabel), t.Discussion.Repo, t.Discussion.Version, t.Discussion.Inputs,
		t.AgentCallsUsed, t.MaxAgentCalls, t.UpdatedAt)
	if err != nil {
		return exitFailed
	}
	return exitOK
}
