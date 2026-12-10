package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

const (
	hookPreContext    = "pre_context"
	hookPreCodeReview = "pre_code_review"
)

var hookEnvKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

func validateHookEnv(env map[string]string) error {
	for key, value := range env {
		if !hookEnvKey.MatchString(key) || strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("invalid hook environment entry %q", key)
		}
		switch key {
		case "PATH", "HOME", "FUGA_TASK_ID", "FUGA_STAGE", "FUGA_BASE_SHA", "FUGA_CHECKPOINT_SHA", "FUGA_REPO_DIR":
			return fmt.Errorf("protected hook environment key %q", key)
		}
		if strings.HasPrefix(key, "FUGA_SERVE_") || strings.HasPrefix(key, "FUGA_FEISHU_") {
			return fmt.Errorf("protected hook environment key %q", key)
		}
	}
	return nil
}

type hookRunInput struct {
	TaskDir          string
	RepoDir          string
	Version          int
	Stage            string
	TaskID           string
	BaseSHA          string
	CheckpointSHA    string
	IgnoreBuildGlobs []string
	Specs            []config.HookSpec
}

type hookRunOutput struct {
	Results        []state.HookEvidence
	RenderedPrompt string
}

func (e *Engine) runStageHooks(ctx context.Context, taskDir string, st *state.TaskState, cfg config.Config, stage string) (string, error) {
	hookStage, specs := hookPreContext, cfg.Hooks.PreContext
	if stage == state.StageReview {
		hookStage, specs = hookPreCodeReview, cfg.Hooks.PreCodeReview
	}
	out, err := e.runReadOnlyHooks(ctx, st, hookRunInput{
		TaskDir:          taskDir,
		RepoDir:          filepath.Join(taskDir, "repo"),
		Version:          st.Version,
		Stage:            hookStage,
		TaskID:           st.TaskID,
		BaseSHA:          st.BaseSHA,
		CheckpointSHA:    st.CheckpointSHA,
		IgnoreBuildGlobs: cfg.IgnoreBuildGlobs,
		Specs:            specs,
	})
	if stage == state.StageReview {
		st.Evidence.PreReviewHooks = out.Results
	} else {
		st.Evidence.PreContextHooks = out.Results
		if err == nil && len(specs) > 0 {
			rel := filepath.Join(fmt.Sprintf("v%d", st.Version), "hooks", hookPreContext, "rendered.txt")
			err = writeRenderedContext(filepath.Join(taskDir, rel), out.RenderedPrompt)
			if err == nil {
				st.Evidence.PreContextRenderedPath = rel
				return out.RenderedPrompt, e.commitState(taskDir, st, "pre_context_saved", state.ReasonPreContextSaved, stage, rel)
			}
			err = fmt.Errorf("save rendered pre_context: %w", err)
		}
	}
	if err != nil {
		st.TaskStatus = state.TaskWaitingUser
		if saveErr := e.commitState(taskDir, st, "hook_blocked", state.ReasonHookBlocked, stage, err.Error()); saveErr != nil {
			return "", errors.Join(err, saveErr)
		}
	}
	return out.RenderedPrompt, err
}

func writeRenderedContext(path, rendered string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".rendered-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.WriteString(f, rendered)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func loadPreContextPrompt(taskDir string, st state.TaskState) string {
	rel := st.Evidence.PreContextRenderedPath
	if !filepath.IsLocal(rel) {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(taskDir, rel))
	if err != nil {
		return ""
	}
	return string(data)
}

func (e *Engine) runReadOnlyHooks(ctx context.Context, st *state.TaskState, in hookRunInput) (hookRunOutput, error) {
	var out hookRunOutput
	if len(in.Specs) == 0 {
		return out, nil
	}

	dir := filepath.Join(fmt.Sprintf("v%d", in.Version), "hooks", in.Stage)
	if err := os.MkdirAll(filepath.Join(in.TaskDir, dir), 0o700); err != nil {
		return out, err
	}
	keys := make([]string, 0, len(st.HookEnv))
	for key := range st.HookEnv {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := os.Environ()
	for _, key := range keys {
		env = append(env, key+"="+st.HookEnv[key])
	}
	env = append(
		env,
		"FUGA_TASK_ID="+in.TaskID,
		"FUGA_STAGE="+in.Stage,
		"FUGA_BASE_SHA="+in.BaseSHA,
		"FUGA_CHECKPOINT_SHA="+in.CheckpointSHA,
		"FUGA_REPO_DIR="+in.RepoDir,
	)

	var rendered strings.Builder
	for i, spec := range in.Specs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		ev := state.HookEvidence{
			Stage:         in.Stage,
			CheckpointSHA: in.CheckpointSHA,
			Name:          spec.Name,
			LogPath:       filepath.Join(dir, fmt.Sprintf("%d-%s.log", i+1, spec.Name)),
		}
		output, err := e.runReadOnlyHook(ctx, st, in, spec, env, &ev)
		if ev.LogPath != "" {
			out.Results = append(out.Results, ev)
		}
		if err != nil {
			return out, err
		}
		if strings.TrimSpace(output) != "" {
			fmt.Fprintf(
				&rendered, "[hook: %s | exit_code=%d | truncated=%t | log=%s]\n%s\n\n",
				ev.Name, ev.ExitCode, ev.Truncated, ev.LogPath, strings.TrimSpace(output),
			)
		}
	}
	out.RenderedPrompt = rendered.String()
	return out, nil
}

func (e *Engine) runReadOnlyHook(
	ctx context.Context,
	st *state.TaskState,
	in hookRunInput,
	spec config.HookSpec,
	env []string,
	ev *state.HookEvidence,
) (string, error) {
	relPath := ev.LogPath
	ev.LogPath = ""
	logPath := filepath.Join(in.TaskDir, relPath)
	tmp, err := os.MkdirTemp(filepath.Dir(logPath), ".hook-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	stdout, stderr := filepath.Join(tmp, "stdout"), filepath.Join(tmp, "stderr")

	restoreSHA := in.CheckpointSHA
	if restoreSHA == "" {
		restoreSHA = in.BaseSHA
	}
	cleanBefore, diffBefore, err := gitops.CheckWorkspaceConsistency(in.RepoDir, restoreSHA, in.IgnoreBuildGlobs)
	if err != nil {
		return "", fmt.Errorf("check workspace before hook %q: %w", spec.Name, err)
	}
	var before string
	if in.Stage == hookPreContext {
		before, err = gitops.WorkspaceSnapshot(in.RepoDir, in.IgnoreBuildGlobs)
		if err != nil {
			return "", fmt.Errorf("snapshot workspace before hook %q: %w", spec.Name, err)
		}
	} else if !cleanBefore {
		return "", newBlockedErr(CodeTamperDetected, "workspace inconsistent before hook:\n"+diffBefore, nil)
	}

	timeout := spec.TimeoutSec
	if timeout == 0 {
		timeout = config.DefaultHookTimeoutSec
	}
	stage := state.StageReview
	if in.Stage == hookPreContext {
		stage = state.StageDev
		if st.EnableDesignStage {
			stage = state.StageDesign
		}
	}
	if _, err := e.beginTrackedAttempt(in.TaskDir, st, attemptPrep{stage: stage}); err != nil {
		return "", err
	}
	hctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	proc, runErr := e.opts.RunProcess(hctx, provider.ProcessSpec{
		Name:       "/bin/sh",
		Args:       []string{"-c", spec.Cmd},
		Dir:        in.RepoDir,
		Env:        env,
		StdoutPath: stdout,
		StderrPath: stderr,
	}, e.makeOnStart(in.TaskDir, st))
	cancel()
	ev.LogPath = relPath
	ev.ExitCode = proc.ExitCode
	var startErr *provider.StartError
	if errors.As(runErr, &startErr) {
		ev.ExitCode = -1
	}
	ev.DurationMS = proc.DurationMS
	ev.TimedOut = proc.TimedOut || errors.Is(runErr, context.DeadlineExceeded)

	var output string
	blockErr := e.finishTrackedAttempt(in.TaskDir, st, runErr)
	if blockErr != nil {
		ev.Warn = blockErr.Error()
	} else {
		workspace := hookWorkspace{restoreSHA: restoreSHA, snapshot: before, diff: diffBefore, clean: cleanBefore}
		output, blockErr = finishHook(in, spec, ev, workspace, stdout, stderr, runErr)
	}
	if err := writeHookLog(logPath, tmp, spec, *ev); err != nil {
		ev.LogPath = ""
		return "", errors.Join(blockErr, fmt.Errorf("write hook log: %w", err))
	}
	if blockErr != nil {
		return "", blockErr
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return output, nil
}

type hookWorkspace struct {
	restoreSHA string
	snapshot   string
	diff       string
	clean      bool
}

func finishHook(
	in hookRunInput,
	spec config.HookSpec,
	ev *state.HookEvidence,
	before hookWorkspace,
	stdout, stderr string,
	runErr error,
) (string, error) {
	clean, diff, err := gitops.CheckWorkspaceConsistency(in.RepoDir, before.restoreSHA, in.IgnoreBuildGlobs)
	if err == nil && in.Stage == hookPreContext {
		var after string
		after, err = gitops.WorkspaceSnapshot(in.RepoDir, in.IgnoreBuildGlobs)
		clean = after == before.snapshot && diff == before.diff
	}
	if err != nil || !clean {
		ev.Tampered = true
		ev.Warn = "hook modified repository workspace; output discarded"
		if err != nil {
			ev.Warn = "could not verify repository workspace after hook; output discarded"
		}
		diffPath := strings.TrimSuffix(filepath.Join(in.TaskDir, ev.LogPath), ".log") + "-tamper.diff"
		if err != nil {
			diff += err.Error() + "\n"
		}
		if diff == "" {
			diff = "workspace fingerprint changed\n"
		}
		if err := os.WriteFile(diffPath, []byte(diff), 0o600); err != nil {
			return "", newBlockedErr(CodeTamperDetected, ev.Warn+"; could not save tamper diff", err)
		}
		if !before.clean {
			// A reset would erase the user's edits along with any changes made by the hook.
			ev.Warn += "; preserved pre-existing workspace edits for inspection"
			return "", newBlockedErr(CodeTamperDetected, ev.Warn, nil)
		}
		if err := gitops.RestoreCheckpointClean(in.RepoDir, before.restoreSHA); err != nil {
			ev.Warn += "; could not restore clean state"
			return "", newBlockedErr(CodeTamperDetected, ev.Warn, err)
		}
		ev.Warn += " and clean state restored"
		if spec.OnError == config.HookOnErrorFail {
			return "", newBlockedErr(CodeTamperDetected, fmt.Sprintf("hook %q: %s", spec.Name, ev.Warn), nil)
		}
		return ev.Warn, nil
	}

	switch {
	case ev.TimedOut:
		ev.Warn = "hook timed out"
	case ev.ExitCode == -1 && runErr != nil:
		ev.Warn = fmt.Sprintf("hook failed (exit_code=%d): %v", ev.ExitCode, runErr)
	case ev.ExitCode != 0:
		ev.Warn = fmt.Sprintf("hook failed (exit_code=%d)", ev.ExitCode)
	case runErr != nil:
		ev.Warn = "hook execution failed"
	}
	if ev.Warn != "" && spec.OnError == config.HookOnErrorFail {
		return "", newBlockedErr(CodeStageBlocked, fmt.Sprintf("hook %q: %s", spec.Name, ev.Warn), runErr)
	}

	maxBytes := spec.MaxOutputBytes
	if maxBytes == 0 {
		maxBytes = config.DefaultHookMaxOutputBytes
	}
	data, err := readHookOutput(stdout, maxBytes)
	if err == nil && (ev.Warn != "" || len(data) == 0) {
		// Prioritize diagnostics when both streams compete for the warning's output budget.
		var diagnostics []byte
		diagnostics, err = readHookOutput(stderr, maxBytes)
		if len(diagnostics) > 0 && len(data) > 0 && diagnostics[len(diagnostics)-1] != '\n' {
			diagnostics = append(diagnostics, '\n')
		}
		data = append(diagnostics, data...)
	}
	if err != nil {
		ev.Warn = "could not read hook output"
		return "", fmt.Errorf("%s: %w", ev.Warn, err)
	}
	ev.Truncated = len(data) > maxBytes
	if ev.Truncated {
		data = data[:maxBytes]
	}
	output := strings.ToValidUTF8(string(data), "")
	if ev.Truncated {
		output += fmt.Sprintf("\n... [truncated to %d bytes; full log at %s]", maxBytes, ev.LogPath)
	}
	if ev.Warn != "" {
		return ev.Warn + "\n" + output, nil
	}
	return output, nil
}

func readHookOutput(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, int64(limit)+1))
}

func writeHookLog(path, tmp string, spec config.HookSpec, ev state.HookEvidence) error {
	log, err := os.OpenFile(filepath.Join(tmp, "combined"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(
		log, "hook: %s\nstage: %s\ncmd: %s\nexit_code: %d\nduration_ms: %d\ntimed_out: %t\ntampered: %t\n",
		ev.Name, ev.Stage, spec.Cmd, ev.ExitCode, ev.DurationMS, ev.TimedOut, ev.Tampered,
	)
	if err == nil && ev.Warn != "" {
		_, err = fmt.Fprintf(log, "warn: %s\n", ev.Warn)
	}
	for _, stream := range []string{"stdout", "stderr"} {
		if err != nil {
			break
		}
		if _, err = fmt.Fprintf(log, "\n--- %s ---\n", strings.ToUpper(stream)); err != nil {
			break
		}
		out, openErr := os.Open(filepath.Join(tmp, stream))
		if errors.Is(openErr, os.ErrNotExist) {
			continue
		}
		if openErr != nil {
			err = openErr
			break
		}
		_, err = io.Copy(log, out)
		_ = out.Close()
	}
	if err := errors.Join(err, log.Close()); err != nil {
		return err
	}
	return os.Rename(log.Name(), path)
}
