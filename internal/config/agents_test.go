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
	write(filepath.Join(dir, "config.json"), `{"dev_provider":{"cli":"codex","model":"old","command":["private-wrapper"]},"remote":{"feishu":{"app_secret":"hidden"}},"stage_efforts":{"design":"high"}}`)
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
