package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestRunCLIHelpAndVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"--help"}, &out, &errBuf); code != 0 {
		t.Fatalf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "fuga <command>") {
		t.Errorf("unexpected --help output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit code = %d, want 0", code)
	}
	if !strings.Contains(out.String(), version) {
		t.Errorf("unexpected version output: %q", out.String())
	}
}

func TestRunCLIUsageErrors(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI(nil, &out, &errBuf); code != 2 {
		t.Fatalf("empty args exit code = %d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("unknown command exit code = %d, want 2", code)
	}
	if !strings.Contains(errBuf.String(), `未知命令 "bogus"`) {
		t.Errorf("unexpected stderr: %q", errBuf.String())
	}
	// Flag parse errors must write usage to stderr and leave stdout empty (F-002).
	for _, badArgs := range [][]string{{"list", "--bogus"}, {"serve", "--bogus"}} {
		out.Reset()
		errBuf.Reset()
		if code := runCLI(badArgs, &out, &errBuf); code != 2 {
			t.Fatalf("%v exit code = %d, want 2", badArgs, code)
		}
		if out.Len() != 0 || errBuf.Len() == 0 {
			t.Errorf("%v polluted stdout=%q stderr=%q", badArgs, out.String(), errBuf.String())
		}
	}
	// EngineError.Message must be preserved when Cause is nil (F-001).
	errBuf.Reset()
	cliError(&errBuf, "ignore", &engine.EngineError{Code: engine.CodeInvalidInput, Message: "finding F-999 missing"}, 2)
	if !strings.Contains(errBuf.String(), "finding F-999 missing") {
		t.Errorf("cliError dropped EngineError.Message: %q", errBuf.String())
	}
}

func TestCommandsAgainstBuiltCLI(t *testing.T) {
	root := t.TempDir()
	tool := filepath.Join(root, "fuga")
	if out, err := exec.Command("go", "build", "-o", tool, ".").CombinedOutput(); err != nil {
		t.Fatalf("build fuga: %v\n%s", err, out)
	}

	origRepo := filepath.Join(root, "source")
	customRuns := filepath.Join(root, "runs")
	for _, dir := range []string{origRepo, filepath.Join(root, "home"), filepath.Join(root, "tmp")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = origRepo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(origRepo, "file.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "file.txt")
	git("-c", "user.name=Fuga", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
	cfg := fmt.Sprintf(`{"runs_root":%q}`, customRuns)
	if err := os.WriteFile(filepath.Join(origRepo, ".fuga.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}

	fuga := func(wantCode int, args ...string) string {
		t.Helper()
		cmd := exec.Command(tool, args...)
		cmd.Dir = origRepo
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil {
			t.Fatalf("start fuga %v: %v", args, err)
		}
		gotCode := cmd.ProcessState.ExitCode()
		if gotCode != wantCode || (err != nil && wantCode == 0) {
			t.Fatalf("fuga %v exit=%d want=%d: %v\n%s", args, gotCode, wantCode, err, out)
		}
		return string(out)
	}
	originalHEAD := git("rev-parse", "HEAD")
	originalIndex := git("ls-files", "--stage")
	originalStatus := git("status", "--porcelain")

	goalFile, decisionFile := filepath.Join(root, "goal.md"), filepath.Join(root, "decision.md")
	const goal = "CLI regression\n\nPreserve this goal paragraph."
	const decision = "# Decisions\nKeep the original repository intact.\n"
	if err := os.WriteFile(goalFile, []byte(goal), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decisionFile, []byte(decision), 0o644); err != nil {
		t.Fatal(err)
	}
	initArgs := []string{"init", origRepo, "--base", originalHEAD, "--template", "bug", "--goal-file", goalFile}
	fuga(2, append(slices.Clone(initArgs), "--goal", "conflicting goal")...)
	initOut := fuga(0, append(initArgs, "--decision-file", decisionFile, "--env", "FUGA_TARGET_FILES=file.txt",
		"--env", "QUERY=left=right", "--accept", "archive task", "--test-cmd", "go test -v ./...")...)
	taskID := strings.TrimPrefix(strings.SplitN(initOut, "\n", 2)[0], "task_id = ")
	dir := filepath.Join(customRuns, taskID)
	if !strings.Contains(initOut, dir) {
		t.Fatalf("init did not announce the configured task directory: %s", initOut)
	}
	task, err := state.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile(filepath.Join(dir, "task.md"))
	if err != nil || !strings.Contains(string(spec), "## Goal\n"+goal+"\n") {
		t.Fatalf("goal file did not populate task.md: %s, %v", spec, err)
	}
	copied, err := os.ReadFile(filepath.Join(dir, "decision.md"))
	if err != nil || string(copied) != decision || task.Hashes.DecisionMD != state.SHA256String(decision) {
		t.Fatalf("initial decision mismatch: %q, hash=%q, %v", copied, task.Hashes.DecisionMD, err)
	}
	if task.HookEnv["FUGA_TARGET_FILES"] != "file.txt" || task.HookEnv["QUERY"] != "left=right" {
		t.Fatalf("unexpected persisted hook environment: %v", task.HookEnv)
	}
	fuga(2, "resume", taskID, "--from", "test")
	fuga(2, "ignore", taskID, "F-001", "--reason", " ")
	fuga(1, "export", taskID, "--force")

	lock, err := engine.AcquireTaskLock(dir, "test", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	statePath := filepath.Join(dir, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	status := fuga(0, "status", taskID)
	if !strings.Contains(status, "task_status = 等待人工处理（WAITING_USER）") || !strings.Contains(status, "quality_status = 待验证（PENDING）") {
		t.Fatalf("status did not render an initial task: %s", status)
	}
	rawStatus := fuga(0, "status", taskID, "--raw")
	if !strings.Contains(rawStatus, "task_status = WAITING_USER\nquality_status = PENDING\n") {
		t.Fatalf("status --raw did not preserve original fields: %s", rawStatus)
	}
	for _, cmd := range [][]string{
		{"run", taskID}, {"resume", taskID}, {"export", taskID, "--force"},
		{"ignore", taskID, "F-001", "--reason", "tracked"},
	} {
		if out := fuga(2, cmd...); !strings.Contains(out, engine.CodeTaskLocked) {
			t.Fatalf("fuga %v should report lock contention: %s", cmd, out)
		}
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("CLI changed state under someone else's lock: %v", err)
	}
	if git("rev-parse", "HEAD") != originalHEAD || git("ls-files", "--stage") != originalIndex ||
		git("status", "--porcelain") != originalStatus || git("remote", "-v") != "" {
		t.Fatal("CLI changed the original repo or its remotes")
	}
}

func TestListAndPrune(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	runsRoot := filepath.Join(root, ".fuga", "runs")
	origRepo := filepath.Join(root, "source repo")
	now := time.Now()
	old := now.Add(-15 * 24 * time.Hour)
	for _, task := range []struct {
		id      string
		status  string
		process string
		updated time.Time
	}{
		{id: "old-completed", status: state.TaskCompleted, process: state.ProcessIdle, updated: old},
		{id: "old-failed", status: state.TaskFailed, process: state.ProcessIdle, updated: old},
		{id: "recent", status: state.TaskCompleted, process: state.ProcessIdle, updated: now},
		{id: "running", status: state.TaskRunning, process: state.ProcessIdle, updated: old},
		{id: "waiting", status: state.TaskWaitingUser, process: state.ProcessIdle, updated: old},
		{id: "busy", status: state.TaskCompleted, process: state.ProcessLaunching, updated: old},
		{id: "locked", status: state.TaskCompleted, process: state.ProcessIdle, updated: old},
	} {
		err := state.SaveAtomic(filepath.Join(runsRoot, task.id), state.TaskState{
			TaskID: task.id, OrigRepo: origRepo, UpdatedAt: task.updated.Format(time.RFC3339),
			TaskStatus: task.status, ProcessState: task.process, CurrentStage: state.StageTest,
			QualityStatus: state.QualityPassed,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	lockedPath := filepath.Join(runsRoot, "locked")
	lock, err := engine.AcquireTaskLock(lockedPath, "test", "", now)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	run := func(want int, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if got := runCLI(args, &out, &errOut); got != want {
			t.Fatalf("fuga %v returned %d, want %d: %s", args, got, want, errOut.String())
		}
		return out.String()
	}
	list := run(0, "list", "--status", "COMPLETED")
	for _, field := range []string{"任务 ID", "任务状态", "质量状态", "当前阶段", "更新时间", "原仓库",
		"recent", "已完成（COMPLETED）", "已通过（PASSED）", "工程验证（test）", now.Format(time.RFC3339), origRepo} {
		if !strings.Contains(list, field) {
			t.Errorf("list missing %q: %s", field, list)
		}
	}
	raw := run(0, "list", "--raw", "--status", "COMPLETED")
	if got := strings.Fields(strings.SplitN(raw, "\n", 2)[0]); !slices.Equal(got, []string{
		"TASK_ID", "TASK_STATUS", "QUALITY_STATUS", "CURRENT_STAGE", "UPDATED_AT", "ORIG_REPO",
	}) || !strings.Contains(raw, "COMPLETED") || strings.Contains(raw, "（COMPLETED）") {
		t.Fatalf("list --raw did not preserve its columns: %s", raw)
	}
	if strings.Contains(list, "old-failed") || strings.Index(list, "recent") > strings.Index(list, "old-completed") {
		t.Fatalf("list filtering or date ordering failed: %s", list)
	}

	candidate := filepath.Join(runsRoot, "old-completed")
	candidate, err = filepath.EvalSymlinks(candidate)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(state.StatePath(candidate))
	if err != nil {
		t.Fatal(err)
	}
	preview := run(0, "prune", "--status", "COMPLETED", "--older-than", "14d", "--dry-run")
	if !strings.Contains(preview, fmt.Sprintf("将清理 %s（%d 字节）", candidate, info.Size())) ||
		!strings.Contains(preview, "将清理 1 个任务") {
		t.Fatalf("unexpected prune preview: %s", preview)
	}
	if _, err := os.Stat(engine.LockPath(candidate)); !os.IsNotExist(err) {
		t.Fatalf("preview created a lock file: %v", err)
	}
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("preview removed candidate: %v", err)
	}
	run(2, "prune", "--status", "RUNNING")
	run(2, "prune", "--older-than", "0d")

	customRoot := filepath.Join(root, "custom-runs")
	customTask := filepath.Join(customRoot, "custom-old")
	if err := state.SaveAtomic(customTask, state.TaskState{
		TaskID: "custom-old", OrigRepo: origRepo, UpdatedAt: old.Format(time.RFC3339),
		TaskStatus: state.TaskCompleted, ProcessState: state.ProcessIdle,
	}); err != nil {
		t.Fatal(err)
	}
	customList := run(0, "list", "--runs-root", customRoot)
	if !strings.Contains(customList, "custom-old") || strings.Contains(customList, "old-completed") {
		t.Fatalf("list scanned the wrong runs root: %s", customList)
	}
	customPreview := run(0, "prune", "--runs-root", customRoot, "--dry-run")
	if !strings.Contains(customPreview, "custom-old") || !strings.Contains(customPreview, "将清理 1 个任务") {
		t.Fatalf("prune preview scanned the wrong runs root: %s", customPreview)
	}
	run(0, "prune", "--runs-root", customRoot)
	if _, err := os.Stat(customTask); !os.IsNotExist(err) {
		t.Fatalf("prune kept the custom-root candidate: %v", err)
	}
	if _, err := os.Stat(candidate); err != nil {
		t.Fatalf("custom-root prune removed the default-root candidate: %v", err)
	}
	run(2, "list", "--runs-root", "/tmp/fuga-unsafe")
	run(2, "prune", "--runs-root", "/tmp/fuga-unsafe", "--dry-run")

	run(0, "prune")
	for _, id := range []string{"old-completed", "old-failed"} {
		if _, err := os.Stat(filepath.Join(runsRoot, id)); !os.IsNotExist(err) {
			t.Errorf("prune kept eligible task %s: %v", id, err)
		}
	}
	for _, id := range []string{"recent", "running", "waiting", "busy", "locked"} {
		if _, err := os.Stat(filepath.Join(runsRoot, id)); err != nil {
			t.Errorf("prune removed protected task %s: %v", id, err)
		}
	}
}

func TestCLIProgressRendersReasonAndPreservesModelOutput(t *testing.T) {
	var out bytes.Buffer
	var opts engine.Options
	cliProgressOptions(&out)(&opts)
	opts.OnTransition(state.Event{
		Event: "stage_failed", Stage: state.StageDesign,
		ReasonCode: state.ReasonDesignOutputEmpty, Summary: "design output is empty",
	})
	opts.OnTransition(state.Event{Event: "stage_failed", Stage: state.StageReview, Summary: "legacy detail"})
	opts.OnStageEvent(state.StageDesign, "attempt", provider.StreamEvent{Type: provider.EventTurnStarted, Summary: "claude session initialized"})
	opts.OnStageEvent(state.StageDesign, "attempt", provider.StreamEvent{Type: provider.EventTextDelta, Summary: "Original model text <example>"})
	got := out.String()
	for _, want := range []string{"设计稿为空。", "代码评审 · 阶段失败", "legacy detail", "会话已开始", "Original model text <example>"} {
		if !strings.Contains(got, want) {
			t.Errorf("progress missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "design output is empty") || strings.Contains(got, "claude session initialized") {
		t.Fatalf("progress exposed untranslated built-in diagnostic: %s", got)
	}
}
