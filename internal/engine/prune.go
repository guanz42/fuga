package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"fuga/internal/gitops"
	"fuga/internal/state"
)

type PruneOptions struct {
	Before   time.Time
	Statuses []string
	DryRun   bool
}

// PruneTask rechecks eligibility under the task's write lock before sizing and removing it.
// An empty path means the task was skipped.
func (e *Engine) PruneTask(taskID string, opts PruneOptions) (path string, bytes int64, err error) {
	taskDir, err := e.resolveTaskDir(taskID)
	if err != nil {
		return "", 0, err
	}
	var lock *TaskLock
	if opts.DryRun {
		lock, err = acquireTaskLock(taskDir, nil)
	} else {
		lock, err = AcquireTaskLock(taskDir, "prune", "", e.opts.Now())
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, os.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	defer lock.Release()

	file, err := os.Lstat(state.StatePath(taskDir))
	if errors.Is(err, os.ErrNotExist) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if !file.Mode().IsRegular() {
		return "", 0, fmt.Errorf("task %q does not have a regular state.json", taskID)
	}
	st, err := loadTaskState(taskDir)
	if err != nil {
		return "", 0, err
	}
	terminal := st.TaskStatus == state.TaskCompleted || st.TaskStatus == state.TaskFailed
	if !terminal || st.ProcessState != state.ProcessIdle || !slices.Contains(opts.Statuses, st.TaskStatus) {
		return "", 0, nil
	}
	updated, err := time.Parse(time.RFC3339, st.UpdatedAt)
	if err != nil || !updated.Before(opts.Before) {
		return "", 0, nil
	}

	bytes, err = taskFileBytes(taskDir)
	if err != nil {
		return "", 0, fmt.Errorf("measure task directory %s: %w", taskDir, err)
	}
	if !opts.DryRun {
		verifyDir := filepath.Join(taskDir, "verify-tmp")
		_, verifyErr := os.Lstat(verifyDir)
		hasVerifyTmp := verifyErr == nil
		if err := removeLockedTask(taskDir); err != nil {
			return "", 0, err
		}
		if err := gitops.RemoveWorktree(st.OrigRepo, filepath.Join(taskDir, "repo")); err != nil {
			return "", 0, fmt.Errorf("remove worktree for task %s: %w", taskID, err)
		}
		if hasVerifyTmp {
			if err := gitops.RemoveWorktree(st.OrigRepo, verifyDir); err != nil {
				return "", 0, fmt.Errorf("remove verify-tmp worktree for task %s: %w", taskID, err)
			}
		}
	}
	return taskDir, bytes, nil
}

func taskFileBytes(path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

func removeLockedTask(taskDir string) error {
	// Move the directory with its lock before unlinking anything, so writers cannot
	// reopen a different lock inode inside a partially deleted task.
	staging, err := os.MkdirTemp(filepath.Dir(taskDir), ".prune-*")
	if err != nil {
		return err
	}
	if err := os.Rename(taskDir, filepath.Join(staging, filepath.Base(taskDir))); err != nil {
		return errors.Join(err, os.Remove(staging))
	}
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("remove staged task at %s: %w", staging, err)
	}
	return nil
}
