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
	Provider string `json:"provider,omitempty"`
	CLI      string `json:"cli"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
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
	p.Provider = strings.TrimSpace(p.Provider)
	p.Model = strings.TrimSpace(p.Model)
	p.Effort = strings.ToLower(strings.TrimSpace(p.Effort))
	if p.CLI == "" {
		p.CLI = defaultDiscussionCLI
	}
	if spec, ok := LookupAgentSpec(p.CLI); ok {
		if p.Model == "" {
			p.Model = spec.DiscussionDefaults.Model
		}
		if p.Effort == "" {
			p.Effort = spec.DiscussionDefaults.Effort
		}
	}
	return d
}

const defaultDiscussionCLI = "codex"

func (d DiscussionConfig) validate(repos map[string]string) error {
	d = d.WithDefaults()
	spec, ok := LookupAgentSpec(d.Provider.CLI)
	if !ok || !spec.Capabilities.CanRestrictedDiscussion {
		return fmt.Errorf("remote.feishu.discussion.provider.cli %q is not a supported discussion agent (supported: %s)", d.Provider.CLI, strings.Join(SupportedDiscussionAgents(), ", "))
	}
	if spec.ValidateDiscussion != nil {
		if err := spec.ValidateDiscussion(d.Provider); err != nil {
			return err
		}
	} else if d.Provider.Provider != "" {
		return fmt.Errorf("discussion provider upstream is not supported by %s", spec.Name)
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

// PiTarget preserves slashes inside the model ID and pins the upstream as well.
func (p DiscussionProviderConfig) PiTarget() (string, string, error) {
	upstream, model := p.Provider, p.Model
	if upstream == "" {
		upstream, model, _ = strings.Cut(p.Model, "/")
	}
	if upstream == "" || model == "" || strings.HasPrefix(upstream, "-") || strings.HasPrefix(model, "-") ||
		strings.Contains(upstream, "/") || strings.ContainsAny(upstream+model, " \t\r\n\x00") {
		return "", "", fmt.Errorf("remote.feishu.discussion.provider.model for pi must be provider/model-id")
	}
	return upstream, model, nil
}
