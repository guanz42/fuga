package config

import (
	"fmt"
	"path"
	"strings"
)

type DiscussionConfig struct {
	Enabled       bool                     `json:"enabled"`
	Provider      DiscussionProviderConfig `json:"provider,omitempty"`
	MaxCalls      int                      `json:"max_calls,omitempty"`
	TimeoutSec    int                      `json:"timeout_sec,omitempty"`
	RetentionDays int                      `json:"retention_days,omitempty"`
	ContextPaths  map[string][]string      `json:"context_paths,omitempty"`
}

// DiscussionProviderConfig selects a restricted analysis adapter and its model.
type DiscussionProviderConfig struct {
	CLI    string `json:"cli"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

func (d DiscussionConfig) WithDefaults() DiscussionConfig {
	if d.MaxCalls == 0 {
		d.MaxCalls = 16
	}
	if d.TimeoutSec == 0 {
		d.TimeoutSec = 120
	}
	if d.RetentionDays == 0 {
		d.RetentionDays = 7
	}
	p := &d.Provider
	p.CLI = strings.ToLower(strings.TrimSpace(p.CLI))
	p.Model = strings.TrimSpace(p.Model)
	p.Effort = strings.ToLower(strings.TrimSpace(p.Effort))
	if p.CLI == "" {
		p.CLI = "codex"
	}
	if p.CLI == "codex" {
		if p.Model == "" {
			p.Model = "gpt-6.3-astra"
		}
		if p.Effort == "" {
			p.Effort = "high"
		}
	}
	return d
}

func (d DiscussionConfig) validate(repos map[string]string) error {
	d = d.WithDefaults()
	switch d.Provider.CLI {
	case "codex", "claude":
	default:
		return fmt.Errorf("remote.feishu.discussion.provider.cli %q must be codex or claude", d.Provider.CLI)
	}
	if d.Provider.Effort != "" && !validEffortLevels[d.Provider.Effort] {
		return fmt.Errorf("remote.feishu.discussion.provider.effort %q must be low, medium, or high", d.Provider.Effort)
	}
	if d.MaxCalls < 2 || d.MaxCalls > 64 || d.TimeoutSec < 5 || d.TimeoutSec > 600 ||
		d.RetentionDays < 1 || d.RetentionDays > 90 {
		return fmt.Errorf("remote.feishu.discussion limits: calls 2–64, timeout 5–600s, retention 1–90 days")
	}
	for alias, paths := range d.ContextPaths {
		if strings.TrimSpace(repos[alias]) == "" || len(paths) > 40 {
			return fmt.Errorf("invalid discussion context repository %q", alias)
		}
		for _, p := range paths {
			base := strings.TrimSuffix(p, "/**")
			if !ValidDiscussionPath(base) || strings.ContainsAny(base, "*?[") {
				return fmt.Errorf("invalid discussion context path %q", p)
			}
		}
	}
	return nil
}

func ValidDiscussionPath(p string) bool {
	return p != "" && p != "." && !strings.HasPrefix(p, "/") &&
		p != ".." && !strings.HasPrefix(p, "../") && path.Clean(p) == p &&
		!strings.ContainsAny(p, "\\:\x00\r\n")
}
