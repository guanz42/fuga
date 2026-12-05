package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"fuga/internal/provider"
	"fuga/internal/state"
)

func TestResumeProcessGuardBlocksAliveGrandchildAndAllowsAfterExit(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})

	eng := newTestEngine(cfg, dev, rev, func(o *Options) {
		// Use real ProbeProcessGroup for authentic OS process group liveness testing.
		o.ProbeGroup = provider.ProbeProcessGroup
	})
	if _, err := eng.Init(InitRequest{
		TaskID:   "T-PG-ALIVE",
		OrigRepo: origRepo,
		BaseSHA:  baseSHA,
		Template: "bug",
		Goal:     "process guard test",
		TestCmd:  "go test ./...",
	}); err != nil {
		t.Fatal(err)
	}

	// Spawn a real process group where the direct parent exits immediately, leaving a surviving background grandchild.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start bg group: %v", err)
	}
	pgid := cmd.Process.Pid
	_ = cmd.Wait() // Direct parent exited, grandchild sleep 30 is still alive in -pgid!
	t.Cleanup(func() {
		_, _ = provider.TerminateProcessGroup(pgid, 200*time.Millisecond, 500*time.Millisecond)
	})

	// Verify grandchild really keeps the process group alive.
	if gs, _ := provider.ProbeProcessGroup(pgid); gs != provider.GroupAlive {
		t.Fatalf("expected spawned grandchild group %d to be ALIVE, got %s", pgid, gs)
	}

	// Persist RUNNING state pointing to that live PGID.
	taskDir := eng.TaskDir("T-PG-ALIVE")
	st, _ := state.Load(taskDir)
	st.ProcessState = state.ProcessRunning
	st.ActivePID = pgid
	st.ActivePGID = pgid
	st.ActiveAttemptID = "att-orphan"
	st.ActiveBootID = "boot-fixed-1"
	st.ActiveStage = state.StageDev
	if err := state.SaveAtomic(taskDir, st); err != nil {
		t.Fatal(err)
	}

	// Resume MUST block with exit code 2 and MUST NOT kill the live group!
	resSt, err := eng.Resume(context.Background(), "T-PG-ALIVE", "")
	var ee *EngineError
	if !errors.As(err, &ee) || ee.Code != CodeProcessGuard || ExitCode(resSt, err) != 2 {
		t.Fatalf("expected PROCESS_GUARD_BLOCKED exit 2, got err=%v exit=%d", err, ExitCode(resSt, err))
	}
	if gs, _ := provider.ProbeProcessGroup(pgid); gs != provider.GroupAlive {
		t.Fatalf("Resume must NOT terminate unverified live pgid %d (got state=%s)", pgid, gs)
	}

	// Now terminate the group externally and retry Resume -> must verify ESRCH and complete cleanly!
	if gs, terr := provider.TerminateProcessGroup(pgid, 200*time.Millisecond, 1*time.Second); terr != nil || gs != provider.GroupExited {
		t.Fatalf("cleanup pgid %d failed: state=%s err=%v", pgid, gs, terr)
	}

	finalSt, err := eng.Resume(context.Background(), "T-PG-ALIVE", "")
	if err != nil {
		t.Fatalf("Resume after process group exit failed: %v", err)
	}
	if finalSt.TaskStatus != state.TaskCompleted || finalSt.QualityStatus != state.QualityPassed {
		t.Fatalf("expected COMPLETED/PASSED after safe resume, got %s/%s", finalSt.TaskStatus, finalSt.QualityStatus)
	}
}

func TestResumeLaunchingUnknownAndRebootClearance(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})

	currentBoot := "boot-A"
	eng := newTestEngine(cfg, dev, rev, func(o *Options) {
		o.BootID = func() (string, error) { return currentBoot, nil }
	})
	if _, err := eng.Init(InitRequest{TaskID: "T-LAUNCH", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "launching guard", TestCmd: "go test ./..."}); err != nil {
		t.Fatal(err)
	}
	taskDir := eng.TaskDir("T-LAUNCH")

	// 1. LAUNCHING on same boot (even with PGID=0) MUST be rejected with exit 2.
	st, _ := state.Load(taskDir)
	st.ProcessState = state.ProcessLaunching
	st.ActivePGID = 0
	st.ActiveAttemptID = "att-precrash"
	st.ActiveBootID = "boot-A"
	_ = state.SaveAtomic(taskDir, st)

	if gotSt, err := eng.Resume(context.Background(), "T-LAUNCH", ""); ExitCode(gotSt, err) != 2 {
		t.Fatalf("LAUNCHING same boot must be blocked with exit 2, got err=%v exit=%d", err, ExitCode(gotSt, err))
	}

	// 2. Historical UNKNOWN missing ActiveBootID MUST remain blocked even after reboot.
	st.ProcessState = state.ProcessUnknown
	st.ActiveBootID = ""
	_ = state.SaveAtomic(taskDir, st)
	currentBoot = "boot-B"
	if gotSt, err := eng.Resume(context.Background(), "T-LAUNCH", ""); ExitCode(gotSt, err) != 2 {
		t.Fatalf("UNKNOWN without ActiveBootID must stay blocked even across reboot, got err=%v exit=%d", err, ExitCode(gotSt, err))
	}

	// 3. LAUNCHING/UNKNOWN WITH valid ActiveBootID from prior boot IS cleared after confirmed OS reboot.
	st.ProcessState = state.ProcessLaunching
	st.ActiveBootID = "boot-A"
	_ = state.SaveAtomic(taskDir, st)
	currentBoot = "boot-B"

	finalSt, err := eng.Resume(context.Background(), "T-LAUNCH", "")
	if err != nil {
		t.Fatalf("Resume after confirmed reboot failed: %v", err)
	}
	if finalSt.TaskStatus != state.TaskCompleted || finalSt.QualityStatus != state.QualityPassed {
		t.Fatalf("expected COMPLETED/PASSED after reboot clearance, got %s/%s", finalSt.TaskStatus, finalSt.QualityStatus)
	}

	events, _ := state.LoadEvents(taskDir)
	foundRebootEvent := false
	for _, ev := range events {
		if ev.Event == "process_cleared_after_reboot" {
			foundRebootEvent = true
			break
		}
	}
	if !foundRebootEvent {
		t.Fatalf("expected process_cleared_after_reboot audit event in events.jsonl")
	}
}

func TestResumeMultiChangeEarliestStageAndManualCodeCheckpoint(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)

	// Scenario A: Design review interrupted, user edits code -> Resume must NOT skip design-review!
	failDesignReviewOnce := true
	devA := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		if call == 1 {
			return "# Design v1\n## 接口契约\nvalid spec\n", nil
		}
		_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
		return "handoff", nil
	})
	revA := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		if strings.Contains(req.Prompt, "Independent Design Review") {
			if failDesignReviewOnce {
				failDesignReviewOnce = false
				return "", errors.New("simulated transient network failure during design review")
			}
			return makeDesignReviewJSON("deepseek-v4.1-flash", extractDesignHashFromPrompt(t, req.Prompt), "v1/design.md", false), nil
		}
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})

	engA := newTestEngine(cfg, devA, revA)
	if _, err := engA.Init(InitRequest{
		TaskID:            "T-MULTICHG-A",
		OrigRepo:          origRepo,
		BaseSHA:           baseSHA,
		Template:          "feature",
		EnableDesignStage: true,
		Goal:              "multi change test A",
		TestCmd:           "go test ./...",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := engA.Run(context.Background(), "T-MULTICHG-A"); err == nil {
		t.Fatalf("expected initial run to fail during design-review")
	}

	// User manually edits code in repo/ while design-review is still unfinished!
	repoA := filepath.Join(engA.TaskDir("T-MULTICHG-A"), "repo")
	if err := os.WriteFile(filepath.Join(repoA, "manual_note.txt"), []byte("wip edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Skipping ahead to review or test MUST be rejected with exit code 2.
	if st, err := engA.Resume(context.Background(), "T-MULTICHG-A", state.StageReview); ExitCode(st, err) != 2 {
		t.Fatalf("expected exit 2 rejecting --from review while design-review unfinished, got err=%v exit=%d", err, ExitCode(st, err))
	}
	if st, err := engA.Resume(context.Background(), "T-MULTICHG-A", state.StageTest); ExitCode(st, err) != 2 {
		t.Fatalf("expected exit 2 rejecting --from test while design-review unfinished, got err=%v exit=%d", err, ExitCode(st, err))
	}

	// Default resume starts at design-review and completes the entire pipeline!
	stA, err := engA.Resume(context.Background(), "T-MULTICHG-A", "")
	if err != nil {
		t.Fatalf("Resume from design-review failed: %v", err)
	}
	if stA.TaskStatus != state.TaskCompleted || stA.QualityStatus != state.QualityPassed {
		t.Fatalf("expected COMPLETED/PASSED, got %s/%s", stA.TaskStatus, stA.QualityStatus)
	}

	// Scenario B: After full completion, editing ONLY Verification Command reruns ONLY test (0 new agent calls, keeps patch)!
	callsBeforeTestEdit := stA.AgentCallsUsed
	taskMDPath := filepath.Join(engA.TaskDir("T-MULTICHG-A"), "task.md")
	oldTaskMD, _ := os.ReadFile(taskMDPath)
	newTaskMD := strings.Replace(string(oldTaskMD), "go test ./...", "go test -v ./...", 1)
	if err := os.WriteFile(taskMDPath, []byte(newTaskMD), 0o644); err != nil {
		t.Fatal(err)
	}
	stTestOnly, err := engA.Resume(context.Background(), "T-MULTICHG-A", "")
	if err != nil {
		t.Fatalf("test-only resume failed: %v", err)
	}
	if stTestOnly.AgentCallsUsed != callsBeforeTestEdit {
		t.Fatalf("test-only resume consumed agent calls: before=%d after=%d", callsBeforeTestEdit, stTestOnly.AgentCallsUsed)
	}
	if stTestOnly.QualityStatus != state.QualityPassed || stTestOnly.Evidence.Test == nil || stTestOnly.Evidence.Test.RuleUsed != "builtin:go-test-verbose" {
		t.Fatalf("expected test-only rerun with verbose parser and PASSED, got quality=%s test=%+v", stTestOnly.QualityStatus, stTestOnly.Evidence.Test)
	}

	// Changing only the test evidence rule must also keep review and reconstructed patch evidence.
	ruleCfg := cfg
	ruleCfg.TestEvidenceRegex = `--- PASS: TestDiv`
	ruleRun := newTestEngine(ruleCfg, devA, revA)
	ruleOnly, err := ruleRun.Resume(context.Background(), "T-MULTICHG-A", "")
	if err != nil || ruleOnly.AgentCallsUsed != callsBeforeTestEdit || ruleOnly.QualityStatus != state.QualityPassed {
		t.Fatalf("test-rule-only resume did not preserve other evidence: calls=%d quality=%s err=%v",
			ruleOnly.AgentCallsUsed, ruleOnly.QualityStatus, err)
	}
	if ruleOnly.Evidence.Test.AttemptID == stTestOnly.Evidence.Test.AttemptID ||
		*ruleOnly.Evidence.Patch != *stTestOnly.Evidence.Patch ||
		ruleOnly.Evidence.CodeReview.AttemptID != stTestOnly.Evidence.CodeReview.AttemptID {
		t.Fatal("test-rule change re-ran review or patch reconstruction, or reused stale verification")
	}
	engA = ruleRun

	// Scenario C: Manual code edit after completion -> --from test rejected (exit 2); default Resume cuts new checkpoint and runs review+test.
	prevCheckpoint := stTestOnly.CheckpointSHA
	prevVersion := stTestOnly.Version
	if err := os.WriteFile(filepath.Join(repoA, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\t// manual tweak\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err := engA.Resume(context.Background(), "T-MULTICHG-A", state.StageTest); ExitCode(st, err) != 2 {
		t.Fatalf("manual code edit with --from test must fail with exit 2, got err=%v exit=%d", err, ExitCode(st, err))
	}
	stManual, err := engA.Resume(context.Background(), "T-MULTICHG-A", "")
	if err != nil {
		t.Fatalf("Resume after manual code edit failed: %v", err)
	}
	if stManual.CheckpointSHA == prevCheckpoint || stManual.Version != prevVersion+1 {
		t.Fatalf("expected new checkpoint and version+1 after manual code edit: old=(%s,v%d) new=(%s,v%d)",
			prevCheckpoint, prevVersion, stManual.CheckpointSHA, stManual.Version)
	}
	if stManual.TaskStatus != state.TaskCompleted || stManual.QualityStatus != state.QualityPassed {
		t.Fatalf("expected COMPLETED/PASSED after manual code review+test, got %s/%s", stManual.TaskStatus, stManual.QualityStatus)
	}

	// Scenario D: Both decision.md AND code changed -> --from test rejected pointing to earliest stage "design".
	if err := os.WriteFile(filepath.Join(engA.TaskDir("T-MULTICHG-A"), "decision.md"), []byte("New architecture constraint\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int { return a / b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stBoth, errBoth := engA.Resume(context.Background(), "T-MULTICHG-A", state.StageTest)
	if ExitCode(stBoth, errBoth) != 2 || !strings.Contains(errBoth.Error(), `"design"`) {
		t.Fatalf("expected exit 2 mentioning earliest stage design, got err=%v exit=%d", errBoth, ExitCode(stBoth, errBoth))
	}
}

func TestResumeIdempotentDeliveryAndPendingRevisionRetry(t *testing.T) {
	origRepo, baseSHA, cfg := setupEngineEnv(t)

	// Fail on the 2nd Dev call (first fix attempt) so PendingCodeRevision=1 stays pending, then succeed on 3rd Dev call.
	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		switch call {
		case 1:
			_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\t// buggy\n\treturn a / b\n}\n"), 0o644)
			return "handoff v1", nil
		case 2:
			return "", errors.New("simulated transient error on fix round 1")
		default:
			_ = os.WriteFile(filepath.Join(req.WorkDir, "calc.go"), []byte("package sample\n\nfunc Div(a, b int) int {\n\tif b == 0 { return 0 }\n\treturn a / b\n}\n"), 0o644)
			return "handoff v2 fixed", nil
		}
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), call == 1), nil
	})

	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{TaskID: "T-RETRY", OrigRepo: origRepo, BaseSHA: baseSHA, Template: "bug", Goal: "retry pending revision", TestCmd: "go test ./..."}); err != nil {
		t.Fatal(err)
	}

	// First run: 2 probes + dev(1) + review(1, HIGH) + fix(1, fails) = 5 calls, CodeRevisionCount=1, PendingCodeRevision=1.
	stFail, errFail := eng.Run(context.Background(), "T-RETRY")
	if errFail == nil {
		t.Fatalf("expected failure on simulated transient fix error")
	}
	if stFail.CodeRevisionCount != 1 || stFail.PendingCodeRevision != 1 || stFail.AgentCallsUsed != 5 {
		t.Fatalf("unexpected pending revision state: rev=%d pending=%d calls=%d",
			stFail.CodeRevisionCount, stFail.PendingCodeRevision, stFail.AgentCallsUsed)
	}

	// Resume retries the SAME pending revision round (CodeRevisionCount stays 1!) while charging 1 new agent call for retry + 1 for review = 7 total.
	stDone, err := eng.Resume(context.Background(), "T-RETRY", "")
	if err != nil {
		t.Fatalf("Resume retry failed: %v", err)
	}
	if stDone.TaskStatus != state.TaskCompleted || stDone.QualityStatus != state.QualityPassed {
		t.Fatalf("expected COMPLETED/PASSED, got %s/%s", stDone.TaskStatus, stDone.QualityStatus)
	}
	if stDone.CodeRevisionCount != 1 || stDone.PendingCodeRevision != 0 {
		t.Fatalf("retry of pending revision must reuse round 1 (not increment to 2): rev=%d pending=%d",
			stDone.CodeRevisionCount, stDone.PendingCodeRevision)
	}
	if stDone.AgentCallsUsed != 7 {
		t.Fatalf("AgentCallsUsed = %d, want 7 (5 prior + 1 retry + 1 re-review)", stDone.AgentCallsUsed)
	}

	// Repeated Resume after full completion must be a no-op with 0 extra agent calls.
	stAgain, err := eng.Resume(context.Background(), "T-RETRY", "")
	if err != nil {
		t.Fatalf("idempotent resume failed: %v", err)
	}
	if stAgain.AgentCallsUsed != 7 || stAgain.TaskStatus != state.TaskCompleted || stAgain.QualityStatus != state.QualityPassed {
		t.Fatalf("repeated resume unexpected state: calls=%d task=%s quality=%s", stAgain.AgentCallsUsed, stAgain.TaskStatus, stAgain.QualityStatus)
	}

	// Simulate missing patch verification (all stages completed, Patch=nil) -> Resume only runs patch verification!
	taskDir := eng.TaskDir("T-RETRY")
	stNoPatch, _ := state.Load(taskDir)
	stNoPatch.Evidence.Patch = nil
	stNoPatch.QualityStatus = state.ComputeQualityStatus(stNoPatch.QualityEvidence())
	stNoPatch.TaskStatus = state.TaskWaitingUser
	if stNoPatch.QualityStatus != state.QualityPending {
		t.Fatalf("without patch evidence quality must be PENDING, got %s", stNoPatch.QualityStatus)
	}
	_ = state.SaveAtomic(taskDir, stNoPatch)

	stPatched, err := eng.Resume(context.Background(), "T-RETRY", "")
	if err != nil {
		t.Fatalf("patch-only resume failed: %v", err)
	}
	if stPatched.AgentCallsUsed != 7 || stPatched.TaskStatus != state.TaskCompleted || stPatched.QualityStatus != state.QualityPassed {
		t.Fatalf("patch-only resume unexpected: calls=%d task=%s quality=%s", stPatched.AgentCallsUsed, stPatched.TaskStatus, stPatched.QualityStatus)
	}
}
