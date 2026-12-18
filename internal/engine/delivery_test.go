package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"fuga/internal/gitops"
	"fuga/internal/provider"
	"fuga/internal/report"
	"fuga/internal/state"
)

func TestFindingDispositionsFollowStageTargetAndAttempt(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)
	cfg.MaxRevisions = 0
	const id = "T-DISPOSITIONS"
	const model = "deepseek-v4.1-flash"

	dev := standardDevProvider(func(req provider.RunRequest, call int) (string, error) {
		if call == 1 {
			return "# Design\n## 接口契约\nDraft contract\n", nil
		}
		return "implementation self-assessment: F-001 FIXED",
			os.WriteFile(filepath.Join(req.WorkDir, "new.txt"), []byte("candidate\n"), 0o644)
	})
	rev := standardRevProvider(func(req provider.RunRequest, call int) (string, error) {
		if call == 1 {
			raw := makeDesignReviewJSON(model, extractDesignHashFromPrompt(t, req.Prompt), "v1/design.md", true)
			return strings.ReplaceAll(raw, "D-001", "F-001"), nil
		}
		return makeCodeReviewJSON(model, extractCheckpointFromPrompt(t, req.Prompt), true), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	ctx := context.Background()
	_, err := eng.Init(InitRequest{
		TaskID: id, OrigRepo: origRepo, BaseSHA: base, Template: "feature",
		EnableDesignStage: true, Goal: "Design and implement change", TestCmd: fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatal(err)
	}

	design, err := eng.Run(ctx, id)
	assertEngineCode(t, err, CodeRevisionExhausted)
	dr := design.Evidence.DesignReview
	originalFile := filepath.Join(eng.TaskDir(id), dr.ReportPath)
	original := readDeliveryArtifact(t, originalFile)
	_, err = eng.Ignore(id, "", "F-001", "  ")
	assertEngineCode(t, err, CodeInvalidInput)
	ignored, err := eng.Ignore(id, "", "F-001", "accept design risk")
	if err != nil || !ignored.CompletedStages[state.StageDesignReview] {
		t.Fatalf("design disposition did not clear its gate: %v, %v", err, ignored.CompletedStages)
	}
	repeated, err := eng.Ignore(id, dr.AttemptID, "F-001", "accept design risk")
	if err != nil || repeated.TransitionSeq != ignored.TransitionSeq || len(repeated.IgnoredFindings) != 1 {
		t.Fatalf("duplicate disposition was not idempotent: %v, %v", err, repeated.IgnoredFindings)
	}
	if !bytes.Equal(original, readDeliveryArtifact(t, originalFile)) {
		t.Fatal("disposition changed its original review")
	}

	code, err := eng.Resume(ctx, id, "")
	assertEngineCode(t, err, CodeRevisionExhausted)
	cr := code.Evidence.CodeReview
	if code.CompletedStages[state.StageReview] || code.QualityEvidence().OpenBlocking != 1 {
		t.Fatal("design disposition closed same-number code finding")
	}
	_, err = eng.Ignore(id, "", "F-001", "accept code risk")
	assertEngineCode(t, err, CodeInvalidInput)

	_, err = eng.Ignore(id, cr.AttemptID, "F-001", "accept original code report")
	if err != nil {
		t.Fatal(err)
	}
	reviewed, err := eng.Resume(ctx, id, state.StageReview)
	assertEngineCode(t, err, CodeRevisionExhausted)
	if reviewed.QualityEvidence().OpenBlocking != 1 {
		t.Fatal("previous code disposition closed the same-checkpoint re-review finding")
	}
	_, err = eng.Ignore(id, cr.AttemptID, "F-001", "accept code risk")
	assertEngineCode(t, err, CodeInvalidInput)
	latest, err := eng.Status(id)
	if err != nil {
		t.Fatal(err)
	}
	if latest.Evidence.CodeReview.AttemptID == cr.AttemptID || latest.CheckpointSHA != code.CheckpointSHA {
		t.Fatal("same-checkpoint re-review did not archive a distinct attempt")
	}
	_, err = eng.Ignore(id, latest.Evidence.CodeReview.AttemptID, "F-001", "accept code risk")
	if err != nil {
		t.Fatal(err)
	}
	delivered, err := eng.Resume(ctx, id, "")
	if err != nil || delivered.TaskStatus != state.TaskCompleted || delivered.QualityStatus != state.QualityAcceptedWithRisks {
		t.Fatalf("delivery with dispositions: task=%s quality=%s error=%v",
			delivered.TaskStatus, delivered.QualityStatus, err)
	}
	if delivered.AgentCallsUsed != latest.AgentCallsUsed || delivered.QualityEvidence().IgnoredBlocking != 2 {
		t.Fatal("resume repeated an accepted review or dropped a disposition")
	}

	// Changing the working tree makes the code report stale even before resume records a new checkpoint.
	if err := os.WriteFile(filepath.Join(eng.TaskDir(id), "repo", "new.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = eng.Ignore(id, delivered.Evidence.CodeReview.AttemptID, "F-001", "accept code risk")
	assertEngineCode(t, err, CodeResumeRequired)
	next, err := eng.Resume(ctx, id, "")
	assertEngineCode(t, err, CodeRevisionExhausted)
	if next.CheckpointSHA == delivered.CheckpointSHA || next.QualityEvidence().OpenBlocking != 1 ||
		len(next.IgnoredFindings) != len(delivered.IgnoredFindings) {
		t.Fatal("new checkpoint lost disposition history or inherited a stale disposition")
	}

}

func TestForceExportRetainsFailedVerificationAndTaskStatus(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)
	const id = "T-FAILED-EXPORT"
	dev := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return "implementation", os.WriteFile(filepath.Join(req.WorkDir, "new.txt"), []byte("candidate\n"), 0o644)
	})
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	_, err := eng.Init(InitRequest{
		TaskID: id, OrigRepo: origRepo, BaseSHA: base, Template: "bug",
		Goal: "Exercise a failing candidate", TestCmd: "printf 'original failure marker\\n'; exit 4",
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := eng.Run(context.Background(), id)
	assertEngineCode(t, err, CodeTestsFailed)
	assertReason(t, eng, before, "verification_failed", state.ReasonVerificationExecutionFailed,
		"verification failed (exit_code=4)", true)
	logPath := filepath.Join(eng.TaskDir(id), before.Evidence.Test.LogPath)
	original := readDeliveryArtifact(t, logPath)
	if !bytes.Contains(original, []byte("original failure marker")) {
		t.Fatal("test failure was not archived")
	}

	_, err = eng.Export(id, false)
	assertEngineCode(t, err, CodeStageBlocked)
	result, err := eng.Export(id, true)
	if err != nil {
		t.Fatal(err)
	}
	st := result.State
	if st.TaskStatus != before.TaskStatus || st.QualityStatus != state.QualityFailed || ExitCode(st, nil) != 1 {
		t.Fatalf("forced export changed lifecycle or quality: %s/%s", st.TaskStatus, st.QualityStatus)
	}
	if !reflect.DeepEqual(st.Evidence.Test, before.Evidence.Test) || !bytes.Equal(original, readDeliveryArtifact(t, logPath)) {
		t.Fatal("forced export changed original verification evidence")
	}
	if st.Evidence.Patch == nil || !st.Evidence.Patch.Verified || len(readDeliveryArtifact(t, result.PatchPath)) == 0 {
		t.Fatal("forced export did not publish a verified patch")
	}
	doc := string(readDeliveryArtifact(t, result.DeliveryPath))
	for _, item := range []string{
		"quality_status = 质量未通过（FAILED）", "task_status = 等待人工处理（WAITING_USER）", "退出码 4",
		"tokens_used = 未知", "cost_usd = 未知", "原始详情", "verification failed (exit_code=4)", st.Evidence.Test.LogPath, "new.txt",
		"验证命令执行失败。请查看本次验证日志。",
	} {
		if !strings.Contains(doc, item) {
			t.Errorf("delivery report missing %q", item)
		}
	}
	var terminal bytes.Buffer
	if err := report.Status(&terminal, eng.TaskDir(id), st); err != nil || !strings.Contains(terminal.String(), "cost_usd = 未知") {
		t.Fatalf("status did not retain unknown usage: %s (%v)", terminal.String(), err)
	}
}

func TestForceExportExplainsPauseWithoutAttempt(t *testing.T) {
	origRepo, base, cfg := setupEngineEnv(t)
	cfg.DefaultTestCmd = ""
	dev := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return "handoff", os.WriteFile(filepath.Join(req.WorkDir, "candidate.txt"), []byte("candidate"), 0o644)
	})
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	const id = "T-MISSING-COMMAND"
	_, err := eng.Init(InitRequest{TaskID: id, OrigRepo: origRepo, BaseSHA: base, Template: "bug", Goal: "Check export"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), id)
	assertEngineCode(t, err, CodeTestsFailed)
	assertReason(t, eng, st, "stage_blocked", state.ReasonVerificationCommandMissing,
		"verification command is empty", false)
	for range 2 {
		res, err := eng.Export(id, true)
		if err != nil {
			t.Fatal(err)
		}
		doc := string(readDeliveryArtifact(t, res.DeliveryPath))
		if !strings.Contains(doc, "缺少验证命令。") || !strings.Contains(doc, "default_test_cmd") ||
			!strings.Contains(doc, "task_status = 等待人工处理（WAITING_USER）") {
			t.Fatalf("forced export lost the recorded reason: %s", doc)
		}
	}

	// Exercise the pre-review consistency check against the same candidate with no reusable review.
	st, err = eng.Status(id)
	if err != nil {
		t.Fatal(err)
	}
	st.Evidence.CodeReview = nil
	dir := eng.TaskDir(id)
	if err := os.WriteFile(filepath.Join(dir, "repo", "candidate.txt"), []byte("manual edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = eng.runCodeReviewStage(context.Background(), dir, &st, cfg)
	assertEngineCode(t, err, CodeTamperDetected)
	assertReason(t, eng, st, "workspace_dirty", state.ReasonWorkspaceCheckpointMismatch,
		"workspace inconsistent with checkpoint prior to review", false)
}

func TestExportRefreshRebuildsModifiedPatch(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)
	const id = "T-PATCH-REFRESH"
	dev := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return "implementation", os.WriteFile(filepath.Join(req.WorkDir, "new.txt"), []byte("candidate\n"), 0o644)
	})
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng := newTestEngine(cfg, dev, rev)
	_, err := eng.Init(InitRequest{
		TaskID: id, OrigRepo: origRepo, BaseSHA: base,
		Template: "bug", Goal: "Exercise patch refresh", TestCmd: fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), id)
	if err != nil || st.TaskStatus != state.TaskCompleted || st.QualityStatus != state.QualityPassed {
		t.Fatalf("normal workflow did not deliver: %s/%s, %v", st.TaskStatus, st.QualityStatus, err)
	}
	taskDir := eng.TaskDir(id)
	patchPath := filepath.Join(taskDir, "candidate.patch")
	patch := readDeliveryArtifact(t, patchPath)
	readDeliveryArtifact(t, filepath.Join(taskDir, "delivery.md"))
	if err := os.WriteFile(patchPath, []byte("modified patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := eng.Export(id, false)
	if err != nil || !bytes.Equal(patch, readDeliveryArtifact(t, result.PatchPath)) {
		t.Fatalf("refresh did not reconstruct the original verified patch: %v", err)
	}
	if result.State.AgentCallsUsed != st.AgentCallsUsed {
		t.Fatal("local export consumed agent budget")
	}
	badTree := result.State
	badTree.CheckpointTree = "no-longer-the-checkpoint-tree"
	if err := state.SaveAtomic(taskDir, badTree); err != nil {
		t.Fatal(err)
	}
	rejected, err := eng.Export(id, true)
	assertEngineCode(t, err, CodePatchVerifyFailed)
	if rejected.PatchPath != "" || rejected.State.QualityStatus != state.QualityFailed ||
		!bytes.Equal(patch, readDeliveryArtifact(t, patchPath)) {
		t.Fatal("failed reconstruction published a patch or discarded the previously verified artifact")
	}

}

func assertEngineCode(t *testing.T, err error, want string) {
	t.Helper()
	var engineErr *EngineError
	if !errors.As(err, &engineErr) || engineErr.Code != want {
		t.Fatalf("expected %s, got %v", want, err)
	}
}

func readDeliveryArtifact(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSelectReviewSkipsRejectedMalformedHistory(t *testing.T) {
	const sha = "deadbeef"
	const model = "deepseek-v4.1-flash"
	current := `{"reviewer_model":"` + model + `","checkpoint_sha":"` + sha + `","summary":"s","findings":[
		{"id":"F-002","severity":"HIGH","location":{"file":"a.go","line":3},"claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}]}`

	for _, tc := range []struct {
		name      string
		stage     string
		badReport string
	}{
		{
			name:      "type mismatch findings field",
			stage:     state.StageReview,
			badReport: `{"reviewer_model":"` + model + `","checkpoint_sha":"` + sha + `","summary":"s","findings":"none"}`,
		},
		{
			name:  "invalid paragraph value 0",
			stage: state.StageDesignReview,
			badReport: `{"reviewer_model":"` + model + `","design_hash":"h","summary":"s","findings":[
				{"id":"D-001","severity":"HIGH","location":{"file":"design.md","paragraph":0},"claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(taskDir, "current.json"), []byte(current), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(taskDir, "bad.json"), []byte(tc.badReport), 0o644); err != nil {
				t.Fatal(err)
			}
			st := state.TaskState{
				TaskID:        "T-SELECT",
				CheckpointSHA: sha,
				Evidence: state.EvidenceState{CodeReview: &state.ReviewEvidence{
					AttemptID:          "attempt-cur",
					ReportPath:         "current.json",
					TargetHash:         sha,
					ReviewerModel:      model,
					Valid:              true,
					BlockingFindingIDs: []string{"F-002"},
				}},
				StageHistory: []state.StageRecord{
					{Stage: tc.stage, AttemptID: "attempt-bad", ReportPath: "bad.json", Result: state.StageResultFailed},
				},
			}
			review, err := selectReview(taskDir, st, "", "F-002")
			if err != nil {
				t.Fatalf("rejected malformed history should be skipped, got: %v", err)
			}
			if review.AttemptID != "attempt-cur" {
				t.Fatalf("selected attempt = %q, want attempt-cur", review.AttemptID)
			}
		})
	}
}

func TestCommitLocalSequentialIterationAndBranchFallback(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)

	// Task 1: auto-derived title, emits stage_started, commits locally onto origRepo's current branch.
	dev1 := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return "handoff 1", os.WriteFile(filepath.Join(req.WorkDir, "iter1.txt"), []byte("v1\n"), 0o644)
	})
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})
	eng1 := newTestEngine(cfg, dev1, rev)
	st1Init, err := eng1.Init(InitRequest{
		TaskID: "T-ITER-1", OrigRepo: origRepo, BaseSHA: base,
		Template: "bug", Goal: "# 实现第一阶段能力\n详细说明", TestCmd: fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if st1Init.Title != "实现第一阶段能力" {
		t.Fatalf("derived title = %q, want 实现第一阶段能力", st1Init.Title)
	}
	// Cannot commit before completion.
	if _, err := eng1.CommitLocal("T-ITER-1", CommitOptions{}); err == nil {
		t.Fatalf("expected CommitLocal before completion to fail")
	}

	st1, err := eng1.Run(context.Background(), "T-ITER-1")
	if err != nil || st1.TaskStatus != state.TaskCompleted || st1.QualityStatus != state.QualityPassed {
		t.Fatalf("task 1 failed: %s/%s err=%v", st1.TaskStatus, st1.QualityStatus, err)
	}
	// Verify stage_started events were emitted.
	evs, err := state.LoadEvents(eng1.TaskDir("T-ITER-1"))
	if err != nil {
		t.Fatal(err)
	}
	var startedStages []string
	for _, ev := range evs {
		if ev.Event == "stage_started" {
			startedStages = append(startedStages, ev.Stage)
		}
	}
	if len(startedStages) < 3 {
		t.Fatalf("expected stage_started for dev/review/test, got %v", startedStages)
	}

	res1, err := eng1.CommitLocal("T-ITER-1", CommitOptions{})
	if err != nil {
		t.Fatalf("CommitLocal merge: %v", err)
	}
	if res1.Mode != CommitModeMerge || res1.AlreadyCommitted || res1.CommitSHA == "" {
		t.Fatalf("unexpected CommitResult: %+v", res1)
	}
	if !strings.Contains(res1.CommitMessage, "实现第一阶段能力") {
		t.Errorf("default commit message should include title, got %q", res1.CommitMessage)
	}
	taskDir := eng1.TaskDir("T-ITER-1")
	if _, err := os.Lstat(filepath.Join(taskDir, "repo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merged worktree still on disk: %v", err)
	}
	out, err := exec.Command("git", "-C", origRepo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil || strings.Contains(string(out), "T-ITER-1") {
		t.Fatalf("merged worktree still registered or list failed: %v\n%s", err, out)
	}
	stored, err := eng1.Status("T-ITER-1")
	if err != nil || stored.Evidence.Delivery == nil || stored.Evidence.Delivery.CommitSHA != res1.CommitSHA {
		t.Fatalf("local commit was not recorded: %+v, %v", stored.Evidence.Delivery, err)
	}
	for _, path := range []string{"events.jsonl", st1.Evidence.CodeReview.ReportPath, st1.Evidence.Test.LogPath} {
		readDeliveryArtifact(t, filepath.Join(taskDir, path))
	}
	exported, err := eng1.Export("T-ITER-1", false)
	if err != nil {
		t.Fatalf("export after merge cleanup: %v", err)
	}
	readDeliveryArtifact(t, exported.PatchPath)
	if !strings.Contains(string(readDeliveryArtifact(t, exported.DeliveryPath)), res1.CommitSHA) {
		t.Fatal("delivery report is missing the recorded commit")
	}
	if err := os.WriteFile(exported.PatchPath, []byte("tampered patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = eng1.Export("T-ITER-1", true)
	assertEngineCode(t, err, CodePatchVerifyFailed)

	// Repeat CommitLocal is idempotent.
	res1Again, err := eng1.CommitLocal("T-ITER-1", CommitOptions{})
	if err != nil || !res1Again.AlreadyCommitted || res1Again.CommitSHA != res1.CommitSHA {
		t.Fatalf("expected idempotent repeat commit, got %+v err=%v", res1Again, err)
	}

	// Task 2: starts from HEAD in origRepo and must see iter1.txt from Task 1's local commit!
	dev2 := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		prev, rerr := os.ReadFile(filepath.Join(req.WorkDir, "iter1.txt"))
		if rerr != nil || string(prev) != "v1\n" {
			return "", errors.New("task 2 did not inherit task 1 local commit")
		}
		return "handoff 2", os.WriteFile(filepath.Join(req.WorkDir, "iter2.txt"), []byte("v2\n"), 0o644)
	})
	eng2 := newTestEngine(cfg, dev2, rev)
	st2Init, err := eng2.Init(InitRequest{
		TaskID: "T-ITER-2", Title: "第二阶段迭代", OrigRepo: origRepo, BaseSHA: "HEAD",
		Template: "bug", Goal: "在第一阶段基础上扩展", TestCmd: fastVerboseTestCmd,
	})
	if err != nil {
		t.Fatal(err)
	}
	if st2Init.Title != "第二阶段迭代" {
		t.Fatalf("explicit title = %q, want 第二阶段迭代", st2Init.Title)
	}
	if _, err := eng2.Run(context.Background(), "T-ITER-2"); err != nil {
		t.Fatalf("task 2 run: %v", err)
	}

	originalFile := filepath.Join(origRepo, "iter1.txt")
	const uncommittedEdit = "uncommitted edit\n"
	if err := os.WriteFile(originalFile, []byte(uncommittedEdit), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = eng2.CommitLocal("T-ITER-2", CommitOptions{})
	var commitErr *EngineError
	if !errors.As(err, &commitErr) || commitErr.Code != CodeCommitTargetDirty {
		t.Fatalf("dirty original worktree should block merge with %s, got %v", CodeCommitTargetDirty, err)
	}
	repo2 := filepath.Join(eng2.TaskDir("T-ITER-2"), "repo")
	readDeliveryArtifact(t, filepath.Join(repo2, "iter2.txt"))

	res2, err := eng2.CommitLocal("T-ITER-2", CommitOptions{NewBranch: true})
	if err != nil {
		t.Fatalf("CommitLocal branch: %v", err)
	}
	if res2.Mode != CommitModeBranch || res2.Branch != "fuga/T-ITER-2" {
		t.Fatalf("unexpected branch commit result: %+v", res2)
	}
	if _, err := os.Stat(filepath.Join(origRepo, "iter2.txt")); !os.IsNotExist(err) {
		t.Fatalf("local_branch mode must not modify origRepo working tree")
	}
	if got, err := os.ReadFile(originalFile); err != nil || string(got) != uncommittedEdit {
		t.Fatalf("local_branch mode must preserve original edit: got %q, err=%v", got, err)
	}
	readDeliveryArtifact(t, filepath.Join(repo2, "iter2.txt"))

	if err := os.WriteFile(originalFile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", origRepo, "worktree", "lock", repo2).CombinedOutput(); err != nil {
		t.Fatalf("lock task worktree: %v\n%s", err, out)
	}
	merged, err := eng2.CommitLocal("T-ITER-2", CommitOptions{})
	if err == nil || merged.Mode != CommitModeMerge || merged.CommitSHA == "" {
		t.Fatalf("expected a recorded commit with a cleanup error, got %+v, %v", merged, err)
	}
	readDeliveryArtifact(t, filepath.Join(repo2, "iter2.txt"))
	if out, err := exec.Command("git", "-C", origRepo, "worktree", "unlock", repo2).CombinedOutput(); err != nil {
		t.Fatalf("unlock task worktree: %v\n%s", err, out)
	}
	retried, err := eng2.CommitLocal("T-ITER-2", CommitOptions{})
	if err != nil || !retried.AlreadyCommitted || retried.CommitSHA != merged.CommitSHA {
		t.Fatalf("cleanup retry did not reuse the commit: %+v, %v", retried, err)
	}
	if head, err := gitops.RevParse(origRepo, "HEAD"); err != nil || head != merged.CommitSHA {
		t.Fatalf("unexpected original HEAD after cleanup retry: %q, %v", head, err)
	}
	if _, err := os.Lstat(repo2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still on disk after cleanup retry: %v", err)
	}
}

func TestDesignReviewAutoRetriesOnceOnFormatValidationFailure(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)

	var lastDesignPrompt string
	dev := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if strings.Contains(req.OutputPath, "design.md") {
			lastDesignPrompt = req.Prompt
			return "# Design\n\n## Architecture\nSimple design.\n", nil
		}
		return "handoff", os.WriteFile(filepath.Join(req.WorkDir, "impl.txt"), []byte("ok\n"), 0o644)
	})
	var revCalls int
	var secondPrompt, seenSchema string
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if strings.Contains(req.OutputPath, "design-review.json") {
			revCalls++
			seenSchema = req.OutputSchemaJSON
			if revCalls == 1 {
				// Simulate pi/deepseek omitting design_hash on first attempt.
				return `{"reviewer_model":"deepseek-v4.1-flash","summary":"missing hash","findings":[]}`, nil
			}
			secondPrompt = req.Prompt
			hash := extractDesignHashFromPrompt(t, req.Prompt)
			return makeDesignReviewJSON("deepseek-v4.1-flash", hash, "v1/design.md", false), nil
		}
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), false), nil
	})

	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{
		TaskID: "T-VAL-RETRY", OrigRepo: origRepo, BaseSHA: base,
		Template: "feature", EnableDesignStage: true, PauseAfterDesign: true,
		Goal: "verify format validation auto retry", TestCmd: fastVerboseTestCmd,
	}); err != nil {
		t.Fatal(err)
	}
	st, err := eng.Run(context.Background(), "T-VAL-RETRY")
	if err != nil {
		t.Fatalf("expected auto-retry to recover design-review, got err=%v", err)
	}
	if revCalls != 2 {
		t.Fatalf("expected 2 design-review calls (1 fail + 1 retry), got %d", revCalls)
	}
	if !strings.Contains(seenSchema, `"design_hash"`) {
		t.Errorf("expected OutputSchemaJSON to bind design_hash, got %q", seenSchema)
	}
	if !strings.Contains(secondPrompt, "missing or invalid 'design_hash'") {
		t.Errorf("expected retry prompt to include validation feedback, got %q", secondPrompt)
	}
	if !st.CompletedStages[state.StageDesignReview] {
		t.Fatalf("design-review should be marked completed after retry")
	}

	// Submitting human design feedback writes decision.md and causes Resume to re-run design with it.
	if _, err := eng.UpdateDecision("T-VAL-RETRY", "必须拆分独立守卫函数"); err != nil {
		t.Fatalf("UpdateDecision: %v", err)
	}
	if _, err := eng.Resume(context.Background(), "T-VAL-RETRY", ""); err != nil {
		t.Fatalf("Resume after UpdateDecision: %v", err)
	}
	if !strings.Contains(lastDesignPrompt, "必须拆分独立守卫函数") {
		t.Errorf("expected resumed design prompt to receive decision.md feedback, got %q", lastDesignPrompt)
	}
}

func TestSteerTaskPreservesApprovedDesignAndGrantsBoundedRevision(t *testing.T) {
	t.Parallel()
	origRepo, base, cfg := setupEngineEnv(t)
	cfg.MaxRevisions = 1

	var designRuns, devRuns int
	var lastDevPrompt string
	dev := standardDevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if strings.Contains(req.OutputPath, "design.md") {
			designRuns++
			return "# Design\n\n## Architecture\nApproved design.\n", nil
		}
		devRuns++
		lastDevPrompt = req.Prompt
		return "handoff", os.WriteFile(filepath.Join(req.WorkDir, "impl.txt"),
			[]byte(strings.Repeat("v", devRuns)+"\n"), 0o644)
	})
	var codeRevRuns int
	rev := standardRevProvider(func(req provider.RunRequest, _ int) (string, error) {
		if strings.Contains(req.OutputPath, "design-review.json") {
			return makeDesignReviewJSON("deepseek-v4.1-flash", extractDesignHashFromPrompt(t, req.Prompt), "v1/design.md", false), nil
		}
		codeRevRuns++
		// Block first 2 code reviews so auto revision cap (1) is exhausted, pass on steered 3rd review.
		return makeCodeReviewJSON("deepseek-v4.1-flash", extractCheckpointFromPrompt(t, req.Prompt), codeRevRuns <= 2), nil
	})

	eng := newTestEngine(cfg, dev, rev)
	if _, err := eng.Init(InitRequest{
		TaskID: "T-STEER", OrigRepo: origRepo, BaseSHA: base,
		Template: "feature", EnableDesignStage: true, PauseAfterDesign: false,
		Goal: "verify human code steering without invalidating design", TestCmd: fastVerboseTestCmd,
	}); err != nil {
		t.Fatal(err)
	}
	stBlocked, err := eng.Run(context.Background(), "T-STEER")
	if err == nil || stBlocked.TaskStatus != state.TaskWaitingUser || stBlocked.CodeRevisionCount != 1 {
		t.Fatalf("expected WAITING_USER at rev 1/1, got st=%+v err=%v", stBlocked, err)
	}
	if designRuns != 1 {
		t.Fatalf("designRuns = %d, want 1", designRuns)
	}

	steered, err := eng.SteerTask("T-STEER", SteerOptions{
		Guidance:      "用互斥锁保护共享映射写入",
		GrantRevision: true,
	})
	if err != nil {
		t.Fatalf("SteerTask: %v", err)
	}
	if steered.MaxRevisions != 2 || steered.CodeRevisionCount != 2 {
		t.Fatalf("expected rev 2/2 after GrantRevision, got %d/%d", steered.CodeRevisionCount, steered.MaxRevisions)
	}

	stDone, err := eng.Resume(context.Background(), "T-STEER", "")
	if err != nil || stDone.TaskStatus != state.TaskCompleted || stDone.QualityStatus != state.QualityPassed {
		t.Fatalf("Resume after SteerTask failed: st=%+v err=%v", stDone, err)
	}
	if designRuns != 1 {
		t.Fatalf("SteerTask must NOT invalidate approved design.md: designRuns = %d, want 1", designRuns)
	}
	if !strings.Contains(lastDevPrompt, "用互斥锁保护共享映射写入") || !strings.Contains(lastDevPrompt, "F-001") {
		t.Errorf("expected steered dev prompt to include guidance and open finding F-001, got %q", lastDevPrompt)
	}

	readiness := gitops.InspectDeliveryTarget(origRepo, filepath.Join(eng.TaskDir("T-STEER"), "candidate.patch"))
	if !readiness.CanMergeCleanly || readiness.SuggestedMode != CommitModeMerge {
		t.Errorf("expected clean merge readiness on origRepo, got %+v", readiness)
	}
}
