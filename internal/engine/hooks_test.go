package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"fuga/internal/config"
	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestReadOnlyHookEnvironmentAndLogs(t *testing.T) {
	eng, st, in := setupHookRun(t, hookPreCodeReview)
	t.Setenv("FUGA_STAGE", "wrong-stage")
	t.Setenv("FUGA_TASK_ID", "wrong-task")

	out, err := eng.runReadOnlyHooks(context.Background(), st, in)
	if err != nil || len(out.Results) != 0 || out.RenderedPrompt != "" {
		t.Fatalf("empty hooks: %+v, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(in.TaskDir, "v1", "hooks")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty hooks created log directory: %v", err)
	}

	in.Specs = []config.HookSpec{{
		Name: "env-check",
		Cmd: `test -n "$PATH" && command -v git >/dev/null && test -f calc.go &&
printf '%s\n' "$FUGA_TASK_ID" "$FUGA_STAGE" "$FUGA_BASE_SHA" "$FUGA_CHECKPOINT_SHA" "$FUGA_REPO_DIR" &&
printf 'stderr-marker\n' >&2`,
	}}
	eng.opts.RunProcess = func(ctx context.Context, spec provider.ProcessSpec, onStart func(int, int) error) (provider.ProcessResult, error) {
		assertHookProcessState(t, in.TaskDir, state.ProcessLaunching)
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left <= 0 || left > config.DefaultHookTimeoutSec*time.Second {
			t.Fatalf("unexpected default hook deadline: %v", deadline)
		}
		return provider.RunProcessGroup(ctx, spec, func(pid, pgid int) error {
			if err := onStart(pid, pgid); err != nil {
				return err
			}
			assertHookProcessState(t, in.TaskDir, state.ProcessRunning)
			return nil
		})
	}

	out, err = eng.runReadOnlyHooks(context.Background(), st, in)
	if err != nil || len(out.Results) != 1 {
		t.Fatalf("run hooks: %+v, %v", out, err)
	}
	ev := out.Results[0]
	if ev.ExitCode != 0 || ev.Stage != in.Stage || ev.CheckpointSHA != in.CheckpointSHA ||
		ev.Warn != "" || ev.LogPath != "v1/hooks/pre_code_review/1-env-check.log" {
		t.Fatalf("unexpected evidence: %+v", ev)
	}
	envOutput := strings.Join([]string{in.TaskID, in.Stage, in.BaseSHA, in.CheckpointSHA, in.RepoDir}, "\n")
	log := readHookTestFile(t, filepath.Join(in.TaskDir, ev.LogPath))
	for _, want := range []string{
		"hook: env-check", "stage: pre_code_review", "cmd: ", "exit_code: 0", "duration_ms: ",
		"timed_out: false", "tampered: false", "--- STDOUT ---\n" + envOutput, "--- STDERR ---\nstderr-marker",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log missing %q:\n%s", want, log)
		}
	}
	if !strings.Contains(out.RenderedPrompt, envOutput) || strings.Contains(out.RenderedPrompt, "stderr-marker") {
		t.Errorf("unexpected prompt output: %q", out.RenderedPrompt)
	}
	assertHookProcessState(t, in.TaskDir, state.ProcessIdle)
}

func TestReadOnlyHookTruncatesUTF8ButKeepsFullLog(t *testing.T) {
	eng, st, in := setupHookRun(t, hookPreContext)
	raw := strings.Repeat("a", 255) + "中tail"
	in.Specs = []config.HookSpec{{Name: "long", Cmd: "printf '%s' '" + raw + "'", MaxOutputBytes: 256}}
	out, err := eng.runReadOnlyHooks(context.Background(), st, in)
	if err != nil || len(out.Results) != 1 {
		t.Fatalf("run hooks: %+v, %v", out, err)
	}
	ev := out.Results[0]
	if !ev.Truncated || !utf8.ValidString(out.RenderedPrompt) ||
		!strings.Contains(out.RenderedPrompt, strings.Repeat("a", 255)+"\n... [truncated to 256 bytes; full log at "+ev.LogPath+"]") {
		t.Fatalf("unexpected truncation: %+v, %q", ev, out.RenderedPrompt)
	}
	if got := readHookTestFile(t, filepath.Join(in.TaskDir, ev.LogPath)); !strings.Contains(got, raw) {
		t.Fatalf("full output missing from log: %s", got)
	}
}

func TestReadOnlyHookErrorPolicies(t *testing.T) {
	eng, st, in := setupHookRun(t, hookPreCodeReview)
	longDiagnostic := strings.Repeat("a", 255) + "中tail"
	for _, tc := range []struct {
		name, cmd, policy, wantWarning, wantCode, wantOutput string
		exitCode, timeout                                    int
		truncated                                            bool
	}{
		{
			name: "warn by default", cmd: "echo summary; echo diagnostic >&2; exit 1",
			wantWarning: "exit_code=1", exitCode: 1, wantOutput: "diagnostic\nsummary",
		},
		{
			name: "fail on exit", cmd: "echo diagnostic >&2; exit 7", policy: config.HookOnErrorFail,
			wantWarning: "exit_code=7", exitCode: 7, wantCode: CodeStageBlocked,
		},
		{
			name: "warn on timeout", cmd: "printf '%s' '" + longDiagnostic + "' >&2; exec sleep 10",
			policy: config.HookOnErrorWarn, wantWarning: "timed out", exitCode: -1, timeout: 1,
			wantOutput: strings.Repeat("a", 255) + "\n... [truncated to 256 bytes; full log at ", truncated: true,
		},
		{
			name: "warn on start error", cmd: "true", policy: config.HookOnErrorWarn,
			wantWarning: "cannot start", exitCode: -1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng.opts.RunProcess = provider.RunProcessGroup
			if tc.name == "warn on start error" {
				eng.opts.RunProcess = func(context.Context, provider.ProcessSpec, func(int, int) error) (provider.ProcessResult, error) {
					return provider.ProcessResult{}, &provider.StartError{Err: errors.New("cannot start")}
				}
			}
			in.Specs = []config.HookSpec{{
				Name: "failure", Cmd: tc.cmd, OnError: tc.policy, TimeoutSec: tc.timeout, MaxOutputBytes: 256,
			}}
			out, err := eng.runReadOnlyHooks(context.Background(), st, in)
			assertHookCode(t, err, tc.wantCode)
			if len(out.Results) != 1 {
				t.Fatalf("missing hook evidence: %+v", out)
			}
			ev := out.Results[0]
			if ev.ExitCode != tc.exitCode || ev.TimedOut != (tc.timeout != 0) || ev.Truncated != tc.truncated ||
				!strings.Contains(ev.Warn, tc.wantWarning) {
				t.Errorf("unexpected evidence: %+v", ev)
			}
			if tc.wantCode != "" {
				if out.RenderedPrompt != "" {
					t.Errorf("blocking hook produced prompt output: %q", out.RenderedPrompt)
				}
				return
			}
			want := ev.Warn
			if tc.wantOutput != "" {
				want += "\n" + tc.wantOutput
			}
			if !strings.Contains(out.RenderedPrompt, want) || !utf8.ValidString(out.RenderedPrompt) {
				t.Errorf("want valid UTF-8 prompt containing %q, got %q", want, out.RenderedPrompt)
			}
			if tc.truncated {
				log := readHookTestFile(t, filepath.Join(in.TaskDir, ev.LogPath))
				if strings.Contains(out.RenderedPrompt, "中tail") || !strings.Contains(log, longDiagnostic) {
					t.Errorf("timeout diagnostic incorrectly truncated, prompt=%q, log=%q", out.RenderedPrompt, log)
				}
			}
		})
	}
}

func TestReadOnlyHooksDetectAndRestoreWorkspaceTampering(t *testing.T) {
	for _, stage := range []string{hookPreContext, hookPreCodeReview} {
		for _, policy := range []string{config.HookOnErrorWarn, config.HookOnErrorFail} {
			t.Run(stage+"/"+policy, func(t *testing.T) {
				eng, st, in := setupHookRun(t, stage)
				in.Specs = []config.HookSpec{
					{
						Name: "mutates", OnError: policy,
						Cmd: "printf dirty > dist/tracked.txt; touch untracked; printf poisoned-output",
					},
					{Name: "next", Cmd: "printf clean-output"},
				}
				out, err := eng.runReadOnlyHooks(context.Background(), st, in)
				if policy == config.HookOnErrorFail {
					assertHookCode(t, err, CodeTamperDetected)
					if len(out.Results) != 1 {
						t.Fatalf("hook after failure ran: %+v", out.Results)
					}
				} else {
					assertHookCode(t, err, "")
					if len(out.Results) != 2 || !strings.Contains(out.RenderedPrompt, "clean-output") {
						t.Fatalf("hook after warning did not run: %+v", out)
					}
				}
				ev := out.Results[0]
				if !ev.Tampered || !strings.Contains(ev.Warn, "clean state restored") ||
					strings.Contains(out.RenderedPrompt, "poisoned-output") {
					t.Fatalf("unexpected tamper result: %+v", out)
				}
				diff := readHookTestFile(t, filepath.Join(in.TaskDir, strings.TrimSuffix(ev.LogPath, ".log")+"-tamper.diff"))
				if !strings.Contains(diff, "dist/tracked.txt") || !strings.Contains(diff, "untracked") {
					t.Errorf("tamper evidence missing changes: %s", diff)
				}
				clean, dirty, err := gitops.CheckWorkspaceConsistency(in.RepoDir, in.BaseSHA, nil)
				if err != nil || !clean {
					t.Errorf("worktree not restored: %s, %v", dirty, err)
				}
			})
		}
	}
}

func TestPreContextTamperPreservesExistingEdits(t *testing.T) {
	eng, st, in := setupHookRun(t, hookPreContext)
	manual := filepath.Join(in.RepoDir, "manual.txt")
	if err := os.WriteFile(manual, []byte("manual edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.Specs = []config.HookSpec{{Name: "mutates", Cmd: "printf dirty > dist/tracked.txt"}}
	out, err := eng.runReadOnlyHooks(context.Background(), st, in)
	assertHookCode(t, err, CodeTamperDetected)
	if len(out.Results) != 1 || !out.Results[0].Tampered || readHookTestFile(t, manual) != "manual edit" {
		t.Fatalf("unexpected tamper result: %+v", out)
	}
}

func TestWorkflowPreReviewHooks(t *testing.T) {
	for _, block := range []bool{false, true} {
		name := "passes"
		if block {
			name = "blocks"
		}
		t.Run(name, func(t *testing.T) {
			origRepo, baseSHA, cfg := setupEngineEnv(t)
			cfg.Hooks.PreContext = []config.HookSpec{{Name: "context", Cmd: "printf pre-context-marker"}}
			cfg.Hooks.PreCodeReview = []config.HookSpec{{Name: "review", Cmd: "printf pre-review-marker"}}
			if block {
				cfg.Hooks.PreCodeReview[0].Cmd = "exit 7"
				cfg.Hooks.PreCodeReview[0].OnError = config.HookOnErrorFail
			}
			dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
				if !strings.Contains(req.Prompt, "pre-context-marker") {
					t.Error("dev prompt missing hook context")
				}
				return "updated implementation", os.WriteFile(
					filepath.Join(req.WorkDir, "calc.go"),
					[]byte("package sample\nfunc Div(a, b int) int { if b == 0 { return 0 }; return a / b }\n"),
					0o644,
				)
			})
			rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
				if !strings.Contains(req.Prompt, "pre-review-marker") {
					t.Error("review prompt missing hook evidence")
				}
				sha := extractCheckpointFromPrompt(t, req.Prompt)
				return makeCodeReviewJSON("deepseek-v4.1-flash", sha, false), nil
			})
			eng := newTestEngine(cfg, dev, rev)
			const taskID = "T-HOOKS"
			if _, err := eng.Init(InitRequest{
				TaskID: taskID, OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug",
				Goal: "Improve division", TestCmd: "go test -v ./...",
			}); err != nil {
				t.Fatal(err)
			}
			st, err := eng.Run(context.Background(), taskID)
			taskDir := eng.TaskDir(taskID)
			persisted, loadErr := state.Load(taskDir)
			if loadErr != nil || len(st.Evidence.PreReviewHooks) != 1 ||
				!reflect.DeepEqual(st.Evidence.PreReviewHooks, persisted.Evidence.PreReviewHooks) {
				t.Fatalf("unexpected persisted hook evidence: %+v, %v", persisted.Evidence.PreReviewHooks, loadErr)
			}
			hook := st.Evidence.PreReviewHooks[0]
			if hook.CheckpointSHA != st.CheckpointSHA {
				t.Fatalf("hook evidence bound to wrong checkpoint: %+v", hook)
			}
			if block {
				assertHookCode(t, err, CodeStageBlocked)
				if st.TaskStatus != state.TaskWaitingUser || rev.runCalls != 0 || st.AgentCallsUsed != 3 {
					t.Fatalf("task=%s, review calls=%d, budget used=%d", st.TaskStatus, rev.runCalls, st.AgentCallsUsed)
				}
				events, err := state.LoadEvents(taskDir)
				if err != nil || len(events) == 0 || events[len(events)-1].Event != "hook_blocked" {
					t.Fatalf("missing persisted hook_blocked event: %v, %v", events, err)
				}
				return
			}
			assertHookCode(t, err, "")
			if st.TaskStatus != state.TaskCompleted || st.QualityStatus != state.QualityPassed || st.AgentCallsUsed != 4 {
				t.Fatalf("task=%s, quality=%s, budget used=%d", st.TaskStatus, st.QualityStatus, st.AgentCallsUsed)
			}
			delivery := readHookTestFile(t, filepath.Join(taskDir, "delivery.md"))
			if !strings.Contains(delivery, "## External checks") || !strings.Contains(delivery, "[log]("+hook.LogPath+")") {
				t.Fatalf("delivery missing hook evidence: %s", delivery)
			}
		})
	}
}

func setupHookRun(t *testing.T, stage string) (*Engine, *state.TaskState, hookRunInput) {
	t.Helper()
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	taskDir := filepath.Join(cfg.RunsRoot, "T-HOOKS")
	in := hookRunInput{
		TaskDir: taskDir, RepoDir: filepath.Join(taskDir, "repo"), Version: 1,
		Stage: stage, TaskID: "T-HOOKS", BaseSHA: baseSHA, IgnoreBuildGlobs: cfg.IgnoreBuildGlobs,
	}
	if stage == hookPreCodeReview {
		in.CheckpointSHA = baseSHA
	}
	if err := gitops.CloneIsolatedRepo(origRepo, baseSHA, in.RepoDir); err != nil {
		t.Fatal(err)
	}
	st := &state.TaskState{TaskID: in.TaskID, Version: in.Version, BaseSHA: baseSHA, CheckpointSHA: in.CheckpointSHA}
	return newTestEngine(cfg, nil, nil), st, in
}

func readHookTestFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func assertHookProcessState(t *testing.T, taskDir, want string) {
	t.Helper()
	st, err := state.Load(taskDir)
	if err != nil || st.ProcessState != want || st.AgentCallsUsed != 0 {
		t.Fatalf("hook process state = %s, agent calls = %d, err = %v; want %s, 0, nil",
			st.ProcessState, st.AgentCallsUsed, err, want)
	}
}

func assertHookCode(t *testing.T, err error, code string) {
	t.Helper()
	if code == "" {
		if err != nil {
			t.Fatalf("unexpected hook error: %v", err)
		}
		return
	}
	var engineErr *EngineError
	if !errors.As(err, &engineErr) || engineErr.Code != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}
