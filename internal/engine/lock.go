package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// LockMetadata stores lightweight diagnostic metadata inside <task-dir>/task.lock.
// Per Q-001 and TECH_DESIGN §3.2, this metadata is purely informational for conflict messages
// and is NEVER used to decide lock validity (the OS kernel flock is the sole authority).
type LockMetadata struct {
	PID       int    `json:"pid"`
	Command   string `json:"command"`
	StartedAt string `json:"started_at"`
	BootID    string `json:"boot_id,omitempty"`
}

// TaskLock holds an advisory exclusive non-blocking flock on <task-dir>/task.lock.
// Release unlocks and closes the file descriptor without ever unlinking task.lock.
type TaskLock struct {
	file *os.File
	path string
}

// LockPath returns the canonical path to the persistent task write lock file.
func LockPath(taskDir string) string {
	return filepath.Join(taskDir, "task.lock")
}

// AcquireTaskLock acquires a non-blocking exclusive flock on <task-dir>/task.lock.
// On lock contention (EWOULDBLOCK/EAGAIN) or any flock system error, it fails closed with
// CodeTaskLocked (exit code 2) without touching state.json or events.jsonl.
func AcquireTaskLock(taskDir, command, bootID string, now time.Time) (*TaskLock, error) {
	return acquireTaskLock(taskDir, &LockMetadata{
		PID:       os.Getpid(),
		Command:   command,
		StartedAt: now.Format(time.RFC3339),
		BootID:    bootID,
	})
}

// AcquireRepoDeliverLock acquires a non-blocking exclusive flock inside origRepo's git directory
// to prevent concurrent local merge-commits against the same original repository.
func AcquireRepoDeliverLock(origRepo, command, bootID string, now time.Time) (*TaskLock, error) {
	gitDir := filepath.Join(origRepo, ".git")
	info, err := os.Stat(gitDir)
	if err != nil || !info.IsDir() {
		// Fall back to locking inside origRepo if .git is a gitdir file (e.g. submodule/worktree).
		gitDir = origRepo
	}
	lockPath := filepath.Join(gitDir, "fuga-deliver.lock")
	return acquireFileLock(lockPath, &LockMetadata{
		PID:       os.Getpid(),
		Command:   command,
		StartedAt: now.Format(time.RFC3339),
		BootID:    bootID,
	})
}

// A nil metadata pointer checks a lock for prune --dry-run without creating or changing it.
func acquireTaskLock(taskDir string, meta *LockMetadata) (*TaskLock, error) {
	if taskDir == "" {
		return nil, newUsageErr(CodeInvalidInput, "task directory is empty", nil)
	}
	if info, err := os.Lstat(taskDir); err != nil {
		return nil, newUsageErr(CodeInvalidInput, fmt.Sprintf("task directory %q not accessible", taskDir), err)
	} else if !info.IsDir() {
		return nil, newUsageErr(CodeInvalidInput, fmt.Sprintf("task path %q is not a directory", taskDir), nil)
	}
	return acquireFileLock(LockPath(taskDir), meta)
}

func acquireFileLock(lockPath string, meta *LockMetadata) (*TaskLock, error) {
	flags := os.O_CREATE | os.O_RDWR
	if meta == nil {
		flags = os.O_RDONLY
	}
	// Go opens files with O_CLOEXEC by default so subprocesses never inherit the lock fd.
	f, err := os.OpenFile(lockPath, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o644)
	if meta == nil && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, newSafetyErr(CodeTaskLocked, fmt.Sprintf("open task lock %s failed", lockPath), err)
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, newSafetyErr(CodeTaskLocked, fmt.Sprintf("invalid task lock file %s", lockPath), err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			holder := readLockDiagnostics(lockPath)
			return nil, newSafetyErr(CodeTaskLocked, fmt.Sprintf("task is locked by another process (%s)", holder), err)
		}
		return nil, newSafetyErr(CodeTaskLocked, fmt.Sprintf("acquire flock on %s failed", lockPath), err)
	}

	if meta == nil {
		return &TaskLock{file: f, path: lockPath}, nil
	}
	if data, merr := json.Marshal(meta); merr == nil {
		data = append(data, '\n')
		_ = f.Truncate(0)
		_, _ = f.Seek(0, 0)
		_, _ = f.Write(data)
		_ = f.Sync()
	}

	return &TaskLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes the lock file descriptor. It intentionally NEVER unlinks task.lock
// to prevent inode-splitting races across concurrent processes.
func (l *TaskLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

func readLockDiagnostics(lockPath string) string {
	data, err := os.ReadFile(lockPath)
	if err != nil || len(data) == 0 {
		return "holder metadata unavailable"
	}
	var meta LockMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return "holder metadata unreadable"
	}
	return fmt.Sprintf("pid=%d command=%q started_at=%s boot_id=%s", meta.PID, meta.Command, meta.StartedAt, meta.BootID)
}
