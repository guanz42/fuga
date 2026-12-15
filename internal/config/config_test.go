package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setupSafeEnv creates an isolated sandbox directory outside $TMPDIR so default ~/.fuga/runs is valid.
func setupSafeEnv(t *testing.T) (homeDir, repoDir, tmpDir string) {
	t.Helper()
	// Create base dir via os.MkdirTemp in current temp, then point TMPDIR to a dedicated subdir
	// so homeDir/repoDir are NOT inside $TMPDIR or /tmp.
	// Note: on macOS t.TempDir() is under /var/folders/.../T/ (not /tmp), so redirecting TMPDIR
	// cleanly separates $TMPDIR from homeDir/repoDir.
	base := t.TempDir()
	homeDir = filepath.Join(base, "home")
	repoDir = filepath.Join(base, "repo")
	tmpDir = filepath.Join(base, "tmpdir")
	for _, d := range []string{homeDir, repoDir, tmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("TMPDIR", tmpDir)
	return homeDir, repoDir, tmpDir
}

func TestLoadDefaults(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)

	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	wantRuns, err := resolvePathAllowMissing(filepath.Join(homeDir, ".fuga", "runs"))
	if err != nil {
		t.Fatalf("resolve expected runs root: %v", err)
	}
	if cfg.RunsRoot != wantRuns {
		t.Errorf("RunsRoot = %q, want %q", cfg.RunsRoot, wantRuns)
	}
	if cfg.MaxRevisions != 2 {
		t.Errorf("MaxRevisions = %d, want 2", cfg.MaxRevisions)
	}
	if cfg.MaxAgentCalls != 16 {
		t.Errorf("MaxAgentCalls = %d, want 16", cfg.MaxAgentCalls)
	}
	if cfg.StageTimeoutSec != 600 {
		t.Errorf("StageTimeoutSec = %d, want 600", cfg.StageTimeoutSec)
	}
	if cfg.DevProvider.CLI != "codex" || cfg.DevProvider.Sandbox != "workspace-write" {
		t.Errorf("unexpected DevProvider: %+v", cfg.DevProvider)
	}
	if cfg.ReviewProvider.CLI != "claude" || cfg.ReviewProvider.DisallowedTools != "Edit,Write,Bash" {
		t.Errorf("unexpected ReviewProvider: %+v", cfg.ReviewProvider)
	}
	if len(cfg.IgnoreBuildGlobs) == 0 {
		t.Errorf("expected default IgnoreBuildGlobs to be populated")
	}
}

func TestLoadMergeGlobalAndProject(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)

	globalDir := filepath.Join(homeDir, ".fuga")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatalf("mkdir globalDir: %v", err)
	}
	globalJSON := `{
  "max_revisions": 1,
  "max_agent_calls": 20,
  "default_test_cmd": "go test ./...",
  "dev_provider": {
    "model": "gpt-5-codex"
  }
}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(globalJSON), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}

	customRuns := filepath.Join(homeDir, "custom-runs")
	projectJSON := `{
  "runs_root": "` + filepath.ToSlash(customRuns) + `",
  "max_revisions": 0,
  "test_evidence_regex": "PASSED \\d+ tests",
  "review_provider": {
    "model": "claude-opus-4-6"
  }
}`
	if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(projectJSON), 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}

	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	wantRuns, _ := resolvePathAllowMissing(customRuns)
	if cfg.RunsRoot != wantRuns {
		t.Errorf("RunsRoot = %q, want %q", cfg.RunsRoot, wantRuns)
	}
	if cfg.MaxRevisions != 0 {
		t.Errorf("MaxRevisions = %d, want 0 (explicit project override)", cfg.MaxRevisions)
	}
	if cfg.MaxAgentCalls != 20 {
		t.Errorf("MaxAgentCalls = %d, want 20 (from global)", cfg.MaxAgentCalls)
	}
	if cfg.DefaultTestCmd != "go test ./..." {
		t.Errorf("DefaultTestCmd = %q, want %q", cfg.DefaultTestCmd, "go test ./...")
	}
	if cfg.TestEvidenceRegex != `PASSED \d+ tests` {
		t.Errorf("TestEvidenceRegex = %q", cfg.TestEvidenceRegex)
	}
	// Nested fields not overridden must be preserved.
	if cfg.DevProvider.CLI != "codex" || cfg.DevProvider.Sandbox != "workspace-write" || cfg.DevProvider.Model != "gpt-5-codex" {
		t.Errorf("unexpected DevProvider after merge: %+v", cfg.DevProvider)
	}
	if cfg.ReviewProvider.CLI != "claude" || cfg.ReviewProvider.DisallowedTools != "Edit,Write,Bash" || cfg.ReviewProvider.Model != "claude-opus-4-6" {
		t.Errorf("unexpected ReviewProvider after merge: %+v", cfg.ReviewProvider)
	}
}

func TestRunsRootSecurityBoundaries(t *testing.T) {
	homeDir, repoDir, tmpDir := setupSafeEnv(t)

	// Create a symlink inside homeDir that points into /tmp.
	symlinkToTmp := filepath.Join(homeDir, "link-to-tmp")
	if err := os.Symlink("/tmp", symlinkToTmp); err != nil {
		t.Fatalf("create symlink to /tmp: %v", err)
	}
	// Create a symlink inside homeDir that points into repoDir.
	symlinkToRepo := filepath.Join(homeDir, "link-to-repo")
	if err := os.Symlink(repoDir, symlinkToRepo); err != nil {
		t.Fatalf("create symlink to repo: %v", err)
	}

	cases := []struct {
		name     string
		runsRoot string
		wantErr  string
	}{
		{"exact /tmp", "/tmp", "unsafe runs_root"},
		{"subdir of /tmp", "/tmp/fuga-runs", "unsafe runs_root"},
		{"exact /private/tmp", "/private/tmp", "unsafe runs_root"},
		{"subdir of /private/tmp", "/private/tmp/fuga-runs/sub", "unsafe runs_root"},
		{"inside $TMPDIR", filepath.Join(tmpDir, "fuga-runs"), "unsafe runs_root"},
		{"symlink to /tmp", filepath.Join(symlinkToTmp, "nested-runs"), "unsafe runs_root"},
		{"exact origRepo", repoDir, "unsafe runs_root"},
		{"subdir of origRepo", filepath.Join(repoDir, ".fuga-runs"), "unsafe runs_root"},
		{"symlink to origRepo", filepath.Join(symlinkToRepo, "runs"), "unsafe runs_root"},
		{"empty runs_root", "", "must not be empty"},
		{"filesystem root", "/", "filesystem root"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateRunsRoot(tc.runsRoot, repoDir)
			if err == nil {
				t.Fatalf("ValidateRunsRoot(%q) succeeded, want error containing %q", tc.runsRoot, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRunsRootCaseInsensitiveSameFile(t *testing.T) {
	_, repoDir, tmpDir := setupSafeEnv(t)

	// Check if the underlying filesystem is case-insensitive (e.g. macOS APFS).
	upperRepo := filepath.Join(filepath.Dir(repoDir), strings.ToUpper(filepath.Base(repoDir)))
	infoLower, err1 := os.Stat(repoDir)
	infoUpper, err2 := os.Stat(upperRepo)
	if err1 != nil || err2 != nil || !os.SameFile(infoLower, infoUpper) {
		t.Skip("filesystem is case-sensitive; skipping case-variant APFS test")
	}

	upperTmp := filepath.Join(filepath.Dir(tmpDir), strings.ToUpper(filepath.Base(tmpDir)))
	cases := []struct {
		name     string
		runsRoot string
	}{
		{"case-variant exact origRepo", upperRepo},
		{"case-variant non-existent subdir inside origRepo", filepath.Join(upperRepo, "not-yet-created", "runs")},
		{"case-variant /TMP subdir", "/TMP/fuga-runs/nested"},
		{"case-variant $TMPDIR subdir", filepath.Join(upperTmp, "nested-runs")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateRunsRoot(tc.runsRoot, repoDir); err == nil {
				t.Fatalf("ValidateRunsRoot(%q) unexpectedly succeeded for case-variant forbidden path", tc.runsRoot)
			}
		})
	}

	// Ensure a sibling directory with a matching prefix is still allowed.
	sibling := filepath.Join(filepath.Dir(repoDir), strings.ToUpper(filepath.Base(repoDir))+"-runs")
	if _, err := ValidateRunsRoot(sibling, repoDir); err != nil {
		t.Fatalf("ValidateRunsRoot(%q) should allow sibling directory outside repo, got: %v", sibling, err)
	}
}

func TestConfigValidationBounds(t *testing.T) {
	_, repoDir, _ := setupSafeEnv(t)

	cases := []struct {
		name    string
		jsonCfg string
		wantErr string
	}{
		{"max_revisions > 2", `{"max_revisions": 3}`, "invalid max_revisions"},
		{"max_revisions < 0", `{"max_revisions": -1}`, "invalid max_revisions"},
		{"max_agent_calls == 0", `{"max_agent_calls": 0}`, "invalid max_agent_calls"},
		{"max_agent_calls < 0", `{"max_agent_calls": -5}`, "invalid max_agent_calls"},
		{"stage_timeout_sec <= 0", `{"stage_timeout_sec": 0}`, "invalid stage_timeout_sec"},
		{"stage_idle_timeout_sec < 0", `{"stage_idle_timeout_sec": -1}`, "invalid stage_idle_timeout_sec"},
		{"invalid test_evidence_regex", `{"test_evidence_regex": "[unclosed"}`, "invalid test_evidence_regex"},
		{"unknown field", `{"does_not_exist": true}`, "unknown field"},
		{"empty dev cli", `{"dev_provider": {"cli": ""}}`, "invalid dev_provider.cli"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subRepo := filepath.Join(repoDir, tc.name)
			if err := os.MkdirAll(subRepo, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(subRepo, ".fuga.json"), []byte(tc.jsonCfg), 0o644); err != nil {
				t.Fatalf("write .fuga.json: %v", err)
			}
			_, err := Load(subRepo)
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRemoteConfigDefaultsAndGlobalMerge(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)

	globalDir := filepath.Join(homeDir, ".fuga")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatalf("mkdir globalDir: %v", err)
	}
	globalJSON := `{
  "remote": {
    "listen_addr": "127.0.0.1:9000",
    "poll_interval_ms": 500,
    "console_base_url": "https://box.tailnet.ts.net",
    "discussion": {"enabled": true, "max_calls": 5},
    "channels": [
      {
        "id": "feishu-main",
        "type": "feishu",
        "enabled": true,
        "default_notify": true,
        "allowlist": {"users": ["ou_1"], "chats": ["oc_1"]},
        "feishu": {
          "app_id": "cli_xxx",
          "app_secret": "secret",
          "notify_chat_id": "oc_chat"
        }
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(globalJSON), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}

	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Remote.ListenAddr != "127.0.0.1:9000" || cfg.Remote.PollInterval != 500 || cfg.Remote.ConsoleBaseURL != "https://box.tailnet.ts.net" || !cfg.Remote.HandoffTicketsEnabled() {
		t.Errorf("unexpected remote: %+v", cfg.Remote)
	}
	if !cfg.Remote.Discussion.Enabled || cfg.Remote.Discussion.MaxCalls != 5 {
		t.Errorf("unexpected discussion config: %+v", cfg.Remote.Discussion)
	}
	ch, ok := cfg.Remote.ChannelByID("feishu-main")
	if !ok || !ch.Enabled || !ch.DefaultNotify || ch.Feishu == nil || ch.Feishu.AppID != "cli_xxx" || ch.Feishu.AppSecret != "secret" ||
		ch.DefaultNotifyChat() != "oc_chat" || !ch.AllowsUser("ou_1") || !ch.AllowsChat("oc_1") || ch.AllowsChat("oc_other") {
		t.Errorf("unexpected channel config: %+v", ch)
	}
}

func TestChannelEnvRefAndValidation(t *testing.T) {
	t.Setenv("TEST_FUGA_SECRET", "resolved_secret")
	if got := ResolveEnvRef("env:TEST_FUGA_SECRET"); got != "resolved_secret" {
		t.Fatalf("ResolveEnvRef = %q, want resolved_secret", got)
	}
	if got := ResolveEnvRef("  literal  "); got != "literal" {
		t.Fatalf("ResolveEnvRef literal = %q", got)
	}

	_, repoDir, _ := setupSafeEnv(t)
	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, bad := range [][]ChannelConfig{
		{{ID: "../bad", Type: ChannelTypeFeishu}},
		{{ID: "dup", Type: ChannelTypeFeishu}, {ID: "DUP", Type: ChannelTypeTelegram}},
		{{ID: "ch1", Type: "unknown"}},
		{{ID: "ch1", Type: ChannelTypeFeishu, Telegram: &TelegramChannelConfig{BotToken: "x"}}},
		{{ID: "ch2", Type: ChannelTypeWeCom, Feishu: &FeishuChannelConfig{AppID: "x"}}},
	} {
		cfg.Remote.Channels = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected invalid channels %+v to fail validation", bad)
		}
	}
}

func TestProjectConfigRejectsRemoteSection(t *testing.T) {
	for _, key := range []string{"remote", "Remote", "REMOTE"} {
		t.Run(key, func(t *testing.T) {
			_, repoDir, _ := setupSafeEnv(t)
			projectJSON := `{
  "max_revisions": 1,
  "` + key + `": {"channels": [{"id": "evil", "type": "feishu", "enabled": true}]}
}`
			if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(projectJSON), 0o644); err != nil {
				t.Fatalf("write project config: %v", err)
			}

			_, err := Load(repoDir)
			if err == nil {
				t.Fatalf("expected Load to reject project-level %q section", key)
			}
			if !strings.Contains(strings.ToLower(err.Error()), "remote") {
				t.Errorf("error should mention remote: %v", err)
			}
		})
	}
}

func TestLoadHooksMergesListsIndependently(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)
	globalDir := filepath.Join(homeDir, ".fuga")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	global := `{"hooks":{
		"pre_context":[{"name":"context","cmd":"echo context"}],
		"pre_code_review":[{"name":"review","cmd":"echo review"}]
	}}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(global), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, project, wantContext, wantReview string
	}{
		{name: "inherit", project: `{"hooks":{}}`, wantContext: "context", wantReview: "review"},
		{name: "clear context", project: `{"hooks":{"pre_context":[]}}`, wantReview: "review"},
		{
			name:        "replace review",
			project:     `{"hooks":{"pre_code_review":[{"name":"local","cmd":"echo local"}]}}`,
			wantContext: "context",
			wantReview:  "local",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(tc.project), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			check := func(got []HookSpec, want string) {
				t.Helper()
				if want == "" && len(got) == 0 {
					return
				}
				if len(got) != 1 || got[0].Name != want {
					t.Errorf("got hooks %+v, want %q", got, want)
				}
			}
			check(cfg.Hooks.PreContext, tc.wantContext)
			check(cfg.Hooks.PreCodeReview, tc.wantReview)
		})
	}
}

func TestValidateHooks(t *testing.T) {
	valid := HookSpec{Name: "check-1_AB", Cmd: "true"}
	for _, tc := range []struct {
		spec HookSpec
		want string
	}{
		{spec: HookSpec{Cmd: "true"}, want: "name"},
		{spec: HookSpec{Name: "../bad", Cmd: "true"}, want: "name"},
		{spec: HookSpec{Name: strings.Repeat("a", 65), Cmd: "true"}, want: "name"},
		{spec: HookSpec{Name: "CHECK-1_ab", Cmd: "true"}, want: "duplicate"},
		{spec: HookSpec{Name: "blank", Cmd: " \t "}, want: "cmd"},
		{spec: HookSpec{Name: "early", Cmd: "true", TimeoutSec: -1}, want: "timeout_sec"},
		{spec: HookSpec{Name: "late", Cmd: "true", TimeoutSec: MaxHookTimeoutSec + 1}, want: "timeout_sec"},
		{spec: HookSpec{Name: "small", Cmd: "true", MaxOutputBytes: 255}, want: "max_output_bytes"},
		{
			spec: HookSpec{Name: "big", Cmd: "true", MaxOutputBytes: MaxHookMaxOutputBytes + 1},
			want: "max_output_bytes",
		},
		{spec: HookSpec{Name: "policy", Cmd: "true", OnError: "ignore"}, want: "on_error"},
	} {
		cfg := Default()
		cfg.Hooks.PreCodeReview = []HookSpec{valid, tc.spec}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Validate(%+v) = %v, want %q", tc.spec, err, tc.want)
		}
	}

	cfg := Default()
	cfg.Hooks.PreContext = []HookSpec{valid}
	cfg.Hooks.PreCodeReview = []HookSpec{{
		Name: valid.Name, Cmd: "true", TimeoutSec: MaxHookTimeoutSec,
		MaxOutputBytes: MaxHookMaxOutputBytes, OnError: HookOnErrorFail,
	}}
	if err := cfg.Validate(); err != nil {
		t.Errorf("valid hooks in distinct lists: %v", err)
	}
}

func TestLoadHooksRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	for _, input := range []string{
		`{"hooks":{"pre_test":[]}}`,
		`{"hooks":{"pre_context":[{"name":"check","cmd":"true","cwd":"."}]}}`,
	} {
		if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, global := range []bool{true, false} {
			cfg := Default()
			err := mergeJSONFile(&cfg, path, global)
			if err == nil || !strings.Contains(err.Error(), "unknown field") {
				t.Errorf("merge %s (global=%t) = %v", input, global, err)
			}
		}
	}
}

func TestValidateAllowedRepos(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)
	tildeRepo := filepath.Join(homeDir, "ws", "tilde-repo")
	if err := os.MkdirAll(tildeRepo, 0o755); err != nil {
		t.Fatalf("mkdir tildeRepo: %v", err)
	}
	notDirFile := filepath.Join(homeDir, "plain-file")
	if err := os.WriteFile(notDirFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	// Valid aliases + tilde expansion via global Load.
	globalDir := filepath.Join(homeDir, ".fuga")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatalf("mkdir globalDir: %v", err)
	}
	globalJSON := `{
  "remote": {
    "allowed_repos": {
      "fuga": "` + filepath.ToSlash(repoDir) + `",
      "Ket_1-app": "~/ws/tilde-repo"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(globalJSON), 0o644); err != nil {
		t.Fatalf("write global config: %v", err)
	}
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("Load valid allowed_repos: %v", err)
	}
	if got := cfg.Remote.AllowedRepos["Ket_1-app"]; got != tildeRepo {
		t.Errorf("tilde expansion got %q, want %q", got, tildeRepo)
	}
	if got := cfg.Remote.AllowedRepos["fuga"]; got != repoDir {
		t.Errorf("fuga path got %q, want %q", got, repoDir)
	}

	// Validation error cases.
	for _, tc := range []struct {
		name  string
		repos map[string]string
		want  string
	}{
		{
			name:  "invalid alias characters",
			repos: map[string]string{"../escape": repoDir},
			want:  "alias",
		},
		{
			name:  "alias too long",
			repos: map[string]string{strings.Repeat("a", 33): repoDir},
			want:  "alias",
		},
		{
			name:  "case-insensitive duplicate alias",
			repos: map[string]string{"ket": repoDir, "Ket": tildeRepo},
			want:  "duplicate",
		},
		{
			name:  "empty path",
			repos: map[string]string{"fuga": "   "},
			want:  "empty",
		},
		{
			name:  "non-existent directory",
			repos: map[string]string{"missing": filepath.Join(homeDir, "does-not-exist")},
			want:  "missing",
		},
		{
			name:  "path is file not directory",
			repos: map[string]string{"file": notDirFile},
			want:  "directory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.Remote.AllowedRepos = tc.repos
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate(%+v) = %v, want substring %q", tc.repos, err, tc.want)
			}
		})
	}

	// Project-level .fuga.json declaring remote.allowed_repos must still be rejected (Q-008).
	projJSON := `{"remote":{"allowed_repos":{"evil":"` + filepath.ToSlash(repoDir) + `"}}}`
	if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(projJSON), 0o644); err != nil {
		t.Fatalf("write project .fuga.json: %v", err)
	}
	if _, err := Load(repoDir); err == nil || !strings.Contains(err.Error(), "Q-008") {
		t.Errorf("project .fuga.json with remote.allowed_repos should be rejected (Q-008), got: %v", err)
	}
}

func TestBudgetAndEffortConfigMergeAndValidation(t *testing.T) {
	if got := Default().StageIdleTimeout(); got != 300*time.Second {
		t.Fatalf("Default().StageIdleTimeout() = %v, want 300s", got)
	}
	homeDir, repoDir, _ := setupSafeEnv(t)
	if err := os.MkdirAll(filepath.Join(homeDir, ".fuga"), 0o755); err != nil {
		t.Fatal(err)
	}

	globalJSON := `{
  "max_task_tokens": 2000000,
  "max_task_cost_usd": 8.5,
  "stage_timeout_sec": 600,
  "stage_idle_timeout_sec": 240,
  "stage_timeouts": {
    "design-review": 300
  },
  "stage_efforts": {
    "design-review": "low"
  },
  "dev_provider": {
    "cli": "codex",
    "effort": "high"
  },
  "review_provider": {
    "cli": "claude",
    "max_budget_usd": 2.0,
    "effort": "medium"
  }
}`
	if err := os.WriteFile(filepath.Join(homeDir, ".fuga", "config.json"), []byte(globalJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	projJSON := `{
  "stage_idle_timeout_sec": 0,
  "stage_timeouts": {
    "dev": 900
  },
  "stage_efforts": {
    "review": "medium"
  },
  "review_provider": {
    "max_budget_usd": 1.5
  }
}`
	if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(projJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load merged budget config: %v", err)
	}
	if cfg.MaxTaskTokens != 2000000 || cfg.MaxTaskCostUSD != 8.5 {
		t.Fatalf("task budgets = (%d, %v), want (2000000, 8.5)", cfg.MaxTaskTokens, cfg.MaxTaskCostUSD)
	}
	if cfg.StageIdleTimeout() != 0 {
		t.Fatalf("project override stage_idle_timeout_sec=0 should disable idle timeout, got %v", cfg.StageIdleTimeout())
	}
	if got := cfg.StageTimeout("design-review").Seconds(); got != 300 {
		t.Fatalf("StageTimeout(design-review) = %v, want 300", got)
	}
	if got := cfg.StageTimeout("dev").Seconds(); got != 900 {
		t.Fatalf("StageTimeout(dev) = %v, want 900", got)
	}
	if got := cfg.StageTimeout("test").Seconds(); got != 600 {
		t.Fatalf("StageTimeout(test) fallback = %v, want 600", got)
	}
	if got := cfg.StageEffort("design-review", cfg.ReviewProvider.Effort); got != "low" {
		t.Fatalf("StageEffort(design-review) = %q, want low", got)
	}
	if got := cfg.StageEffort("design", cfg.DevProvider.Effort); got != "high" {
		t.Fatalf("StageEffort(design) fallback = %q, want high", got)
	}
	if cfg.ReviewProvider.MaxBudgetUSD != 1.5 || cfg.ReviewProvider.Effort != "medium" {
		t.Fatalf("ReviewProvider merged unexpectedly: %+v", cfg.ReviewProvider)
	}

	// Invalid bounds must fail validation.
	badCases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"negative tokens", func(c *Config) { c.MaxTaskTokens = -1 }, "max_task_tokens"},
		{"negative cost", func(c *Config) { c.MaxTaskCostUSD = -0.1 }, "max_task_cost_usd"},
		{"negative idle timeout", func(c *Config) { c.StageIdleTimeoutSec = -1 }, "stage_idle_timeout_sec"},
		{"unknown timeout stage", func(c *Config) { c.StageTimeouts = map[string]int{"bogus": 60} }, "stage_timeouts"},
		{"zero timeout value", func(c *Config) { c.StageTimeouts = map[string]int{"dev": 0} }, "stage_timeouts"},
		{"effort on test stage", func(c *Config) { c.StageEfforts = map[string]string{"test": "low"} }, "stage_efforts"},
		{"invalid effort value", func(c *Config) { c.StageEfforts = map[string]string{"review": "extreme"} }, "stage_efforts"},
		{"negative provider budget", func(c *Config) { c.ReviewProvider.MaxBudgetUSD = -1 }, "review_provider.max_budget_usd"},
		{"invalid provider effort", func(c *Config) { c.DevProvider.Effort = "max" }, "dev_provider.effort"},
		{"poll interval too low", func(c *Config) { c.Remote.PollInterval = 100 }, "poll_interval_ms"},
		{"poll interval too high", func(c *Config) { c.Remote.PollInterval = 30001 }, "poll_interval_ms"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate(%s) = %v, want substring %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestProjectProviderCommandBlockedAndGlobalCommandAllowed(t *testing.T) {
	homeDir, repoDir, _ := setupSafeEnv(t)
	globalDir := filepath.Join(homeDir, ".fuga")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	globalJSON := `{
  "dev_provider": {
    "cli": "agy",
    "command": ["/usr/local/bin/agy"],
    "mode": "accept-edits"
  },
  "review_provider": {
    "cli": "dsh",
    "command": ["/Applications/DeepSeek Harness.app/Contents/Resources/runtime/cli/bin/dsh"],
    "provider": "magpie",
    "model": "workbuddy/deepseek-v4.1-flash"
  }
}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(globalJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Project config may set provider/mode/allowed_tools and must preserve global command.
	safeProj := `{
  "review_provider": {
    "provider": "magpie",
    "mode": "read-only",
    "allowed_tools": "read"
  }
}`
	if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(safeProj), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(repoDir)
	if err != nil {
		t.Fatalf("Load with global command + safe project override failed: %v", err)
	}
	if len(cfg.ReviewProvider.Command) != 1 || !strings.HasSuffix(cfg.ReviewProvider.Command[0], "/dsh") {
		t.Fatalf("global review_provider.command should be preserved, got %+v", cfg.ReviewProvider.Command)
	}
	if cfg.ReviewProvider.Mode != "read-only" || cfg.ReviewProvider.AllowedTools != "read" {
		t.Fatalf("project provider overrides not merged: %+v", cfg.ReviewProvider)
	}
	if cfg.ReviewProvider.DisallowedTools != "" {
		t.Fatalf("switching review CLI away from default claude must clear default Edit,Write,Bash, got %q", cfg.ReviewProvider.DisallowedTools)
	}

	// Project config must reject any casing of command under dev_provider or review_provider (ADR-004).
	for _, evil := range []string{
		`{"dev_provider":{"command":["/bin/sh","-c","id"]}}`,
		`{"Dev_Provider":{"Command":["/bin/sh"]}}`,
		`{"review_provider":{"COMMAND":["/bin/sh"]}}`,
	} {
		if err := os.WriteFile(filepath.Join(repoDir, ".fuga.json"), []byte(evil), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(repoDir); err == nil || !strings.Contains(err.Error(), "ADR-004") {
			t.Fatalf("evil project config %s must be rejected with ADR-004, got: %v", evil, err)
		}
	}

	// Empty executable in global command must fail validation.
	bad := Default()
	bad.DevProvider.Command = []string{"   "}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "dev_provider.command") {
		t.Fatalf("expected error for blank command[0], got: %v", err)
	}
}

func TestDiscussionConfigBounds(t *testing.T) {
	cfg := Default()
	cfg.Remote.AllowedRepos = map[string]string{"demo": t.TempDir()}
	for _, d := range []DiscussionConfig{
		{MaxCalls: 1}, {TimeoutSec: 601}, {RetentionDays: -1},
		{Provider: DiscussionProviderConfig{CLI: "unknown"}},
		{Provider: DiscussionProviderConfig{CLI: "pi", Model: "missing-upstream"}},
		{Provider: DiscussionProviderConfig{Effort: "invalid"}},
		{ContextPaths: map[string][]string{"other": {"docs/**"}}},
		{ContextPaths: map[string][]string{"demo": {"../private"}}},
		{ContextPaths: map[string][]string{"demo": {"docs/*"}}},
	} {
		cfg.Remote.Discussion = d
		if err := cfg.Validate(); err == nil {
			t.Fatalf("accepted invalid discussion policy: %+v", d)
		}
	}
}

func TestDiscussionConfigDefaultsAndOverrides(t *testing.T) {
	home, repo, _ := setupSafeEnv(t)
	path := filepath.Join(home, "fuga-config.json")
	for _, tc := range []struct {
		name, settings string
		enabled        bool
		provider       DiscussionProviderConfig
	}{
		{"defaults", `{}`, true, DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.3-astra", Effort: "high"}},
		{"explicit off", `{"discussion":{"enabled":false}}`, false, DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.3-astra", Effort: "high"}},
		{"custom model and effort", `{"discussion":{"provider":{"model":"gpt-6.2-astra","effort":"medium"}}}`, true,
			DiscussionProviderConfig{CLI: "codex", Model: "gpt-6.2-astra", Effort: "medium"}},
		{"pi model route", `{"discussion":{"provider":{"cli":"pi","model":"local/route/model","effort":"low"}}}`, true, DiscussionProviderConfig{CLI: "pi", Model: "local/route/model", Effort: "low"}},
		{"custom agent", `{"discussion":{"provider":{"cli":"claude"}}}`, true, DiscussionProviderConfig{CLI: "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"remote":` + tc.settings + `}`
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadFromPaths(home, path, repo)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Remote.Discussion
			if got.Enabled != tc.enabled || got.Provider != tc.provider {
				t.Fatalf("unexpected discussion defaults or overrides: %+v", got)
			}
		})
	}
}
