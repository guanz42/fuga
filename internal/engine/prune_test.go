package engine

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fuga/internal/state"
)

func TestPruneTaskUnregistersWorktree(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	eng := newTestEngine(cfg, standardDevProvider(nil), standardRevProvider(nil))
	eng.opts.Now = func() time.Time { return now.Add(-30 * 24 * time.Hour) }

	const taskID = "T-PRUNE-WT"
	st, err := eng.Init(InitRequest{
		TaskID:   taskID,
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "prune worktree cleanup test",
		TestCmd:  fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	taskDir := eng.TaskDir(taskID)
	repoDir := filepath.Join(taskDir, "repo")
	// Simulate a crashed VerifyPatch leaving a second registered worktree (verify-tmp) inside taskDir.
	verifyDir := filepath.Join(taskDir, "verify-tmp")
	if out, err := exec.Command("git", "-C", origRepo, "worktree", "add", "--detach", verifyDir, baseSHA).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add verify-tmp: %v\n%s", err, out)
	}

	// Confirm both worktrees are registered in origRepo before prune.
	out, err := exec.Command("git", "-C", origRepo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list before prune: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), taskID) || !strings.Contains(string(out), "verify-tmp") {
		t.Fatalf("expected repo and verify-tmp worktrees for %s before prune, got:\n%s", taskID, out)
	}

	// Mark task completed and eligible for prune.
	st.TaskStatus = state.TaskCompleted
	st.ProcessState = state.ProcessIdle
	st.UpdatedAt = now.Add(-20 * 24 * time.Hour).Format(time.RFC3339)
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}

	prunedPath, bytesFreed, err := eng.PruneTask(taskID, PruneOptions{
		Before:   now.Add(-14 * 24 * time.Hour),
		Statuses: []string{state.TaskCompleted, state.TaskFailed},
	})
	if err != nil {
		t.Fatalf("PruneTask: %v", err)
	}
	if prunedPath != taskDir || bytesFreed == 0 {
		t.Fatalf("PruneTask = (%q, %d), want (%q, >0)", prunedPath, bytesFreed, taskDir)
	}

	// Confirm both the task worktree directory and origRepo's worktree registration are gone.
	outAfter, err := exec.Command("git", "-C", origRepo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list after prune: %v\n%s", err, outAfter)
	}
	if strings.Contains(string(outAfter), repoDir) || strings.Contains(string(outAfter), taskID) {
		t.Fatalf("expected worktree to be unregistered after prune, got:\n%s", outAfter)
	}
}
