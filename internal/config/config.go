package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ProviderConfig configures an agent CLI backend for a role.
type ProviderConfig struct {
	CLI             string `json:"cli"`
	Model           string `json:"model"`
	Sandbox         string `json:"sandbox,omitempty"`
	DisallowedTools string `json:"disallowed_tools,omitempty"`
}

// Config holds merged Fuga settings from defaults, ~/.fuga/config.json, and <repo>/.fuga.json.
type Config struct {
	RunsRoot          string         `json:"runs_root"`
	MaxRevisions      int            `json:"max_revisions"`
	MaxAgentCalls     int            `json:"max_agent_calls"`
	StageTimeoutSec   int            `json:"stage_timeout_sec"`
	IgnoreBuildGlobs  []string       `json:"ignore_build_globs"`
	DefaultTestCmd    string         `json:"default_test_cmd"`
	TestEvidenceRegex string         `json:"test_evidence_regex"`
	DevProvider       ProviderConfig `json:"dev_provider"`
	ReviewProvider    ProviderConfig `json:"review_provider"`
}

// Default returns the built-in default configuration matching docs/IMPLEMENTATION.md §2.1.
func Default() Config {
	return Config{
		RunsRoot:        "~/.fuga/runs",
		MaxRevisions:    2,
		MaxAgentCalls:   16,
		StageTimeoutSec: 600,
		IgnoreBuildGlobs: []string{
			"*.pyc",
			"__pycache__/*",
			".pytest_cache/*",
			"node_modules/*",
			"dist/*",
			"build/*",
		},
		DefaultTestCmd:    "",
		TestEvidenceRegex: "",
		DevProvider: ProviderConfig{
			CLI:     "codex",
			Model:   "",
			Sandbox: "workspace-write",
		},
		ReviewProvider: ProviderConfig{
			CLI:             "claude",
			Model:           "",
			DisallowedTools: "Edit,Write,Bash",
		},
	}
}

// Load merges default configuration, ~/.fuga/config.json, and <origRepo>/.fuga.json,
// resolves and validates RunsRoot, and validates all numeric and regex bounds.
func Load(origRepo string) (Config, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("resolve user home directory: %w", err)
	}
	globalPath := filepath.Join(homeDir, ".fuga", "config.json")
	return loadFromPaths(homeDir, globalPath, origRepo)
}

func loadFromPaths(homeDir, globalConfigPath, origRepo string) (Config, error) {
	cfg := Default()

	if globalConfigPath != "" {
		if err := mergeJSONFile(&cfg, globalConfigPath); err != nil {
			return Config{}, err
		}
	}

	if origRepo != "" {
		projectPath := filepath.Join(origRepo, ".fuga.json")
		if err := mergeJSONFile(&cfg, projectPath); err != nil {
			return Config{}, err
		}
	}

	resolvedRunsRoot, err := expandAndResolveRunsRoot(cfg.RunsRoot, homeDir, origRepo)
	if err != nil {
		return Config{}, err
	}
	cfg.RunsRoot = resolvedRunsRoot

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func mergeJSONFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("parse config %s: file is empty", path)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("parse config %s: unexpected trailing content", path)
	}
	return nil
}

// Validate checks bounds and invariants on a Config.
func (c Config) Validate() error {
	if c.MaxRevisions < 0 || c.MaxRevisions > 2 {
		return fmt.Errorf("invalid max_revisions %d: must be 0, 1, or 2", c.MaxRevisions)
	}
	if c.MaxAgentCalls <= 0 {
		return fmt.Errorf("invalid max_agent_calls %d: must be a positive integer", c.MaxAgentCalls)
	}
	if c.StageTimeoutSec <= 0 {
		return fmt.Errorf("invalid stage_timeout_sec %d: must be a positive integer", c.StageTimeoutSec)
	}
	if strings.TrimSpace(c.DevProvider.CLI) == "" {
		return errors.New("invalid dev_provider.cli: must not be empty")
	}
	if strings.TrimSpace(c.ReviewProvider.CLI) == "" {
		return errors.New("invalid review_provider.cli: must not be empty")
	}
	if c.TestEvidenceRegex != "" {
		if _, err := regexp.Compile(c.TestEvidenceRegex); err != nil {
			return fmt.Errorf("invalid test_evidence_regex %q: %w", c.TestEvidenceRegex, err)
		}
	}
	return nil
}

// ValidateRunsRoot expands and validates runsRoot against forbidden paths
// (/tmp, /private/tmp, $TMPDIR, os.TempDir(), and origRepo) and returns its canonical path.
func ValidateRunsRoot(runsRoot, origRepo string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return expandAndResolveRunsRoot(runsRoot, homeDir, origRepo)
}

func expandAndResolveRunsRoot(runsRoot, homeDir, origRepo string) (string, error) {
	trimmed := strings.TrimSpace(runsRoot)
	if trimmed == "" {
		return "", errors.New("invalid runs_root: must not be empty")
	}

	expanded, err := expandTilde(trimmed, homeDir)
	if err != nil {
		return "", fmt.Errorf("expand runs_root %q: %w", runsRoot, err)
	}

	resolvedRuns, err := resolvePathAllowMissing(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve runs_root %q: %w", runsRoot, err)
	}

	if resolvedRuns == string(filepath.Separator) {
		return "", fmt.Errorf("invalid runs_root %q: cannot be filesystem root", runsRoot)
	}

	// Build forbidden temporary roots.
	type forbiddenRoot struct {
		label string
		path  string
	}
	var forbidden []forbiddenRoot
	for _, raw := range []struct{ label, path string }{
		{"/tmp", "/tmp"},
		{"/private/tmp", "/private/tmp"},
	} {
		if r, rerr := resolvePathAllowMissing(raw.path); rerr == nil {
			forbidden = append(forbidden, forbiddenRoot{label: raw.label, path: r})
		}
	}
	if tmpEnv := strings.TrimSpace(os.Getenv("TMPDIR")); tmpEnv != "" {
		if r, rerr := resolvePathAllowMissing(tmpEnv); rerr == nil {
			forbidden = append(forbidden, forbiddenRoot{label: "$TMPDIR", path: r})
		}
	}
	if osTmp := strings.TrimSpace(os.TempDir()); osTmp != "" {
		if r, rerr := resolvePathAllowMissing(osTmp); rerr == nil {
			forbidden = append(forbidden, forbiddenRoot{label: "os.TempDir()", path: r})
		}
	}

	for _, f := range forbidden {
		if isSameOrWithin(resolvedRuns, f.path) {
			return "", fmt.Errorf("unsafe runs_root %q (resolved %q): must not be inside %s (%q)", runsRoot, resolvedRuns, f.label, f.path)
		}
	}

	if strings.TrimSpace(origRepo) != "" {
		expandedRepo, err := expandTilde(strings.TrimSpace(origRepo), homeDir)
		if err != nil {
			return "", fmt.Errorf("expand orig_repo %q: %w", origRepo, err)
		}
		resolvedRepo, err := resolvePathAllowMissing(expandedRepo)
		if err != nil {
			return "", fmt.Errorf("resolve orig_repo %q: %w", origRepo, err)
		}
		if isSameOrWithin(resolvedRuns, resolvedRepo) {
			return "", fmt.Errorf("unsafe runs_root %q (resolved %q): must not be inside original repository %q", runsRoot, resolvedRuns, resolvedRepo)
		}
	}

	return resolvedRuns, nil
}

func expandTilde(p, homeDir string) (string, error) {
	if p == "~" {
		if homeDir == "" {
			return "", errors.New("home directory is empty")
		}
		return homeDir, nil
	}
	if strings.HasPrefix(p, "~/") {
		if homeDir == "" {
			return "", errors.New("home directory is empty")
		}
		return filepath.Join(homeDir, p[2:]), nil
	}
	return p, nil
}

// resolvePathAllowMissing converts p to an absolute path and resolves symlinks for the
// deepest existing ancestor, then re-appends any non-existent trailing path components.
func resolvePathAllowMissing(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	var tail []string
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached filesystem root without EvalSymlinks succeeding.
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSameOrWithin(candidate, base string) bool {
	if rel, err := filepath.Rel(base, candidate); err == nil {
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}

	// Compare existing ancestors via os.SameFile so case-insensitive filesystems (e.g. macOS APFS),
	// bind mounts, or alias paths (e.g. REPO vs repo, /TMP vs /tmp) are caught even when trailing
	// subdirectories of candidate do not exist yet.
	baseInfo, err := os.Stat(base)
	if err != nil {
		return false
	}
	cur := filepath.Clean(candidate)
	for {
		if curInfo, statErr := os.Stat(cur); statErr == nil {
			if os.SameFile(curInfo, baseInfo) {
				return true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}
