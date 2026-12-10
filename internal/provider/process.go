package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// GroupState represents the verified liveness of an OS process group.
type GroupState string

const (
	GroupExited  GroupState = "EXITED"
	GroupAlive   GroupState = "ALIVE"
	GroupUnknown GroupState = "UNKNOWN"
)

const (
	defaultGracePeriod = 3 * time.Second
	defaultVerifyWait  = 2 * time.Second
	pollInterval       = 30 * time.Millisecond
)

// ErrProcessGroupUnclear indicates that after command exit or termination, the process group
// could not be confirmed exited (remaining ALIVE or UNKNOWN).
var ErrProcessGroupUnclear = errors.New("process group exit could not be confirmed")

// ErrIdleTimeout indicates that a subprocess produced no stdout/stderr output for IdleTimeout.
var ErrIdleTimeout = errors.New("subprocess idle timeout")

// StartError wraps an os/exec Start failure occurring before any OS process group was created.
type StartError struct {
	Err error
}

func (e *StartError) Error() string {
	return fmt.Sprintf("start subprocess: %v", e.Err)
}

func (e *StartError) Unwrap() error {
	return e.Err
}

// OnStartError indicates that the onStart persistence callback failed after the process started.
// GroupCleared records whether the newly created process group was confirmed exited during rollback.
type OnStartError struct {
	Err          error
	GroupCleared bool
	FinalState   GroupState
}

func (e *OnStartError) Error() string {
	return fmt.Sprintf("persist running subprocess state: %v (rollback group_state=%s)", e.Err, e.FinalState)
}

func (e *OnStartError) Unwrap() error {
	return e.Err
}

// ProcessSpec defines an external command executed in its own process group with file-backed I/O.
type ProcessSpec struct {
	Name        string
	Args        []string
	Dir         string
	Env         []string
	StdinBytes  []byte
	StdinPath    string
	StdoutPath   string
	StderrPath   string
	OnStdoutLine func(line []byte)
	OnStderrLine func(line []byte)
	IdleTimeout  time.Duration
	GracePeriod  time.Duration
	VerifyWait   time.Duration
}

// ProcessResult reports subprocess execution timing, exit status, and verified group cleanup state.
type ProcessResult struct {
	PID          int
	PGID         int
	ExitCode     int
	DurationMS   int64
	TimedOut     bool
	IdleTimedOut bool
	Canceled     bool
	GroupCleared bool
	FinalState   GroupState
}

// CurrentBootID returns a boot-scoped identifier on macOS via kern.bootsessionuuid.
// It changes across every OS reboot and is unaffected by NTP wall-clock adjustments.
func CurrentBootID() (string, error) {
	raw, err := syscall.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", fmt.Errorf("read kern.bootsessionuuid: %w", err)
	}
	id := strings.TrimSpace(strings.TrimRight(raw, "\x00"))
	if id == "" {
		return "", errors.New("kern.bootsessionuuid returned empty value")
	}
	return id, nil
}

// ProbeProcessGroup checks whether any process in process group pgid is still alive.
// Only syscall.ESRCH proves the process group has exited; EPERM and other errors return GroupUnknown.
func ProbeProcessGroup(pgid int) (GroupState, error) {
	if pgid <= 0 {
		return GroupUnknown, fmt.Errorf("invalid pgid %d", pgid)
	}
	err := syscall.Kill(-pgid, 0)
	if err == nil {
		return GroupAlive, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return GroupExited, nil
	}
	return GroupUnknown, fmt.Errorf("probe process group %d: %w", pgid, err)
}

// TerminateProcessGroup sends SIGTERM to -pgid, waits up to grace for exit, escalates to SIGKILL
// if still alive, and verifies exit within verifyWait.
func TerminateProcessGroup(pgid int, grace, verifyWait time.Duration) (GroupState, error) {
	if pgid <= 0 {
		return GroupUnknown, fmt.Errorf("invalid pgid %d", pgid)
	}
	if grace <= 0 {
		grace = defaultGracePeriod
	}
	if verifyWait <= 0 {
		verifyWait = defaultVerifyWait
	}

	st, err := ProbeProcessGroup(pgid)
	if st == GroupExited {
		return GroupExited, nil
	}
	if st == GroupUnknown {
		return GroupUnknown, err
	}

	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return GroupExited, nil
		}
		return GroupUnknown, fmt.Errorf("send SIGTERM to pgid %d: %w", pgid, err)
	}

	st, err = waitForGroupExit(pgid, grace)
	if st == GroupExited {
		return GroupExited, nil
	}
	if st == GroupUnknown {
		return GroupUnknown, err
	}

	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return GroupExited, nil
		}
		return GroupUnknown, fmt.Errorf("send SIGKILL to pgid %d: %w", pgid, err)
	}

	return waitForGroupExit(pgid, verifyWait)
}

func waitForGroupExit(pgid int, timeout time.Duration) (GroupState, error) {
	deadline := time.Now().Add(timeout)
	for {
		st, err := ProbeProcessGroup(pgid)
		if st == GroupExited {
			return GroupExited, nil
		}
		if st == GroupUnknown {
			return GroupUnknown, err
		}
		if time.Now().After(deadline) {
			return GroupAlive, fmt.Errorf("process group %d still alive after %s", pgid, timeout)
		}
		time.Sleep(pollInterval)
	}
}

// RunProcessGroup runs spec in an isolated process group (Setpgid: true) with file-backed stdout/stderr
// so surviving grandchild processes can never hold pipes open and hang cmd.Wait().
//
// Lifecycle invariants:
//   - If cmd.Start fails, returns *StartError (no process group created).
//   - Immediately after cmd.Start, calls onStart(pid, pgid). If onStart fails, immediately terminates
//     the new process group, reaps the direct child, verifies group exit, and returns *OnStartError.
//   - On normal exit, timeout, or cancellation, probes the process group and terminates any lingering
//     descendants (e.g. parent exited while background child survived) before returning.
func RunProcessGroup(ctx context.Context, spec ProcessSpec, onStart func(pid, pgid int) error) (ProcessResult, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return ProcessResult{}, &StartError{Err: errors.New("command name is empty")}
	}
	if strings.TrimSpace(spec.StdoutPath) == "" || strings.TrimSpace(spec.StderrPath) == "" {
		return ProcessResult{}, &StartError{Err: errors.New("stdout and stderr paths are required")}
	}
	grace := spec.GracePeriod
	if grace <= 0 {
		grace = defaultGracePeriod
	}
	verifyWait := spec.VerifyWait
	if verifyWait <= 0 {
		verifyWait = defaultVerifyWait
	}

	if err := os.MkdirAll(filepath.Dir(spec.StdoutPath), 0o755); err != nil {
		return ProcessResult{}, &StartError{Err: fmt.Errorf("create stdout dir: %w", err)}
	}
	if err := os.MkdirAll(filepath.Dir(spec.StderrPath), 0o755); err != nil {
		return ProcessResult{}, &StartError{Err: fmt.Errorf("create stderr dir: %w", err)}
	}

	stdoutFile, err := os.OpenFile(spec.StdoutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return ProcessResult{}, &StartError{Err: fmt.Errorf("open stdout file: %w", err)}
	}
	defer stdoutFile.Close()

	stderrFile, err := os.OpenFile(spec.StderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return ProcessResult{}, &StartError{Err: fmt.Errorf("open stderr file: %w", err)}
	}
	defer stderrFile.Close()

	var stdinFile *os.File
	if len(spec.StdinBytes) > 0 {
		stdinPath := spec.StdinPath
		if stdinPath == "" {
			stdinPath = filepath.Join(filepath.Dir(spec.StdoutPath), "stdin.txt")
		}
		if err := os.MkdirAll(filepath.Dir(stdinPath), 0o755); err != nil {
			return ProcessResult{}, &StartError{Err: fmt.Errorf("create stdin dir: %w", err)}
		}
		if err := os.WriteFile(stdinPath, spec.StdinBytes, 0o644); err != nil {
			return ProcessResult{}, &StartError{Err: fmt.Errorf("write stdin file: %w", err)}
		}
		stdinFile, err = os.Open(stdinPath)
		if err != nil {
			return ProcessResult{}, &StartError{Err: fmt.Errorf("open stdin file: %w", err)}
		}
		defer stdinFile.Close()
	}

	cmd := exec.Command(spec.Name, spec.Args...)
	if spec.Dir != "" {
		cmd.Dir = spec.Dir
	}
	cmd.Env = WithGitPushDisabledEnv(spec.Env)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	if stdinFile != nil {
		cmd.Stdin = stdinFile
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		return ProcessResult{}, &StartError{Err: err}
	}

	stdoutTailer := startFileLineTailer(spec.StdoutPath, spec.OnStdoutLine)
	stderrTailer := startFileLineTailer(spec.StderrPath, spec.OnStderrLine)
	stopTailers := func() {
		if stdoutTailer != nil {
			stdoutTailer.Stop()
			stdoutTailer = nil
		}
		if stderrTailer != nil {
			stderrTailer.Stop()
			stderrTailer = nil
		}
	}
	defer stopTailers()

	pid := cmd.Process.Pid
	pgid := pid
	res := ProcessResult{
		PID:  pid,
		PGID: pgid,
	}

	// Reap direct child asynchronously so cancellation or onStart rollback can always collect it.
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	// Persist RUNNING PID/PGID immediately after Start. If persistence fails, roll back by killing
	// the entire newly spawned process group and confirming exit.
	if onStart != nil {
		if err := onStart(pid, pgid); err != nil {
			finalState, _ := TerminateProcessGroup(pgid, grace, verifyWait)
			select {
			case <-waitCh:
			case <-time.After(grace + verifyWait):
			}
			// Re-probe after direct child reaping so zombie entry cannot keep group alive.
			if st, _ := ProbeProcessGroup(pgid); st == GroupExited {
				finalState = GroupExited
			} else if finalState != GroupExited {
				finalState = st
			}
			res.DurationMS = time.Since(startedAt).Milliseconds()
			res.FinalState = finalState
			res.GroupCleared = finalState == GroupExited
			return res, &OnStartError{
				Err:          err,
				GroupCleared: res.GroupCleared,
				FinalState:   finalState,
			}
		}
	}

	var idleTicker *time.Ticker
	var idleCh <-chan time.Time
	lastActivity := time.Now()
	lastBytes := fileByteSize(stdoutFile) + fileByteSize(stderrFile)
	if spec.IdleTimeout > 0 {
		interval := spec.IdleTimeout / 4
		if interval > 250*time.Millisecond {
			interval = 250 * time.Millisecond
		}
		if interval < 20*time.Millisecond {
			interval = 20 * time.Millisecond
		}
		idleTicker = time.NewTicker(interval)
		defer idleTicker.Stop()
		idleCh = idleTicker.C
	}

	var waitErr error
	var idleErr error
waitLoop:
	for {
		select {
		case waitErr = <-waitCh:
			break waitLoop
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				res.TimedOut = true
			} else {
				res.Canceled = true
			}
			_, _ = TerminateProcessGroup(pgid, grace, verifyWait)
			select {
			case waitErr = <-waitCh:
			case <-time.After(grace + verifyWait):
				waitErr = ctx.Err()
			}
			break waitLoop
		case now := <-idleCh:
			curBytes := fileByteSize(stdoutFile) + fileByteSize(stderrFile)
			if curBytes != lastBytes {
				lastBytes = curBytes
				lastActivity = now
				continue
			}
			if now.Sub(lastActivity) >= spec.IdleTimeout {
				res.TimedOut = true
				res.IdleTimedOut = true
				idleErr = fmt.Errorf("%w: no output for %s", ErrIdleTimeout, spec.IdleTimeout)
				_, _ = TerminateProcessGroup(pgid, grace, verifyWait)
				select {
				case waitErr = <-waitCh:
				case <-time.After(grace + verifyWait):
					waitErr = idleErr
				}
				break waitLoop
			}
		}
	}

	res.DurationMS = time.Since(startedAt).Milliseconds()
	res.ExitCode = exitCodeFromErr(waitErr)

	// Drain any remaining streamed output lines now that the direct child has exited.
	stopTailers()

	// Always verify the entire process group exited — catches background grandchildren that outlived
	// the direct child even when the direct child returned exit code 0.
	groupState, probeErr := ProbeProcessGroup(pgid)
	if groupState == GroupAlive {
		groupState, probeErr = TerminateProcessGroup(pgid, grace, verifyWait)
	}
	res.FinalState = groupState
	res.GroupCleared = groupState == GroupExited

	if !res.GroupCleared {
		return res, fmt.Errorf("%w (pgid=%d state=%s): %v", ErrProcessGroupUnclear, pgid, groupState, probeErr)
	}
	if idleErr != nil {
		return res, idleErr
	}
	if res.TimedOut || res.Canceled {
		return res, ctx.Err()
	}
	if waitErr != nil {
		return res, waitErr
	}
	return res, nil
}

func fileByteSize(f *os.File) int64 {
	if f == nil {
		return 0
	}
	info, err := f.Stat()
	if err != nil {
		return 0
	}
	return info.Size()
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

var gitPushDisabledEntries = [][2]string{
	// Git validates push.gpgSign only inside `git push` (before CLI flags or remote resolution),
	// so an invalid value blocks every push regardless of remote name, pre-existing pushurl,
	// SSH alias, or local path without affecting status/diff/commit/fetch/clone.
	{"push.gpgSign", "fuga-push-disabled"},
}

// WithGitPushDisabledEnv returns an environment slice (defaulting to os.Environ() when baseEnv is empty)
// with GIT_CONFIG_COUNT/KEY/VALUE entries appended so any git push fails fast without affecting
// git status, diff, commit, fetch, or other non-push operations.
func WithGitPushDisabledEnv(baseEnv []string) []string {
	src := baseEnv
	if len(src) == 0 {
		src = os.Environ()
	}
	existingCount := 0
	out := make([]string, 0, len(src)+1+len(gitPushDisabledEntries)*2)
	for _, kv := range src {
		if strings.HasPrefix(kv, "GIT_CONFIG_COUNT=") {
			if n, err := strconv.Atoi(strings.TrimPrefix(kv, "GIT_CONFIG_COUNT=")); err == nil && n > 0 {
				existingCount = n
			}
			continue
		}
		out = append(out, kv)
	}
	idx := existingCount
	for _, pair := range gitPushDisabledEntries {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", idx, pair[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", idx, pair[1]),
		)
		idx++
	}
	out = append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", idx))
	return out
}
