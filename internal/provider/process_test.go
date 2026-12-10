package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCurrentBootIDAndProbeInvalidPGID(t *testing.T) {
	id1, err := CurrentBootID()
	if err != nil {
		t.Fatalf("CurrentBootID failed: %v", err)
	}
	id2, err := CurrentBootID()
	if err != nil {
		t.Fatalf("second CurrentBootID failed: %v", err)
	}
	if id1 == "" || id1 != id2 {
		t.Fatalf("CurrentBootID unstable or empty: %q vs %q", id1, id2)
	}

	st, err := ProbeProcessGroup(0)
	if st != GroupUnknown || err == nil {
		t.Fatalf("ProbeProcessGroup(0) = (%s, %v), want (UNKNOWN, error)", st, err)
	}
	st, err = ProbeProcessGroup(-10)
	if st != GroupUnknown || err == nil {
		t.Fatalf("ProbeProcessGroup(-10) = (%s, %v), want (UNKNOWN, error)", st, err)
	}
}

func TestRunProcessGroupCleansSurvivingGrandchild(t *testing.T) {
	tmp := t.TempDir()
	childPIDFile := filepath.Join(tmp, "grandchild.pid")

	// Parent shell spawns a background sleep grandchild (still holding stdout/stderr open) and exits 0 immediately.
	// File-backed stdout/stderr ensures cmd.Wait does not hang, and RunProcessGroup terminates the surviving grandchild.
	res, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:        "/bin/sh",
		Args:        []string{"-c", "sleep 30 & echo $! > '" + childPIDFile + "'; exit 0"},
		StdoutPath:  filepath.Join(tmp, "stdout.log"),
		StderrPath:  filepath.Join(tmp, "stderr.log"),
		GracePeriod: 300 * time.Millisecond,
		VerifyWait:  1 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("RunProcessGroup failed: %v", err)
	}
	if !res.GroupCleared || res.FinalState != GroupExited {
		t.Fatalf("expected GroupCleared=true and EXITED, got %+v", res)
	}

	// Confirm the spawned grandchild process is actually gone.
	pidBytes, err := os.ReadFile(childPIDFile)
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse grandchild pid %q: %v", string(pidBytes), err)
	}
	if killErr := syscall.Kill(childPID, 0); !errors.Is(killErr, syscall.ESRCH) {
		t.Fatalf("grandchild pid %d still alive after RunProcessGroup (kill err=%v)", childPID, killErr)
	}
}

func TestRunProcessGroupOnStartFailureTerminatesGroup(t *testing.T) {
	tmp := t.TempDir()
	persistErr := errors.New("simulated disk full during RUNNING persistence")

	var capturedPGID int
	res, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:        "/bin/sh",
		Args:        []string{"-c", "sleep 30"},
		StdoutPath:  filepath.Join(tmp, "stdout.log"),
		StderrPath:  filepath.Join(tmp, "stderr.log"),
		GracePeriod: 300 * time.Millisecond,
		VerifyWait:  1 * time.Second,
	}, func(pid, pgid int) error {
		capturedPGID = pgid
		return persistErr
	})

	var onStartErr *OnStartError
	if !errors.As(err, &onStartErr) {
		t.Fatalf("expected *OnStartError, got %T: %v", err, err)
	}
	if !errors.Is(onStartErr, persistErr) {
		t.Fatalf("expected wrapped persistErr, got %v", onStartErr)
	}
	if !onStartErr.GroupCleared || !res.GroupCleared {
		t.Fatalf("expected group cleaned on onStart rollback, got res=%+v err=%+v", res, onStartErr)
	}
	if st, _ := ProbeProcessGroup(capturedPGID); st != GroupExited {
		t.Fatalf("pgid %d still not EXITED after onStart rollback: %s", capturedPGID, st)
	}
}

func TestRunProcessGroupTimeoutEscalatesToSIGKILL(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Process traps SIGTERM so TerminateProcessGroup must escalate to SIGKILL.
	logPath := filepath.Join(tmp, "stdout.log")
	res, err := RunProcessGroup(ctx, ProcessSpec{
		Name:        "/bin/sh",
		Args:        []string{"-c", "trap '' TERM; echo before-timeout; while true; do sleep 1; done"},
		StdoutPath:  logPath,
		StderrPath:  filepath.Join(tmp, "stderr.log"),
		GracePeriod: 150 * time.Millisecond,
		VerifyWait:  1 * time.Second,
	}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if !res.TimedOut || !res.GroupCleared || res.FinalState != GroupExited {
		t.Fatalf("expected TimedOut=true and GroupCleared=true, got %+v", res)
	}
	if st, _ := ProbeProcessGroup(res.PGID); st != GroupExited {
		t.Fatalf("pgid %d still alive after SIGKILL escalation: %s", res.PGID, st)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(raw), "before-timeout") {
		t.Fatalf("timeout lost subprocess output: %q, %v", raw, err)
	}
}

func TestRunProcessGroupStartError(t *testing.T) {
	tmp := t.TempDir()
	_, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:       filepath.Join(tmp, "does-not-exist-bin"),
		StdoutPath: filepath.Join(tmp, "stdout.log"),
		StderrPath: filepath.Join(tmp, "stderr.log"),
	}, nil)
	var startErr *StartError
	if !errors.As(err, &startErr) {
		t.Fatalf("expected *StartError, got %T: %v", err, err)
	}
}

func TestRunProcessGroupIdleTimeoutAllowsActiveOutputAndKillsSilentHang(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// 1. Actively outputting process runs longer than IdleTimeout (total ~450ms > 250ms idle) and must succeed.
	activeRes, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:        "/bin/sh",
		Args:        []string{"-c", "for i in 1 2 3 4 5; do echo tick-$i; sleep 0.08; done"},
		StdoutPath:  filepath.Join(tmp, "active-stdout.log"),
		StderrPath:  filepath.Join(tmp, "active-stderr.log"),
		IdleTimeout: 250 * time.Millisecond,
		GracePeriod: 150 * time.Millisecond,
		VerifyWait:  1 * time.Second,
	}, nil)
	if err != nil {
		t.Fatalf("actively outputting process must not hit idle timeout: %v", err)
	}
	if activeRes.IdleTimedOut || activeRes.TimedOut || !activeRes.GroupCleared {
		t.Fatalf("unexpected active result: %+v", activeRes)
	}

	// 2. Process prints once then goes silent must be terminated by ErrIdleTimeout with group cleared.
	silentRes, err := RunProcessGroup(context.Background(), ProcessSpec{
		Name:        "/bin/sh",
		Args:        []string{"-c", "echo started; sleep 10"},
		StdoutPath:  filepath.Join(tmp, "silent-stdout.log"),
		StderrPath:  filepath.Join(tmp, "silent-stderr.log"),
		IdleTimeout: 250 * time.Millisecond,
		GracePeriod: 150 * time.Millisecond,
		VerifyWait:  1 * time.Second,
	}, nil)
	if !errors.Is(err, ErrIdleTimeout) {
		t.Fatalf("expected ErrIdleTimeout, got %v", err)
	}
	if !silentRes.IdleTimedOut || !silentRes.TimedOut || !silentRes.GroupCleared || silentRes.FinalState != GroupExited {
		t.Fatalf("expected IdleTimedOut=true and GroupCleared=true, got %+v", silentRes)
	}
	if st, _ := ProbeProcessGroup(silentRes.PGID); st != GroupExited {
		t.Fatalf("pgid %d still alive after idle timeout: %s", silentRes.PGID, st)
	}
}
