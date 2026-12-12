package gitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type repoSnapshot struct {
	head  string
	index string
	files map[string]string
}

func snapshotRepo(t *testing.T, repo string) repoSnapshot {
	t.Helper()
	head, err := runGitChecked(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("snapshot head: %v", err)
	}
	idx, err := runGitChecked(repo, "ls-files", "--stage")
	if err != nil {
		t.Fatalf("snapshot index: %v", err)
	}
	files := make(map[string]string)
	err = filepath.WalkDir(repo, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(repo, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		files[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot walk: %v", err)
	}
	return repoSnapshot{head: head, index: idx, files: files}
}

func assertSnapshotEqual(t *testing.T, before, after repoSnapshot) {
	t.Helper()
	if before.head != after.head {
		t.Fatalf("orig repo HEAD changed: %s -> %s", before.head, after.head)
	}
	if before.index != after.index {
		t.Fatalf("orig repo index changed:\nbefore:\n%s\nafter:\n%s", before.index, after.index)
	}
	if len(before.files) != len(after.files) {
		t.Fatalf("orig repo file count changed: %d -> %d", len(before.files), len(after.files))
	}
	for k, v := range before.files {
		if after.files[k] != v {
			t.Fatalf("orig repo file %q changed", k)
		}
	}
}

func initSampleRepo(t *testing.T) (repoDir, baseSHA string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "orig")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir orig: %v", err)
	}
	if _, err := runGitChecked(repoDir, "init"); err != nil {
		t.Fatalf("git init: %v", err)
	}

	// Create tracked files, including a tracked file under dist/ to test zero-exemption rule.
	writeTestFile(t, filepath.Join(repoDir, "README.md"), "hello fuga\n", 0o644)
	writeTestFile(t, filepath.Join(repoDir, "src", "app.go"), "package src\n\nfunc Answer() int { return 41 }\n", 0o644)
	writeTestFile(t, filepath.Join(repoDir, "dist", "tracked.js"), "console.log('tracked');\n", 0o644)
	writeTestFile(t, filepath.Join(repoDir, "scripts", "run.sh"), "#!/bin/sh\necho hi\n", 0o644)
	writeTestFile(t, filepath.Join(repoDir, "obsolete.txt"), "remove me\n", 0o644)

	if _, err := runGitChecked(repoDir, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if _, err := runGitChecked(
		repoDir,
		"-c", "user.name=Tester",
		"-c", "user.email=tester@local",
		"-c", "commit.gpgsign=false",
		"commit", "-m", "initial commit",
	); err != nil {
		t.Fatalf("git commit: %v", err)
	}
	// Also leave an untracked file in origRepo to confirm AC-01 preserves orig untracked files.
	writeTestFile(t, filepath.Join(repoDir, "local-notes.txt"), "untouched local note\n", 0o644)

	baseSHA, err := runGitChecked(repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	return repoDir, baseSHA
}

func writeTestFile(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func TestCreateAndRemoveWorktreeAndOrigUntouched(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	// Install rejecting hooks in origRepo/.git/hooks/ to confirm Fuga's internal gitops
	// commands (CreateWorktree / CreateCheckpointCommit) are not disrupted by shared repo hooks.
	writeTestFile(t, filepath.Join(origRepo, ".git", "hooks", "post-checkout"), "#!/bin/sh\necho blocked post-checkout >&2\nexit 1\n", 0o755)
	writeTestFile(t, filepath.Join(origRepo, ".git", "hooks", "commit-msg"), "#!/bin/sh\necho blocked commit-msg >&2\nexit 1\n", 0o755)
	before := snapshotRepo(t, origRepo)

	targetRepo := filepath.Join(t.TempDir(), "task-worktree")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree failed: %v", err)
	}

	// Verify HEAD matches baseSHA and targetRepo is a linked worktree (detached HEAD).
	gotHead, err := RevParse(targetRepo, "HEAD")
	if err != nil {
		t.Fatalf("RevParse HEAD: %v", err)
	}
	if gotHead != baseSHA {
		t.Errorf("worktree HEAD = %s, want %s", gotHead, baseSHA)
	}
	gitDir, err := runGitChecked(targetRepo, "rev-parse", "--git-dir")
	if err != nil {
		t.Fatalf("rev-parse --git-dir: %v", err)
	}
	commonDir, err := runGitChecked(targetRepo, "rev-parse", "--git-common-dir")
	if err != nil {
		t.Fatalf("rev-parse --git-common-dir: %v", err)
	}
	if filepath.Clean(gitDir) == filepath.Clean(commonDir) {
		t.Errorf("expected linked worktree git-dir != common-dir, both=%q", gitDir)
	}

	// Mutate worktree and make a checkpoint commit; origRepo working tree, HEAD, and index remain untouched.
	writeTestFile(t, filepath.Join(targetRepo, "src", "app.go"), "package src\n\nfunc Answer() int { return 42 }\n", 0o644)
	cpSHA, cpTree, err := CreateCheckpointCommit(targetRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}
	if cpSHA == baseSHA || cpTree == "" {
		t.Errorf("expected new checkpoint commit and tree, got sha=%s tree=%s", cpSHA, cpTree)
	}

	// No-op checkpoint when nothing changed should keep the same SHA.
	cpSHA2, cpTree2, err := CreateCheckpointCommit(targetRepo, 2)
	if err != nil {
		t.Fatalf("second no-op CreateCheckpointCommit: %v", err)
	}
	if cpSHA2 != cpSHA || cpTree2 != cpTree {
		t.Errorf("expected no-op checkpoint to keep SHA/tree, got %s/%s vs %s/%s", cpSHA2, cpTree2, cpSHA, cpTree)
	}

	after := snapshotRepo(t, origRepo)
	assertSnapshotEqual(t, before, after)

	// Removing the worktree must delete the directory and unregister it from origRepo.
	if err := RemoveWorktree(origRepo, targetRepo); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	if _, err := os.Stat(targetRepo); !os.IsNotExist(err) {
		t.Errorf("expected worktree directory %s to be removed", targetRepo)
	}
	wtList, err := runGitChecked(origRepo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	if strings.Contains(wtList, filepath.Base(targetRepo)) {
		t.Errorf("expected worktree to be unregistered, got:\n%s", wtList)
	}

	// Calling RemoveWorktree again (or when origRepo is gone) is idempotent.
	if err := RemoveWorktree(origRepo, targetRepo); err != nil {
		t.Errorf("idempotent RemoveWorktree failed: %v", err)
	}
	if err := RemoveWorktree(filepath.Join(t.TempDir(), "missing-orig"), targetRepo); err != nil {
		t.Errorf("RemoveWorktree with missing origRepo failed: %v", err)
	}
}

func TestCheckWorkspaceConsistencyAndRestore(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	targetRepo := filepath.Join(t.TempDir(), "isolated-repo")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, targetRepo) })

	writeTestFile(t, filepath.Join(targetRepo, "src", "app.go"), "package src\n\nfunc Answer() int { return 42 }\n", 0o644)
	cpSHA, _, err := CreateCheckpointCommit(targetRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}

	ignoreGlobs := []string{"*.pyc", "__pycache__/*", ".pytest_cache/*", "node_modules/*", "dist/*", "build/*"}

	// 1. Clean right after checkpoint.
	clean, diffText, err := CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(clean): %v", err)
	}
	if !clean || diffText != "" {
		t.Fatalf("expected clean workspace, got clean=%v diff=%q", clean, diffText)
	}

	// 2. Untracked build artifacts matching ignoreGlobs are allowed.
	writeTestFile(t, filepath.Join(targetRepo, "dist", "temp-bundle.js"), "built\n", 0o644)
	writeTestFile(t, filepath.Join(targetRepo, "pkg", "__pycache__", "mod.cpython-312.pyc"), "pyc\n", 0o644)
	writeTestFile(t, filepath.Join(targetRepo, "build", "sub", "out.o"), "obj\n", 0o644)
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(whitelisted untracked): %v", err)
	}
	if !clean {
		t.Fatalf("expected whitelisted untracked build artifacts to pass, got diff:\n%s", diffText)
	}

	// 3. Non-whitelisted untracked file MUST fail consistency check.
	writeTestFile(t, filepath.Join(targetRepo, "src", "sneaky.go"), "package src\n", 0o644)
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(untracked source): %v", err)
	}
	if clean || !strings.Contains(diffText, "src/sneaky.go") {
		t.Fatalf("expected non-whitelisted untracked file to fail, got clean=%v diff=%q", clean, diffText)
	}

	// Restore clean removes untracked files and restores checkpoint.
	if err := RestoreCheckpointClean(targetRepo, cpSHA); err != nil {
		t.Fatalf("RestoreCheckpointClean: %v", err)
	}
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil || !clean {
		t.Fatalf("expected clean after restore, got clean=%v err=%v diff=%q", clean, err, diffText)
	}

	// 4. CRITICAL (AC-11): Modifying a TRACKED file under dist/* MUST fail even though dist/* is in ignoreGlobs!
	writeTestFile(t, filepath.Join(targetRepo, "dist", "tracked.js"), "console.log('TAMPERED');\n", 0o644)
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(tracked dist/*): %v", err)
	}
	if clean || !strings.Contains(diffText, "dist/tracked.js") {
		t.Fatalf("tracked dist/* modification MUST be caught, got clean=%v diff=%q", clean, diffText)
	}

	// 5. Staging a file (index change) MUST fail even if under dist/*.
	if _, err := runGitChecked(targetRepo, "add", "dist/tracked.js"); err != nil {
		t.Fatalf("git add dist/tracked.js: %v", err)
	}
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, cpSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(staged dist/*): %v", err)
	}
	if clean || !strings.Contains(diffText, "dist/tracked.js") {
		t.Fatalf("staged dist/* change MUST be caught, got clean=%v diff=%q", clean, diffText)
	}

	// Restore again and verify tracked file content reverted.
	if err := RestoreCheckpointClean(targetRepo, cpSHA); err != nil {
		t.Fatalf("RestoreCheckpointClean after tamper: %v", err)
	}
	gotTracked, err := os.ReadFile(filepath.Join(targetRepo, "dist", "tracked.js"))
	if err != nil {
		t.Fatalf("read restored dist/tracked.js: %v", err)
	}
	if string(gotTracked) != "console.log('tracked');\n" {
		t.Errorf("restored dist/tracked.js = %q", string(gotTracked))
	}

	// 6. HEAD mismatch MUST fail consistency check.
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, baseSHA, ignoreGlobs)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency(HEAD mismatch): %v", err)
	}
	if clean || !strings.Contains(diffText, "HEAD mismatch") {
		t.Fatalf("expected HEAD mismatch failure, got clean=%v diff=%q", clean, diffText)
	}
}

func TestExportAndVerifyPatchFullLifecycle(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	beforeOrig := snapshotRepo(t, origRepo)

	taskDir := t.TempDir()
	targetRepo := filepath.Join(taskDir, "repo")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, targetRepo) })

	// 1. Modify existing file.
	writeTestFile(t, filepath.Join(targetRepo, "src", "app.go"), "package src\n\nfunc Answer() int { return 42 }\n", 0o644)
	// 2. Add new nested text file.
	writeTestFile(t, filepath.Join(targetRepo, "src", "helper", "util.go"), "package helper\n\nfunc OK() bool { return true }\n", 0o644)
	// 3. Delete existing tracked file.
	if err := os.Remove(filepath.Join(targetRepo, "obsolete.txt")); err != nil {
		t.Fatalf("remove obsolete.txt: %v", err)
	}
	// 4. Add binary file containing NUL and non-UTF8 bytes.
	binPath := filepath.Join(targetRepo, "assets", "icon.bin")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	binData := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0xff, 0xfe, 0x42, 0x00}
	if err := os.WriteFile(binPath, binData, 0o644); err != nil {
		t.Fatalf("write binary file: %v", err)
	}
	// 5. Change executable permission bit (chmod +x) on existing script.
	if err := os.Chmod(filepath.Join(targetRepo, "scripts", "run.sh"), 0o755); err != nil {
		t.Fatalf("chmod +x run.sh: %v", err)
	}

	cpSHA, cpTree, err := CreateCheckpointCommit(targetRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}

	verified, patchPath, detail, err := ExportAndVerifyPatch(targetRepo, baseSHA, cpSHA, taskDir)
	if err != nil {
		t.Fatalf("ExportAndVerifyPatch returned error: %v", err)
	}
	if !verified {
		t.Fatalf("expected verified=true, got false (detail: %s)", detail)
	}
	if !strings.Contains(detail, cpTree) {
		t.Errorf("detail %q should mention matched tree SHA %s", detail, cpTree)
	}
	if patchPath != filepath.Join(taskDir, "candidate.patch") {
		t.Errorf("patchPath = %q, want %q", patchPath, filepath.Join(taskDir, "candidate.patch"))
	}

	// Verify verify-tmp/ directory and worktree registration were both cleaned up.
	if _, err := os.Stat(filepath.Join(taskDir, "verify-tmp")); !os.IsNotExist(err) {
		t.Errorf("expected verify-tmp/ to be cleaned up")
	}
	if wtList, err := runGitChecked(origRepo, "worktree", "list", "--porcelain"); err != nil {
		t.Fatalf("git worktree list after ExportAndVerifyPatch: %v", err)
	} else if strings.Contains(wtList, "verify-tmp") {
		t.Errorf("expected verify-tmp worktree to be unregistered, got:\n%s", wtList)
	}

	// Double-check candidate.patch contains binary patch and mode change markers.
	patchRaw, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatalf("read candidate.patch: %v", err)
	}
	patchStr := string(patchRaw)
	if !strings.Contains(patchStr, "GIT binary patch") {
		t.Errorf("expected GIT binary patch in candidate.patch")
	}
	if !strings.Contains(patchStr, "new mode 100755") {
		t.Errorf("expected executable mode change (100755) in candidate.patch")
	}

	// 6. Missing-file interception: create an incomplete patch omitting src/helper/util.go
	// and assert VerifyPatch rejects it via Tree SHA mismatch!
	incompletePatch := filepath.Join(taskDir, "incomplete.patch")
	partialBytes, _, diffErr := runGit(
		targetRepo,
		"-c", "diff.noprefix=false",
		"-c", "diff.mnemonicPrefix=false",
		"diff", "--no-ext-diff", "--binary",
		baseSHA+".."+cpSHA,
		"--", "src/app.go", "obsolete.txt", "assets/icon.bin", "scripts/run.sh",
	)
	if diffErr != nil {
		t.Fatalf("generate partial patch: %v", diffErr)
	}
	if err := os.WriteFile(incompletePatch, partialBytes, 0o644); err != nil {
		t.Fatalf("write incomplete patch: %v", err)
	}

	okPartial, partialDetail, err := VerifyPatch(targetRepo, baseSHA, cpSHA, incompletePatch, taskDir)
	if err != nil {
		t.Fatalf("VerifyPatch(incomplete) returned unexpected error: %v", err)
	}
	if okPartial {
		t.Fatalf("expected incomplete patch missing a file to FAIL verification")
	}
	if !strings.Contains(partialDetail, "tree SHA mismatch") {
		t.Errorf("expected tree SHA mismatch detail, got %q", partialDetail)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "verify-tmp")); !os.IsNotExist(err) {
		t.Errorf("expected verify-tmp/ to be cleaned up after failed verification")
	}
	if wtList, err := runGitChecked(origRepo, "worktree", "list", "--porcelain"); err != nil {
		t.Fatalf("git worktree list after failed VerifyPatch: %v", err)
	} else if strings.Contains(wtList, "verify-tmp") {
		t.Errorf("expected verify-tmp worktree to be unregistered after failure, got:\n%s", wtList)
	}

	// 7. Empty patch against changed checkpoint must also be rejected!
	emptyPatch := filepath.Join(taskDir, "empty.patch")
	if err := os.WriteFile(emptyPatch, nil, 0o644); err != nil {
		t.Fatalf("write empty patch: %v", err)
	}
	okEmpty, emptyDetail, err := VerifyPatch(targetRepo, baseSHA, cpSHA, emptyPatch, taskDir)
	if err != nil {
		t.Fatalf("VerifyPatch(empty) returned error: %v", err)
	}
	if okEmpty || !strings.Contains(emptyDetail, "tree SHA mismatch") {
		t.Fatalf("expected empty patch on changed checkpoint to fail with tree SHA mismatch, got ok=%v detail=%q", okEmpty, emptyDetail)
	}

	// 8. Empty patch when checkpoint == baseSHA (no changes) should pass cleanly.
	okNoop, noopPath, noopDetail, err := ExportAndVerifyPatch(targetRepo, baseSHA, baseSHA, filepath.Join(taskDir, "noop"))
	if err != nil {
		t.Fatalf("ExportAndVerifyPatch(noop): %v", err)
	}
	if !okNoop || noopPath == "" {
		t.Fatalf("expected noop export to pass, got ok=%v detail=%q", okNoop, noopDetail)
	}

	// Confirm original repo is still 100% untouched (AC-01 / AC-14).
	afterOrig := snapshotRepo(t, origRepo)
	assertSnapshotEqual(t, beforeOrig, afterOrig)
}

func TestCheckWorkspaceConsistencyModeOnlyWithCoreFileModeFalse(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	targetRepo := filepath.Join(t.TempDir(), "isolated-repo")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, targetRepo) })

	// Explicitly disable core.fileMode in the repo config (reproducing global/local core.fileMode=false).
	if _, err := runGitChecked(targetRepo, "config", "core.fileMode", "false"); err != nil {
		t.Fatalf("git config core.fileMode false: %v", err)
	}

	// Flip only the executable bit on tracked scripts/run.sh without modifying file contents.
	scriptPath := filepath.Join(targetRepo, "scripts", "run.sh")
	if err := os.Chmod(scriptPath, 0o755); err != nil {
		t.Fatalf("chmod +x scripts/run.sh: %v", err)
	}

	clean, diffText, err := CheckWorkspaceConsistency(targetRepo, baseSHA, nil)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency: %v", err)
	}
	if clean {
		t.Fatalf("expected clean=false when tracked script executable bit changed under core.fileMode=false")
	}
	if !strings.Contains(diffText, "scripts/run.sh") {
		t.Errorf("expected diffText to mention scripts/run.sh, got:\n%s", diffText)
	}

	// Restoring checkpoint must also restore the file's non-executable mode bit under core.fileMode=false.
	if err := RestoreCheckpointClean(targetRepo, baseSHA); err != nil {
		t.Fatalf("RestoreCheckpointClean: %v", err)
	}
	clean, diffText, err = CheckWorkspaceConsistency(targetRepo, baseSHA, nil)
	if err != nil {
		t.Fatalf("CheckWorkspaceConsistency after restore: %v", err)
	}
	if !clean {
		t.Fatalf("expected clean=true after restore, got diff:\n%s", diffText)
	}
}

func TestExportAndVerifyPatchPreservesWhitespaceUnderApplyWhitespaceFix(t *testing.T) {
	origRepo, baseSHA := initSampleRepo(t)
	taskDir := t.TempDir()
	targetRepo := filepath.Join(taskDir, "repo")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, targetRepo) })

	// Simulate user's global ~/.gitconfig having apply.whitespace = fix.
	globalGitConfig := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalGitConfig, []byte("[apply]\n\twhitespace = fix\n"), 0o644); err != nil {
		t.Fatalf("write fake global gitconfig: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalGitConfig)

	// Commit a Markdown file containing intentional trailing double spaces (hard line breaks).
	mdContent := "# Title\n\nLine one with trailing spaces  \nLine two  \n"
	writeTestFile(t, filepath.Join(targetRepo, "docs", "notes.md"), mdContent, 0o644)
	cpSHA, cpTree, err := CreateCheckpointCommit(targetRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}

	verified, _, detail, err := ExportAndVerifyPatch(targetRepo, baseSHA, cpSHA, taskDir)
	if err != nil {
		t.Fatalf("ExportAndVerifyPatch: %v", err)
	}
	if !verified {
		t.Fatalf("expected verified=true even with apply.whitespace=fix, got false (detail: %s)", detail)
	}
	if !strings.Contains(detail, cpTree) {
		t.Errorf("expected detail to match tree SHA %s, got %q", cpTree, detail)
	}
}

func TestRestoreCheckpointCleanFailsOnLeftoverNestedGitRepo(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	targetRepo := filepath.Join(t.TempDir(), "isolated-repo")
	if err := CreateWorktree(origRepo, baseSHA, targetRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, targetRepo) })

	// Create an untracked nested git repository inside targetRepo, which `git clean -fd` leaves behind.
	nestedRepo := filepath.Join(targetRepo, "nested-subrepo")
	if err := os.MkdirAll(nestedRepo, 0o755); err != nil {
		t.Fatalf("mkdir nested-subrepo: %v", err)
	}
	if _, err := runGitChecked(nestedRepo, "init"); err != nil {
		t.Fatalf("git init nested-subrepo: %v", err)
	}
	writeTestFile(t, filepath.Join(nestedRepo, "README.md"), "nested\n", 0o644)

	err := RestoreCheckpointClean(targetRepo, baseSHA)
	if err == nil {
		t.Fatalf("expected RestoreCheckpointClean to fail when untracked nested git repo remains")
	}
	if !strings.Contains(err.Error(), "nested-subrepo") {
		t.Errorf("expected error to report leftover nested-subrepo diff, got: %v", err)
	}
}

func TestApplyPatchAndCommitGuardsAndSuccess(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	taskDir := t.TempDir()
	wtRepo := filepath.Join(taskDir, "repo")
	if err := CreateWorktree(origRepo, baseSHA, wtRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, wtRepo) })

	writeTestFile(t, filepath.Join(wtRepo, "feature.txt"), "hello world\n", 0o644)
	cpSHA, cpTree, err := CreateCheckpointCommit(wtRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}
	verified, patchPath, detail, err := ExportAndVerifyPatch(wtRepo, baseSHA, cpSHA, taskDir)
	if err != nil || !verified {
		t.Fatalf("ExportAndVerifyPatch: verified=%v detail=%s err=%v", verified, detail, err)
	}

	// Dirty tracked file in origRepo must fail closed without applying patch.
	writeTestFile(t, filepath.Join(origRepo, "README.md"), "dirty edit\n", 0o644)
	if _, _, err := ApplyPatchAndCommit(origRepo, baseSHA, cpTree, patchPath, "feat: add feature"); err == nil {
		t.Fatalf("expected dirty origRepo to be rejected")
	}
	if _, err := os.Stat(filepath.Join(origRepo, "feature.txt")); !os.IsNotExist(err) {
		t.Fatalf("dirty rejection must not leave feature.txt behind")
	}
	if _, err := runGitChecked(origRepo, "checkout", "--", "README.md"); err != nil {
		t.Fatalf("restore README: %v", err)
	}

	// Detached HEAD must fail closed.
	origBranch, err := CurrentBranch(origRepo)
	if err != nil {
		t.Fatalf("CurrentBranch: %v", err)
	}
	if _, err := runGitChecked(origRepo, "checkout", "--detach", baseSHA); err != nil {
		t.Fatalf("detach HEAD: %v", err)
	}
	if _, _, err := ApplyPatchAndCommit(origRepo, baseSHA, cpTree, patchPath, "feat: add feature"); err == nil {
		t.Fatalf("expected detached HEAD to be rejected")
	}
	if _, err := runGitChecked(origRepo, "checkout", origBranch); err != nil {
		t.Fatalf("checkout %s: %v", origBranch, err)
	}

	// Clean origRepo at baseSHA succeeds and verifies tree SHA == checkpointTree.
	branch, commitSHA, err := ApplyPatchAndCommit(origRepo, baseSHA, cpTree, patchPath, "feat: add feature")
	if err != nil {
		t.Fatalf("ApplyPatchAndCommit: %v", err)
	}
	if branch != origBranch {
		t.Errorf("branch = %q, want %q", branch, origBranch)
	}
	headTree, err := RevParse(origRepo, commitSHA+"^{tree}")
	if err != nil || headTree != cpTree {
		t.Errorf("committed tree = %q, want %q (err=%v)", headTree, cpTree, err)
	}
	data, err := os.ReadFile(filepath.Join(origRepo, "feature.txt"))
	if err != nil || string(data) != "hello world\n" {
		t.Errorf("feature.txt = %q (err=%v)", string(data), err)
	}
}

func TestCommitToNewBranchLeavesOrigRepoUntouched(t *testing.T) {
	t.Parallel()
	origRepo, baseSHA := initSampleRepo(t)
	taskDir := t.TempDir()
	wtRepo := filepath.Join(taskDir, "repo")
	if err := CreateWorktree(origRepo, baseSHA, wtRepo); err != nil {
		t.Fatalf("CreateWorktree: %v", err)
	}
	t.Cleanup(func() { _ = RemoveWorktree(origRepo, wtRepo) })

	writeTestFile(t, filepath.Join(wtRepo, "isolated.txt"), "branch only\n", 0o644)
	_, cpTree, err := CreateCheckpointCommit(wtRepo, 1)
	if err != nil {
		t.Fatalf("CreateCheckpointCommit: %v", err)
	}

	// Protected branch names are rejected.
	if _, err := CommitToNewBranch(origRepo, baseSHA, cpTree, "main", "msg"); err == nil {
		t.Fatalf("expected main to be rejected")
	}

	// Dirty origRepo does not block CommitToNewBranch and remains untouched.
	writeTestFile(t, filepath.Join(origRepo, "README.md"), "local wip\n", 0o644)
	commitSHA, err := CommitToNewBranch(origRepo, baseSHA, cpTree, "fuga/task-1", "feat: branch commit")
	if err != nil {
		t.Fatalf("CommitToNewBranch: %v", err)
	}
	refSHA, err := RevParse(origRepo, "refs/heads/fuga/task-1")
	if err != nil || refSHA != commitSHA {
		t.Fatalf("branch ref = %q, want %q (err=%v)", refSHA, commitSHA, err)
	}
	if _, err := os.Stat(filepath.Join(origRepo, "isolated.txt")); !os.IsNotExist(err) {
		t.Fatalf("CommitToNewBranch must not touch origRepo working tree")
	}
	// Existing branch cannot be overwritten.
	if _, err := CommitToNewBranch(origRepo, baseSHA, cpTree, "fuga/task-1", "feat: duplicate"); err == nil {
		t.Fatalf("expected duplicate branch name to fail closed")
	}
}

func TestDiscussionDocumentsUseAuthorizedCommittedBlobs(t *testing.T) {
	repo, _ := initSampleRepo(t)
	for _, name := range []string{"docs/guide.md", "docs/.env", "docs/credentials.json", "docs/key.pem", "docs/secret.txt", ".ket/rules/draft.md"} {
		writeTestFile(t, filepath.Join(repo, name), "committed", 0644)
	}
	if err := os.Symlink("../README.md", filepath.Join(repo, "docs/link")); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitChecked(repo, "add", "-f", "docs", ".ket"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGitChecked(repo, "-c", "user.name=test", "-c", "user.email=test@local", "-c", "commit.gpgsign=false", "commit", "-m", "docs"); err != nil {
		t.Fatal(err)
	}
	sha, err := DiscussionCommit(context.Background(), repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(repo, "docs/guide.md"), "uncommitted", 0644)
	docs, err := DiscussionDocuments(context.Background(), repo, sha, []string{"docs/**", ".ket/rules/**"}, "guide")
	if err != nil || len(docs) != 1 || docs[0].Path != "docs/guide.md" || docs[0].Text != "committed" {
		t.Fatalf("unexpected evidence: %+v %v", docs, err)
	}
}
