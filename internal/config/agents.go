package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// StageProvider resolves one whole entry. A change of CLI must never inherit
// another adapter's executable, tool permissions, upstream, or effort.
func (c Config) StageProvider(stage string) ProviderConfig {
	if p, ok := c.StageAgents[stage]; ok {
		return p
	}
	p := c.DevProvider
	if stage == "review" || stage == "design-review" {
		p = c.ReviewProvider
	}
	p.Effort = c.StageEffort(stage, p.Effort)
	return p
}

func (c Config) ChatProvider(design bool) DiscussionProviderConfig {
	if design && c.DesignQAProvider != nil {
		return *c.DesignQAProvider
	}
	return c.Remote.Feishu.Discussion.WithDefaults().Provider
}

func agentsPath(home string) (string, error) {
	if path := os.Getenv("FUGA_AGENTS_FILE"); path != "" {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("FUGA_AGENTS_FILE must be an absolute path")
		}
		return path, nil
	}
	return filepath.Join(home, ".fuga", "agents.json"), nil
}

func (c *Config) loadAgents(home string) error {
	path, err := agentsPath(home)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) && os.Getenv("FUGA_AGENTS_FILE") == "" {
		return nil
	}
	if err != nil {
		return err
	}
	if err = c.decodeAgents(data); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	return nil
}

func (c *Config) decodeAgents(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if first, err := dec.Token(); err != nil || first != json.Delim('{') {
		return fmt.Errorf("expected an object keyed by stage")
	}
	seen := map[string]bool{}
	c.StageAgents = map[string]ProviderConfig{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		stage, ok := token.(string)
		if !ok || seen[stage] {
			return fmt.Errorf("duplicate or invalid stage %q", stage)
		}
		seen[stage] = true
		switch stage {
		case "discussion", "design-qa":
			var p DiscussionProviderConfig
			if err := dec.Decode(&p); err != nil {
				return fmt.Errorf("%s: %w", stage, err)
			}
			if strings.TrimSpace(p.CLI) == "" {
				return fmt.Errorf("%s.cli is required", stage)
			}
			d := DiscussionConfig{Provider: p}
			if err := d.validate(nil); err != nil {
				return fmt.Errorf("%s: %w", stage, err)
			}
			p = d.WithDefaults().Provider
			if stage == "discussion" {
				c.Remote.Feishu.Discussion.Provider = p
			} else {
				c.DesignQAProvider = &p
			}
		case "design", "design-review", "dev", "review":
			var p ProviderConfig
			if err := dec.Decode(&p); err != nil {
				return fmt.Errorf("%s: %w", stage, err)
			}
			p.CLI = strings.ToLower(strings.TrimSpace(p.CLI))
			p.Provider = strings.TrimSpace(p.Provider)
			p.Model = strings.TrimSpace(p.Model)
			p.Effort = strings.ToLower(strings.TrimSpace(p.Effort))
			if p.CLI == "" {
				return fmt.Errorf("%s.cli is required", stage)
			}
			if p.Command != nil {
				return fmt.Errorf("%s.command must stay in the global config.json", stage)
			}
			trusted := c.DevProvider
			if stage == "review" || stage == "design-review" {
				trusted = c.ReviewProvider
			}
			if strings.EqualFold(p.CLI, strings.TrimSpace(trusted.CLI)) {
				p.Command = trusted.Command
			}
			if p.Provider != "" && p.CLI != "dsh" && (p.CLI != "pi" || p.Model == "") {
				return fmt.Errorf("%s.provider requires dsh or pi with an explicit model", stage)
			}
			if err := validateProviderBudget(stage, p); err != nil {
				return err
			}
			c.StageAgents[stage] = p
		default:
			return fmt.Errorf("unknown agent stage %q", stage)
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("unexpected trailing content")
	}
	return nil
}

// InitAgents takes a snapshot of global settings only. No repository config,
// credentials, webhooks, or other remote settings are exported.
func InitAgents() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path, err := agentsPath(home)
	if err != nil {
		return "", err
	}
	cfg := Default()
	if err = mergeJSONFile(&cfg, filepath.Join(home, ".fuga", "config.json"), true); err != nil {
		return "", err
	}
	if err = cfg.Validate(); err != nil {
		return "", err
	}
	export := func(key string) ProviderConfig {
		p := cfg.StageProvider(key)
		p.Command = nil
		return p
	}
	entries := struct {
		Discussion   DiscussionProviderConfig `json:"discussion"`
		Design       ProviderConfig           `json:"design"`
		DesignReview ProviderConfig           `json:"design-review"`
		DesignQA     DiscussionProviderConfig `json:"design-qa"`
		Dev          ProviderConfig           `json:"dev"`
		Review       ProviderConfig           `json:"review"`
	}{
		Discussion: cfg.ChatProvider(false), Design: export("design"), DesignReview: export("design-review"),
		DesignQA: cfg.ChatProvider(true), Dev: export("dev"), Review: export("review"),
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return "", err
	}
	var check Config
	if err = check.decodeAgents(data); err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".agents-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	// Publish only a complete file, without overwriting an existing configuration.
	if err = os.Link(f.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}
