package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fuga/internal/engine"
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
	if !strings.Contains(errBuf.String(), `unknown command "bogus"`) {
		t.Errorf("unexpected stderr: %q", errBuf.String())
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

	initOut := fuga(0, "init", origRepo, "--base", originalHEAD, "--template", "bug", "--goal", "CLI regression",
		"--accept", "archive task", "--test-cmd", "go test -v ./...")
	taskID := strings.TrimPrefix(strings.SplitN(initOut, "\n", 2)[0], "task_id = ")
	dir := filepath.Join(customRuns, taskID)
	if !strings.Contains(initOut, dir) {
		t.Fatalf("init did not announce the configured task directory: %s", initOut)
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
	if !strings.Contains(status, "task_status = WAITING_USER") || !strings.Contains(status, "quality_status = PENDING") {
		t.Fatalf("status did not render an initial task: %s", status)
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
