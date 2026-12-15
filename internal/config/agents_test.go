package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIndependentStageAgents(t *testing.T) {
	home, repo, _ := setupSafeEnv(t)
	t.Setenv("FUGA_AGENTS_FILE", "")
	dir := filepath.Join(home, ".fuga")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "config.json"), `{"dev_provider":{"cli":"codex","model":"old","command":["private-wrapper"]},"remote":{"channels":[{"id":"fs","type":"feishu","feishu":{"app_secret":"hidden"}}]},"stage_efforts":{"design":"high"}}`)
	path, err := InitAgents()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "hidden") || strings.Contains(string(data), "private-wrapper") {
		t.Fatal("unexpected export")
	}
	if _, err := InitAgents(); err == nil {
		t.Fatal("overwrote existing agents")
	}
	cfg, err := Load(repo)
	if err != nil || cfg.StageProvider("design").Effort != "high" || len(cfg.StageProvider("dev").Command) != 1 || len(cfg.StageAgents) != 4 || cfg.DesignQAProvider == nil {
		t.Fatalf("migration failed: %v", err)
	}
	write(filepath.Join(repo, ".fuga.json"), `{"dev_provider":{"model":"project"},"stage_efforts":{"design":"medium"}}`)
	write(path, `{"discussion":{"cli":"pi","provider":"local","model":"route/chat"},"design-qa":{"cli":"claude","model":"qa"},"design":{"cli":"pi","model":"new","effort":"low"},"design-review":{"cli":"codex","model":"design-check"},"review":{"cli":"pi","provider":"local","model":"code-check"}}`)
	cfg, err = Load(repo)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChatProvider(true).Model != "qa" || cfg.ChatProvider(false).Provider != "local" || cfg.ChatProvider(false).Model != "route/chat" {
		t.Fatal("chat agents crossed")
	}
	if p := cfg.StageProvider("design"); p.Model != "new" || p.Command != nil || p.Effort != "low" || p.Sandbox != "" {
		t.Fatalf("inherited old provider: %+v", p)
	}
	if cfg.StageProvider("dev").Model != "project" || cfg.StageProvider("design-review").Model != "design-check" || cfg.StageProvider("review").Model != "code-check" {
		t.Fatal("wrong stage precedence")
	}
	for _, bad := range []string{`{"test":{"cli":"pi"}}`, `{"dev":{"cli":"codex","command":["other"]}}`, `{"dev":null}`, `{"dev":{"cli":"pi","modl":"oops"}}`, `{"dev":{"cli":"pi"},"dev":{"cli":"codex"}}`, `{"design-qa":{"cli":"pi"}}`, `{"discussion":{"cli":"agy"}}`, `{"dev":{"cli":"pi","effort":"bad"}}`, `{}{}`} {
		write(path, bad)
		if _, err := Load(repo); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	t.Setenv("FUGA_AGENTS_FILE", filepath.Join(dir, "alternate.json"))
	if _, err := Load(repo); err == nil {
		t.Fatal("missing explicit file silently fell back")
	}
}

func TestProviderCLISwitchClearsInheritedFieldsAndSupportsDynamicAgentSpec(t *testing.T) {
	home, repo, _ := setupSafeEnv(t)
	dir := filepath.Join(home, ".fuga")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Global switches dev from default codex (sandbox="workspace-write") to agy, and sets custom dsh review fields.
	globalJSON := `{
  "dev_provider": {"cli": "agy", "mode": "accept-edits", "command": ["/opt/agy"]},
  "review_provider": {"cli": "dsh", "provider": "magpie", "model": "m1", "mode": "read-only", "command": ["/opt/dsh"]}
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(globalJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Project switches dev to dsh and review to pi; neither may inherit the prior CLI's executable/mode/sandbox/model.
	projectJSON := `{
  "dev_provider": {"cli": "dsh"},
  "review_provider": {"cli": "pi", "provider": "local", "model": "r1"}
}`
	if err := os.WriteFile(filepath.Join(repo, ".fuga.json"), []byte(projectJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(repo)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DevProvider.CLI != "dsh" || cfg.DevProvider.Command != nil || cfg.DevProvider.Mode != "" || cfg.DevProvider.Sandbox != "" {
		t.Fatalf("switching dev CLI leaked prior adapter fields: %+v", cfg.DevProvider)
	}
	if cfg.ReviewProvider.CLI != "pi" || cfg.ReviewProvider.Command != nil || cfg.ReviewProvider.Mode != "" || cfg.ReviewProvider.DisallowedTools != "" || cfg.ReviewProvider.Model != "r1" {
		t.Fatalf("switching review CLI leaked prior adapter fields: %+v", cfg.ReviewProvider)
	}

	// Upstream validation applies uniformly to config.json as well as agents.json.
	bad := Default()
	bad.DevProvider.Provider = "unsupported-upstream"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected unsupported dev_provider.provider on codex to fail Validate")
	}

	// Registering a new AgentSpec dynamically enables it in config.json & agents.json without editing config validators.
	const mockName = "mock-dynamic-agent"
	RegisterAgentSpec(AgentSpec{
		Name: mockName,
		Capabilities: AgentCapabilities{
			CanWriteWorkspace:       true,
			CanReadOnlyReview:       true,
			CanRestrictedDiscussion: true,
			SupportsEffort:          true,
			Upstream:                UpstreamOptional,
		},
		DiscussionDefaults: DiscussionProviderConfig{Model: "mock-v1", Effort: "low"},
	})
	t.Cleanup(func() {
		agentSpecsMu.Lock()
		delete(agentSpecs, mockName)
		agentSpecsMu.Unlock()
	})

	agentsFile := filepath.Join(dir, "agents.json")
	agentsJSON := `{"discussion":{"cli":"mock-dynamic-agent"},"design-qa":{"cli":"mock-dynamic-agent"},"dev":{"cli":"mock-dynamic-agent","provider":"custom-gw"}}`
	if err := os.WriteFile(agentsFile, []byte(agentsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(repo)
	if err != nil {
		t.Fatalf("Load with dynamically registered agent: %v", err)
	}
	if got := cfg.ChatProvider(false); got.CLI != mockName || got.Model != "mock-v1" || got.Effort != "low" {
		t.Fatalf("unexpected dynamic discussion defaults: %+v", got)
	}
	if got := cfg.StageProvider("dev"); got.CLI != mockName || got.Provider != "custom-gw" {
		t.Fatalf("unexpected dynamic stage provider: %+v", got)
	}
}
