package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"fuga/internal/provider"
	"fuga/internal/report"
	"fuga/internal/state"
)

func TestFindingDispositionsFollowStageTargetAndAttempt(t *testing.T) {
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
		EnableDesignStage: true, Goal: "Design and implement change", TestCmd: "go test -v ./...",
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
		"quality_status = FAILED", "task_status = WAITING_USER", "exit_code = 4",
		"tokens_used = unknown", "cost_usd = unknown", st.Evidence.Test.LogPath, "new.txt",
	} {
		if !strings.Contains(doc, item) {
			t.Errorf("delivery report missing %q", item)
		}
	}
	var terminal bytes.Buffer
	if err := report.Status(&terminal, eng.TaskDir(id), st); err != nil || !strings.Contains(terminal.String(), "cost_usd = unknown") {
		t.Fatalf("status did not retain unknown usage: %s (%v)", terminal.String(), err)
	}
}

func TestExportRefreshRebuildsModifiedPatch(t *testing.T) {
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
		Template: "bug", Goal: "Exercise patch refresh", TestCmd: "go test -v ./...",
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

func TestSelectReviewSkipsRejectedTypeMismatchHistory(t *testing.T) {
	taskDir := t.TempDir()
	const sha = "deadbeef"
	const model = "deepseek-v4.1-flash"

	// Current, valid code review with a blocking finding F-002.
	current := `{"reviewer_model":"` + model + `","checkpoint_sha":"` + sha + `","summary":"s","findings":[
		{"id":"F-002","severity":"HIGH","location":{"file":"a.go","line":3},"claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}]}`
	if err := os.WriteFile(filepath.Join(taskDir, "current.json"), []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}
	// A rejected historical attempt whose JSON has a type mismatch ("findings" is a string).
	if err := os.WriteFile(filepath.Join(taskDir, "bad.json"), []byte(`{"reviewer_model":"`+model+`","checkpoint_sha":"`+sha+`","summary":"s","findings":"none"}`), 0o644); err != nil {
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
			{Stage: state.StageReview, AttemptID: "attempt-bad", ReportPath: "bad.json", Result: state.StageResultFailed},
		},
	}

	review, err := selectReview(taskDir, st, "", "F-002")
	if err != nil {
		t.Fatalf("rejected type-mismatch history should be skipped, got: %v", err)
	}
	if review.AttemptID != "attempt-cur" {
		t.Fatalf("selected attempt = %q, want attempt-cur", review.AttemptID)
	}
}

func TestSelectReviewSkipsRejectedInvalidParagraphHistory(t *testing.T) {
	taskDir := t.TempDir()
	const sha = "deadbeef"
	const model = "deepseek-v4.1-flash"

	current := `{"reviewer_model":"` + model + `","checkpoint_sha":"` + sha + `","summary":"s","findings":[
		{"id":"F-002","severity":"HIGH","location":{"file":"a.go","line":3},"claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}]}`
	if err := os.WriteFile(filepath.Join(taskDir, "current.json"), []byte(current), 0o644); err != nil {
		t.Fatal(err)
	}
	// A rejected historical design report with an invalid paragraph (0), which
	// unmarshals into validator.ErrInvalidLocationParagraph rather than a JSON syntax/type error.
	if err := os.WriteFile(filepath.Join(taskDir, "bad-para.json"),
		[]byte(`{"reviewer_model":"`+model+`","design_hash":"h","summary":"s","findings":[
			{"id":"D-001","severity":"HIGH","location":{"file":"design.md","paragraph":0},"claim":"c","evidence":"e","suggestion":"s","status":"OPEN"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	st := state.TaskState{
		TaskID:        "T-SELECT-PARA",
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
			{Stage: state.StageDesignReview, AttemptID: "attempt-bad-para", ReportPath: "bad-para.json", Result: state.StageResultFailed},
		},
	}

	review, err := selectReview(taskDir, st, "", "F-002")
	if err != nil {
		t.Fatalf("rejected invalid-paragraph history should be skipped, got: %v", err)
	}
	if review.AttemptID != "attempt-cur" {
		t.Fatalf("selected attempt = %q, want attempt-cur", review.AttemptID)
	}
}
