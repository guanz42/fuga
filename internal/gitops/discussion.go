package gitops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"fuga/internal/config"
)

type DiscussionDocument struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

func DiscussionCommit(ctx context.Context, repo, ref string) (string, error) {
	if ref == "" || ref == "HEAD" {
		ref = "HEAD"
	} else if !discussionHex(ref) {
		ref = strings.TrimPrefix(ref, "refs/heads/")
		if _, err := discussionGit(ctx, repo, 1024, "check-ref-format", "refs/heads/"+ref); err != nil {
			return "", errors.New("invalid local branch")
		}
		ref = "refs/heads/" + ref
	}
	out, err := discussionGit(ctx, repo, 128, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(string(out)), err
}

func DiscussionDocuments(ctx context.Context, repo, sha string, paths []string, query string) ([]DiscussionDocument, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if !discussionHex(sha) {
		return nil, errors.New("invalid context commit")
	}
	tree, err := discussionGit(ctx, repo, 4<<20, "ls-tree", "-rz", "-l", sha)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		path, oid      string
		size, priority int
	}
	var items []candidate
	words := strings.Fields(strings.ToLower(query))
	words = words[:min(len(words), 128)]
	for _, entry := range strings.Split(string(tree), "\x00") {
		meta, p, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || fields[1] != "blob" || fields[0] != "100644" ||
			!discussionAllowed(p, paths) || !discussionHex(fields[2]) {
			continue
		}
		n, err := strconv.Atoi(fields[3])
		if err != nil || n <= 0 || n > 256<<10 {
			continue
		}
		priority := 0
		if strings.HasPrefix(p, "docs/") || strings.HasPrefix(p, ".ket/") {
			priority = 2
		}
		lower := strings.ToLower(p)
		for _, word := range words {
			if len(word) >= 3 && strings.Contains(lower, word) {
				priority += 3
			}
		}
		items = append(items, candidate{p, fields[2], n, priority})
	}
	slices.SortStableFunc(items, func(a, b candidate) int { return b.priority - a.priority })
	var docs []DiscussionDocument
	left := 64 << 10
	for _, item := range items[:min(len(items), 128)] {
		if left == 0 {
			break
		}
		data, err := discussionGit(ctx, repo, item.size, "cat-file", "blob", item.oid)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(data) || bytes.ContainsRune(data, 0) {
			continue
		}
		if strings.HasPrefix(item.path, ".ket/rules/") || strings.HasPrefix(item.path, ".ket/decisions/") {
			head, _, ok := strings.Cut(strings.TrimPrefix(string(data), "---\n"), "\n---")
			if !ok || !slices.Contains(strings.Split(head, "\n"), "status: active") {
				continue
			}
		}
		limit := min(left, 16<<10)
		if len(data) > limit {
			n := bytes.LastIndexByte(data[:limit], '\n')
			if n < 0 {
				continue
			}
			data = data[:n]
		}
		left -= len(data)
		docs = append(docs, DiscussionDocument{Path: item.path, Text: string(data)})
		if len(docs) == 32 {
			break
		}
	}
	return docs, nil
}

func discussionAllowed(p string, paths []string) bool {
	if !config.ValidDiscussionPath(p) {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(p), "/") {
		if part == ".git" || part == ".ssh" || part == ".aws" || part == ".fuga.json" ||
			strings.HasPrefix(part, ".env") || strings.Contains(part, "secret") ||
			strings.Contains(part, "credential") || strings.HasPrefix(part, "id_rsa") ||
			strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") ||
			strings.HasSuffix(part, ".p12") || strings.HasSuffix(part, ".pfx") ||
			strings.HasPrefix(part, ".") && part != ".ket" {
			return false
		}
	}
	for _, rule := range paths {
		base, subtree := strings.CutSuffix(rule, "/**")
		if p == base || subtree && strings.HasPrefix(p, base+"/") {
			return true
		}
	}
	return false
}

func discussionHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

func discussionGit(ctx context.Context, repo string, limit int, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = repo
	cmd.Env = append(gitEnv(), "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, int64(limit+1)))
	if len(data) > limit || readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, errors.New("discussion git output exceeded limit or could not be read")
	}
	return data, cmd.Wait()
}

// DetectDefaultTestCmd inspects top-level project manifest files at sha (or HEAD when empty)
// and returns a safe suggested verification command when a repository has no default_test_cmd.
func DetectDefaultTestCmd(ctx context.Context, repo, sha string) string {
	target := strings.TrimSpace(sha)
	if target == "" {
		target = "HEAD"
	} else if !discussionHex(target) && target != "HEAD" {
		resolved, err := DiscussionCommit(ctx, repo, target)
		if err != nil {
			return ""
		}
		target = resolved
	}
	out, err := discussionGit(ctx, repo, 64<<10, "ls-tree", "--name-only", target)
	if err != nil {
		return ""
	}
	names := map[string]bool{}
	for _, name := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if n := strings.TrimSpace(name); n != "" {
			names[n] = true
		}
	}
	switch {
	case names["go.mod"]:
		return "go test ./..."
	case names["Cargo.toml"]:
		return "cargo test"
	case names["package.json"]:
		return "npm test"
	case names["pyproject.toml"], names["pytest.ini"]:
		return "pytest"
	default:
		return ""
	}
}
