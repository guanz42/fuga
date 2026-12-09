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
	"fuga/internal/serve"
	"fuga/internal/state"
)

func runTaskMaintenance(args []string, stdout, stderr io.Writer) int {
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(stderr)

	var status, olderThan, runsRoot string
	var dryRun bool
	flags.StringVar(&runsRoot, "runs-root", "", "override runs_root directory")
	if command == "prune" {
		flags.StringVar(&status, "status", "COMPLETED,FAILED", "comma-separated terminal statuses")
		flags.StringVar(&olderThan, "older-than", "14d", "minimum age since last update (e.g. 14d or 48h)")
		flags.BoolVar(&dryRun, "dry-run", false, "preview without deleting task directories")
	} else {
		flags.StringVar(&status, "status", "", "filter by task status")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsageOrBl
	}
	if flags.NArg() > 0 {
		return cliError(stderr, command, fmt.Errorf("unexpected argument %q", flags.Arg(0)), exitUsageOrBl)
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
				err := fmt.Errorf("invalid prune status %q; expected COMPLETED or FAILED", value)
				return cliError(stderr, command, err, exitUsageOrBl)
			}
			opts.Statuses = append(opts.Statuses, value)
		}
	} else {
		switch status {
		case "", state.TaskRunning, state.TaskWaitingUser, state.TaskCompleted, state.TaskFailed:
		default:
			return cliError(stderr, command, fmt.Errorf("unknown task status %q", status), exitUsageOrBl)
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
	tasks, err := serve.ListTasks(cfg.RunsRoot)
	if err != nil {
		return cliError(stderr, command, err, exitFailed)
	}
	if command == "list" {
		if err := writeTaskList(stdout, tasks, status); err != nil {
			return cliError(stderr, command, err, exitFailed)
		}
		return exitOK
	}
	return pruneTasks(engine.New(cfg, nil, nil), tasks, opts, stdout, stderr)
}

func writeTaskList(stdout io.Writer, tasks []serve.TaskSummary, status string) error {
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TASK_ID\tTASK_STATUS\tQUALITY_STATUS\tCURRENT_STAGE\tUPDATED_AT\tORIG_REPO")
	for _, task := range tasks {
		if status != "" && task.TaskStatus != status {
			continue
		}
		if task.Corrupt {
			fmt.Fprintf(w, "%s\tCORRUPT\t-\t-\t-\t%s\n", task.TaskID, task.Error)
			continue
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			task.TaskID, task.TaskStatus, task.QualityStatus, task.CurrentStage, task.UpdatedAt, task.OrigRepo,
		)
	}
	return w.Flush()
}

func pruneTasks(e *engine.Engine, tasks []serve.TaskSummary, opts engine.PruneOptions, stdout, stderr io.Writer) int {
	exit := exitOK
	var count int
	var total int64
	verb := "Removed"
	if opts.DryRun {
		verb = "Would remove"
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
			fmt.Fprintf(stdout, "%s %s (%d bytes)\n", verb, path, bytes)
			count++
			total += bytes
		}
	}
	fmt.Fprintf(stdout, "%s %d task(s), %d bytes total\n", verb, count, total)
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
	return 0, fmt.Errorf("invalid --older-than %q; expected a positive age such as 14d or 48h", value)
}
