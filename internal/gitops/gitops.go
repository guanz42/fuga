package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// gitEnv returns os.Environ() with ambient GIT_* repository-override variables stripped,
// so isolated repo commands are never hijacked by caller environment variables.
func gitEnv() []string {
	blocked := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_INDEX_FILE":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_COMMON_DIR":                   true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			if blocked[kv[:idx]] {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

func runGit(dir string, args ...string) ([]byte, []byte, error) {
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-c", "core.hooksPath=/dev/null")
	fullArgs = append(fullArgs, args...)
	cmd := exec.Command("git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = gitEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func runGitChecked(dir string, args ...string) (string, error) {
	stdout, stderr, err := runGit(dir, args...)
	if err != nil {
		return "", fmt.Errorf("git %s: %w (stderr: %s)", strings.Join(args, " "), err, strings.TrimSpace(string(stderr)))
	}
	return strings.TrimSpace(string(stdout)), nil
}

// RevParse resolves a git revision in repo to its full SHA.
func RevParse(repo, rev string) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(rev) == "" {
		return "", errors.New("repo and rev must not be empty")
	}
	return runGitChecked(repo, "rev-parse", "--verify", rev)
}

// DiffRange returns the git diff between baseSHA and targetSHA inside repo.
func DiffRange(repo, baseSHA, targetSHA string) (string, error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(targetSHA) == "" {
		return "", errors.New("repo, baseSHA, and targetSHA must not be empty")
	}
	out, stderr, err := runGit(repo, "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false", "diff", "--no-ext-diff", baseSHA+".."+targetSHA)
	if err != nil {
		return "", fmt.Errorf("git diff %s..%s: %w (stderr: %s)", baseSHA, targetSHA, err, strings.TrimSpace(string(stderr)))
	}
	return string(out), nil
}

// DiffWorkingTree captures current HEAD, porcelain status, unstaged diff, and staged diff for diagnostics/isolation.
func DiffWorkingTree(repo string) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return "", errors.New("repo must not be empty")
	}
	var sb strings.Builder
	if head, err := runGitChecked(repo, "rev-parse", "HEAD"); err == nil {
		fmt.Fprintf(&sb, "HEAD: %s\n", head)
	}
	if status, _, err := runGit(repo, "-c", "core.fileMode=true", "status", "--porcelain=v1", "--untracked-files=all"); err == nil && len(status) > 0 {
		sb.WriteString("--- status ---\n")
		sb.Write(status)
	}
	if unstaged, _, err := runGit(repo, "-c", "core.fileMode=true", "diff"); err == nil && len(unstaged) > 0 {
		sb.WriteString("--- unstaged diff ---\n")
		sb.Write(unstaged)
	}
	if staged, _, err := runGit(repo, "-c", "core.fileMode=true", "diff", "--cached"); err == nil && len(staged) > 0 {
		sb.WriteString("--- staged diff ---\n")
		sb.Write(staged)
	}
	return sb.String(), nil
}

// WorkspaceSnapshot returns a deterministic fingerprint of HEAD, tracked/staged diffs, and untracked files
// (excluding whitelisted untracked build globs) so read-only design review can detect any new repo mutation
// without clobbering pre-existing uncommitted manual edits.
func WorkspaceSnapshot(repo string, ignoreGlobs []string) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return "", errors.New("repo must not be empty")
	}
	head, err := runGitChecked(repo, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read HEAD: %w", err)
	}
	rawStatus, stderr, statusErr := runGit(repo, "-c", "core.fileMode=true", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if statusErr != nil {
		return "", fmt.Errorf("git status: %w (stderr: %s)", statusErr, strings.TrimSpace(string(stderr)))
	}
	var sb strings.Builder
	sb.WriteString("HEAD=")
	sb.WriteString(head)
	sb.WriteByte('\n')

	tokens := bytes.Split(rawStatus, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 || tok[2] != ' ' {
			continue
		}
		xy := string(tok[:2])
		relPath := string(tok[3:])
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if i+1 < len(tokens) {
				i++
			}
		}
		if xy == "??" && matchesAnyIgnoreGlob(relPath, ignoreGlobs) {
			continue
		}
		sb.WriteString(xy)
		sb.WriteByte(' ')
		sb.WriteString(relPath)
		if info, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(relPath))); err == nil && info.Mode().IsRegular() {
			if data, rerr := os.ReadFile(filepath.Join(repo, filepath.FromSlash(relPath))); rerr == nil {
				fmt.Fprintf(&sb, " mode=%o len=%d", info.Mode().Perm(), len(data))
				sb.WriteByte(' ')
				sb.Write(data)
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}

// CreateWorktree creates a detached git worktree at targetRepo anchored to baseSHA in origRepo.
// It shares origRepo's object store without touching origRepo's working tree, index, or branches.
func CreateWorktree(origRepo, baseSHA, targetRepo string) error {
	if strings.TrimSpace(origRepo) == "" {
		return errors.New("origRepo must not be empty")
	}
	if strings.TrimSpace(baseSHA) == "" {
		return errors.New("baseSHA must not be empty")
	}
	if strings.TrimSpace(targetRepo) == "" {
		return errors.New("targetRepo must not be empty")
	}
	if _, err := os.Stat(targetRepo); err == nil {
		return fmt.Errorf("targetRepo %q already exists", targetRepo)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat targetRepo %q: %w", targetRepo, err)
	}

	if err := os.MkdirAll(filepath.Dir(targetRepo), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %q: %w", targetRepo, err)
	}

	resolvedBase, err := runGitChecked(origRepo, "rev-parse", "--verify", baseSHA+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve baseSHA %q: %w", baseSHA, err)
	}

	if _, err := runGitChecked(origRepo, "worktree", "add", "--detach", targetRepo, resolvedBase); err != nil {
		_ = RemoveWorktree(origRepo, targetRepo)
		return fmt.Errorf("create detached worktree: %w", err)
	}

	cleanupOnErr := func(err error) error {
		_ = RemoveWorktree(origRepo, targetRepo)
		return err
	}

	gotHead, err := runGitChecked(targetRepo, "rev-parse", "HEAD")
	if err != nil {
		return cleanupOnErr(fmt.Errorf("verify worktree HEAD: %w", err))
	}
	if gotHead != resolvedBase {
		return cleanupOnErr(fmt.Errorf("worktree HEAD %s does not match baseSHA %s", gotHead, resolvedBase))
	}

	gitDir, err := runGitChecked(targetRepo, "rev-parse", "--git-dir")
	if err != nil {
		return cleanupOnErr(fmt.Errorf("verify worktree git-dir: %w", err))
	}
	commonDir, err := runGitChecked(targetRepo, "rev-parse", "--git-common-dir")
	if err != nil {
		return cleanupOnErr(fmt.Errorf("verify worktree git-common-dir: %w", err))
	}
	if filepath.Clean(gitDir) == filepath.Clean(commonDir) {
		return cleanupOnErr(fmt.Errorf("expected linked worktree at %q, got standalone git-dir %q", targetRepo, gitDir))
	}

	return nil
}

// RemoveWorktree unregisters and deletes a linked worktree created by CreateWorktree.
// If origRepo is missing or targetRepo is a legacy standalone clone, it falls back to removing
// targetRepo and pruning stale worktree metadata so cleanup remains idempotent.
func RemoveWorktree(origRepo, targetRepo string) error {
	if strings.TrimSpace(targetRepo) == "" {
		return nil
	}
	if strings.TrimSpace(origRepo) != "" {
		if _, err := os.Stat(origRepo); err == nil {
			if _, err := runGitChecked(origRepo, "worktree", "remove", "--force", targetRepo); err == nil {
				return nil
			}
			rmErr := os.RemoveAll(targetRepo)
			_, _, _ = runGit(origRepo, "worktree", "prune")
			return rmErr
		}
	}
	return os.RemoveAll(targetRepo)
}

// CreateCheckpointCommit stages all working tree changes in repo and, if there are staged changes,
// creates a local checkpoint commit "fuga-checkpoint: v<version>". Returns HEAD commit SHA and tree SHA.
func CreateCheckpointCommit(repo string, version int) (sha, treeSHA string, err error) {
	if strings.TrimSpace(repo) == "" {
		return "", "", errors.New("repo must not be empty")
	}
	if version < 1 {
		return "", "", fmt.Errorf("version must be >= 1, got %d", version)
	}

	if _, err := runGitChecked(repo, "-c", "core.fileMode=true", "add", "-A"); err != nil {
		return "", "", fmt.Errorf("stage changes for checkpoint: %w", err)
	}

	_, stderr, diffErr := runGit(repo, "-c", "core.fileMode=true", "diff", "--cached", "--quiet")
	if diffErr != nil {
		var exitErr *exec.ExitError
		if errors.As(diffErr, &exitErr) && exitErr.ExitCode() == 1 {
			msg := fmt.Sprintf("fuga-checkpoint: v%d", version)
			if _, err := runGitChecked(
				repo,
				"-c", "user.name=Fuga",
				"-c", "user.email=fuga@local",
				"-c", "commit.gpgsign=false",
				"commit", "-m", msg,
			); err != nil {
				return "", "", fmt.Errorf("create checkpoint commit: %w", err)
			}
		} else {
			return "", "", fmt.Errorf("check staged diff: %w (stderr: %s)", diffErr, strings.TrimSpace(string(stderr)))
		}
	}

	sha, err = runGitChecked(repo, "rev-parse", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("read checkpoint HEAD: %w", err)
	}
	treeSHA, err = runGitChecked(repo, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return "", "", fmt.Errorf("read checkpoint tree SHA: %w", err)
	}
	return sha, treeSHA, nil
}

// CheckWorkspaceConsistency verifies that repo HEAD equals expectedSHA and that no tracked files,
// index entries, or non-whitelisted untracked files have changed.
//
// Security/correctness invariant: ignoreGlobs ONLY exempts untracked ("??") entries.
// Any tracked file modification, deletion, rename, mode change, or staged index change ALWAYS
// returns clean=false even if its path matches ignoreGlobs (e.g. tracked files under dist/*).
func CheckWorkspaceConsistency(repo, expectedSHA string, ignoreGlobs []string) (clean bool, diffText string, err error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(expectedSHA) == "" {
		return false, "", errors.New("repo and expectedSHA must not be empty")
	}

	headSHA, err := runGitChecked(repo, "rev-parse", "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("check HEAD: %w", err)
	}
	if headSHA != expectedSHA {
		var sb strings.Builder
		fmt.Fprintf(&sb, "HEAD mismatch: got %s, expected %s\n", headSHA, expectedSHA)
		if d, _, derr := runGit(repo, "diff", "--stat", expectedSHA, headSHA); derr == nil && len(d) > 0 {
			sb.Write(d)
		}
		return false, sb.String(), nil
	}

	rawStatus, stderr, statusErr := runGit(repo, "-c", "core.fileMode=true", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if statusErr != nil {
		return false, "", fmt.Errorf("git status: %w (stderr: %s)", statusErr, strings.TrimSpace(string(stderr)))
	}

	var violations []string
	seenPaths := make(map[string]bool)
	tokens := bytes.Split(rawStatus, []byte{0})
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) == 0 {
			continue
		}
		if len(tok) < 4 || tok[2] != ' ' {
			return false, "", fmt.Errorf("unexpected git status porcelain entry: %q", string(tok))
		}
		xy := string(tok[:2])
		relPath := string(tok[3:])
		display := fmt.Sprintf("%s %s", xy, relPath)

		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			if i+1 < len(tokens) {
				origPath := string(tokens[i+1])
				i++
				display = fmt.Sprintf("%s %s -> %s", xy, origPath, relPath)
			}
		}

		if xy == "??" {
			if matchesAnyIgnoreGlob(relPath, ignoreGlobs) {
				continue
			}
			violations = append(violations, display)
			seenPaths[relPath] = true
			continue
		}

		// Non-"??" means tracked file or index change: zero exemption!
		violations = append(violations, display)
		seenPaths[relPath] = true
	}

	// Explicitly verify tracked regular files' executable mode bits against expectedSHA's tree,
	// so mode flips (100644 <-> 100755) are always caught even when core.fileMode=false or index stat cache is stale.
	modeViolations, err := checkTrackedExecutableBits(repo, expectedSHA, seenPaths)
	if err != nil {
		return false, "", err
	}
	violations = append(violations, modeViolations...)

	if len(violations) == 0 {
		return true, "", nil
	}

	var sb strings.Builder
	sb.WriteString("workspace consistency violations:\n")
	for _, v := range violations {
		sb.WriteString("  ")
		sb.WriteString(v)
		sb.WriteByte('\n')
	}
	if unstaged, _, uerr := runGit(repo, "-c", "core.fileMode=true", "diff"); uerr == nil && len(unstaged) > 0 {
		sb.WriteString("\n--- unstaged diff ---\n")
		sb.Write(unstaged)
	}
	if staged, _, serr := runGit(repo, "-c", "core.fileMode=true", "diff", "--cached"); serr == nil && len(staged) > 0 {
		sb.WriteString("\n--- staged diff ---\n")
		sb.Write(staged)
	}
	return false, sb.String(), nil
}

func checkTrackedExecutableBits(repo, expectedSHA string, alreadyReported map[string]bool) ([]string, error) {
	rawTree, stderr, err := runGit(repo, "ls-tree", "-r", "-z", expectedSHA)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s: %w (stderr: %s)", expectedSHA, err, strings.TrimSpace(string(stderr)))
	}

	var violations []string
	entries := bytes.Split(rawTree, []byte{0})
	for _, entry := range entries {
		if len(entry) == 0 {
			continue
		}
		tabIdx := bytes.IndexByte(entry, '\t')
		if tabIdx <= 0 || tabIdx+1 >= len(entry) {
			continue
		}
		meta := strings.Fields(string(entry[:tabIdx]))
		if len(meta) < 2 {
			continue
		}
		mode, objType := meta[0], meta[1]
		if objType != "blob" || (mode != "100644" && mode != "100755") {
			continue
		}
		relPath := string(entry[tabIdx+1:])
		if alreadyReported[relPath] {
			continue
		}
		info, statErr := os.Lstat(filepath.Join(repo, filepath.FromSlash(relPath)))
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		wantExec := mode == "100755"
		gotExec := (info.Mode().Perm() & 0o100) != 0
		if wantExec != gotExec {
			gotMode := "100644"
			if gotExec {
				gotMode = "100755"
			}
			violations = append(violations, fmt.Sprintf(" M %s (mode changed: expected %s, got %s)", relPath, mode, gotMode))
		}
	}
	return violations, nil
}

// matchesAnyIgnoreGlob checks whether an untracked relative path matches any build-artifact glob.
func matchesAnyIgnoreGlob(relPath string, globs []string) bool {
	p := path.Clean(filepath.ToSlash(relPath))
	for _, raw := range globs {
		pattern := strings.TrimSpace(filepath.ToSlash(raw))
		if pattern == "" {
			continue
		}
		if matchGlobPattern(p, pattern) {
			return true
		}
	}
	return false
}

func matchGlobPattern(relPath, pattern string) bool {
	// Direct full-path match.
	if ok, err := path.Match(pattern, relPath); err == nil && ok {
		return true
	}

	// Basename match for slash-less patterns like "*.pyc".
	if !strings.Contains(pattern, "/") {
		if ok, err := path.Match(pattern, path.Base(relPath)); err == nil && ok {
			return true
		}
		return false
	}

	// Directory wildcard patterns like "dist/*", "__pycache__/*", "node_modules/*", "build/**".
	for _, suffix := range []string{"/*", "/**", "/"} {
		if strings.HasSuffix(pattern, suffix) {
			dir := strings.TrimSuffix(pattern, suffix)
			dir = strings.TrimPrefix(dir, "**/")
			if dir == "" {
				continue
			}
			if strings.HasPrefix(relPath, dir+"/") {
				return true
			}
			// Match nested directory segment for single-component dir patterns like "__pycache__/*".
			if !strings.Contains(dir, "/") && strings.Contains("/"+relPath, "/"+dir+"/") {
				return true
			}
		}
	}

	// Handle leading "**/" patterns (e.g., "**/*.log").
	if strings.HasPrefix(pattern, "**/") {
		sub := strings.TrimPrefix(pattern, "**/")
		if matchGlobPattern(relPath, sub) {
			return true
		}
		parts := strings.Split(relPath, "/")
		for i := 1; i < len(parts); i++ {
			if matchGlobPattern(strings.Join(parts[i:], "/"), sub) {
				return true
			}
		}
	}

	return false
}

// RestoreCheckpointClean resets repo to checkpointSHA and removes all untracked files/directories.
func RestoreCheckpointClean(repo, checkpointSHA string) error {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(checkpointSHA) == "" {
		return errors.New("repo and checkpointSHA must not be empty")
	}
	resolved, err := runGitChecked(repo, "rev-parse", "--verify", checkpointSHA+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve checkpointSHA %q: %w", checkpointSHA, err)
	}
	if _, err := runGitChecked(repo, "-c", "core.fileMode=true", "reset", "--hard", resolved); err != nil {
		return fmt.Errorf("git reset --hard %s: %w", resolved, err)
	}
	if _, err := runGitChecked(repo, "clean", "-fd"); err != nil {
		return fmt.Errorf("git clean -fd: %w", err)
	}
	head, err := runGitChecked(repo, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("verify restored HEAD: %w", err)
	}
	if head != resolved {
		return fmt.Errorf("restored HEAD %s does not match expected %s", head, resolved)
	}
	clean, diffText, err := CheckWorkspaceConsistency(repo, resolved, nil)
	if err != nil {
		return fmt.Errorf("verify restored workspace: %w", err)
	}
	if !clean {
		return fmt.Errorf("workspace still dirty after restore to %s:\n%s", resolved, diffText)
	}
	return nil
}

// ChangeSummary returns an offline summary of changed files and modes between two commits.
func ChangeSummary(repo, baseSHA, checkpointSHA string) (string, error) {
	return runGitChecked(
		repo,
		"diff",
		"--no-ext-diff",
		"--stat",
		"--summary",
		baseSHA+".."+checkpointSHA,
		"--",
	)
}

// ExportAndVerifyPatch generates candidate.patch (git diff --binary baseSHA..checkpointSHA)
// inside taskDir and verifies complete reconstruction in an isolated verify-tmp/ checkout
// by applying with `git apply --index` and comparing `git write-tree` to checkpointSHA^{tree}.
func ExportAndVerifyPatch(repo, baseSHA, checkpointSHA, taskDir string) (verified bool, patchPath, detail string, err error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(checkpointSHA) == "" || strings.TrimSpace(taskDir) == "" {
		return false, "", "", errors.New("repo, baseSHA, checkpointSHA, and taskDir must not be empty")
	}
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return false, "", "", fmt.Errorf("create taskDir %q: %w", taskDir, err)
	}

	resolvedBase, err := runGitChecked(repo, "rev-parse", "--verify", baseSHA+"^{commit}")
	if err != nil {
		return false, "", "", fmt.Errorf("resolve baseSHA %q: %w", baseSHA, err)
	}
	resolvedCheckpoint, err := runGitChecked(repo, "rev-parse", "--verify", checkpointSHA+"^{commit}")
	if err != nil {
		return false, "", "", fmt.Errorf("resolve checkpointSHA %q: %w", checkpointSHA, err)
	}

	patchBytes, stderr, diffErr := runGit(
		repo,
		"-c", "diff.noprefix=false",
		"-c", "diff.mnemonicPrefix=false",
		"diff", "--no-ext-diff", "--binary",
		resolvedBase+".."+resolvedCheckpoint,
	)
	if diffErr != nil {
		return false, "", "", fmt.Errorf("export patch diff: %w (stderr: %s)", diffErr, strings.TrimSpace(string(stderr)))
	}

	// Publish only after the independently reconstructed tree matches.
	pendingPath := filepath.Join(taskDir, "candidate.patch.pending")
	defer os.Remove(pendingPath)
	if err := writeFileAtomic(pendingPath, patchBytes, 0o644); err != nil {
		return false, "", "", fmt.Errorf("write pending patch: %w", err)
	}

	verified, detail, err = VerifyPatch(repo, resolvedBase, resolvedCheckpoint, pendingPath, taskDir)
	if err != nil || !verified {
		return false, "", detail, err
	}
	patchPath = filepath.Join(taskDir, "candidate.patch")
	if err := os.Rename(pendingPath, patchPath); err != nil {
		return false, "", "", fmt.Errorf("publish verified patch: %w", err)
	}
	return true, patchPath, detail, nil
}

// VerifyPatch applies patchPath onto a fresh clean checkout of baseSHA inside <taskDir>/verify-tmp/
// using `git apply --index` and verifies that `git write-tree` equals checkpointSHA^{tree}.
// The temporary verify-tmp/ directory is always removed before returning.
func VerifyPatch(repo, baseSHA, checkpointSHA, patchPath, taskDir string) (verified bool, detail string, err error) {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(checkpointSHA) == "" || strings.TrimSpace(patchPath) == "" || strings.TrimSpace(taskDir) == "" {
		return false, "", errors.New("repo, baseSHA, checkpointSHA, patchPath, and taskDir must not be empty")
	}

	resolvedBase, err := runGitChecked(repo, "rev-parse", "--verify", baseSHA+"^{commit}")
	if err != nil {
		return false, "", fmt.Errorf("resolve baseSHA %q: %w", baseSHA, err)
	}
	expectedTree, err := runGitChecked(repo, "rev-parse", "--verify", checkpointSHA+"^{tree}")
	if err != nil {
		return false, "", fmt.Errorf("resolve checkpoint tree %q: %w", checkpointSHA, err)
	}

	absPatchPath, err := filepath.Abs(patchPath)
	if err != nil {
		return false, "", fmt.Errorf("resolve patch path %q: %w", patchPath, err)
	}
	patchBytes, err := os.ReadFile(absPatchPath)
	if err != nil {
		return false, "", fmt.Errorf("read patch %q: %w", absPatchPath, err)
	}

	verifyDir := filepath.Join(taskDir, "verify-tmp")
	if _, err := os.Lstat(verifyDir); err == nil {
		if err := RemoveWorktree(repo, verifyDir); err != nil {
			return false, "", fmt.Errorf("clean stale verify-tmp: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, "", fmt.Errorf("stat verify-tmp: %w", err)
	}
	defer func() {
		_ = RemoveWorktree(repo, verifyDir)
	}()

	if err := CreateWorktree(repo, resolvedBase, verifyDir); err != nil {
		return false, "", fmt.Errorf("prepare verify-tmp: %w", err)
	}

	if len(patchBytes) > 0 {
		_, stderr, applyErr := runGit(verifyDir, "-c", "apply.whitespace=nowarn", "apply", "--index", "--whitespace=nowarn", absPatchPath)
		if applyErr != nil {
			msg := strings.TrimSpace(string(stderr))
			if msg == "" {
				msg = applyErr.Error()
			}
			return false, fmt.Sprintf("git apply --index failed: %s", msg), nil
		}
	}

	rebuiltTree, err := runGitChecked(verifyDir, "write-tree")
	if err != nil {
		return false, "", fmt.Errorf("git write-tree in verify-tmp: %w", err)
	}
	if rebuiltTree != expectedTree {
		return false, fmt.Sprintf("tree SHA mismatch: rebuilt=%s expected=%s", rebuiltTree, expectedTree), nil
	}
	return true, fmt.Sprintf("tree SHA matched: %s", rebuiltTree), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
