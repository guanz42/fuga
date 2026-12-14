package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ProviderConfig configures an agent CLI backend for a role.
type ProviderConfig struct {
	CLI             string   `json:"cli"`
	Command         []string `json:"command,omitempty"` // global-only: custom executable path and fixed prefix args
	Provider        string   `json:"provider,omitempty"`
	Model           string   `json:"model"`
	Sandbox         string   `json:"sandbox,omitempty"`
	Mode            string   `json:"mode,omitempty"`
	AllowedTools    string   `json:"allowed_tools,omitempty"`
	DisallowedTools string   `json:"disallowed_tools,omitempty"`
	MaxBudgetUSD    float64  `json:"max_budget_usd,omitempty"`
	Effort          string   `json:"effort,omitempty"`
}

// FeishuConfig configures the Feishu (Lark) self-built app adapter for outbound notifications
// and inbound long-connection remote commands.
type FeishuConfig struct {
	Discussion     DiscussionConfig `json:"discussion,omitempty"`
	Enabled        bool             `json:"enabled"`
	AppID          string           `json:"app_id,omitempty"`
	AppSecret      string           `json:"app_secret,omitempty"`
	NotifyChatID   string           `json:"notify_chat_id,omitempty"`
	AllowedOpenIDs []string         `json:"allowed_open_ids,omitempty"`
	AllowedChatIDs []string         `json:"allowed_chat_ids,omitempty"`
	ConsoleBaseURL string           `json:"console_base_url,omitempty"`
}

// RemoteConfig configures the `fuga serve` remote control plane. It is loaded exclusively from
// the global ~/.fuga/config.json and environment variables; project-level .fuga.json is forbidden
// from declaring a "remote" section (see Q-008).
type RemoteConfig struct {
	ListenAddr   string            `json:"listen_addr,omitempty"`
	PollInterval int               `json:"poll_interval_ms,omitempty"`
	AllowedRepos map[string]string `json:"allowed_repos,omitempty"`
	Feishu       FeishuConfig      `json:"feishu,omitempty"`
}

// DefaultPollIntervalMS is the default watcher poll interval in milliseconds.
const DefaultPollIntervalMS = 1000

// MinPollIntervalMS and MaxPollIntervalMS bound RemoteConfig.PollInterval.
const (
	MinPollIntervalMS = 200
	MaxPollIntervalMS = 30000
)

const (
	DefaultHookTimeoutSec     = 30
	MaxHookTimeoutSec         = 120
	DefaultHookMaxOutputBytes = 16 * 1024
	MaxHookMaxOutputBytes     = 64 * 1024
	HookOnErrorWarn           = "warn"
	HookOnErrorFail           = "fail"
)

type HookSpec struct {
	Name           string `json:"name"`
	Cmd            string `json:"cmd"`
	TimeoutSec     int    `json:"timeout_sec,omitempty"`
	MaxOutputBytes int    `json:"max_output_bytes,omitempty"`
	OnError        string `json:"on_error,omitempty"`
}

type HooksConfig struct {
	PreContext    []HookSpec `json:"pre_context,omitempty"`
	PreCodeReview []HookSpec `json:"pre_code_review,omitempty"`
}

type partialHooksView struct {
	PreContext    *[]HookSpec `json:"pre_context"`
	PreCodeReview *[]HookSpec `json:"pre_code_review"`
}

var (
	hookNameRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	repoAliasRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
)

// Config holds merged Fuga settings from defaults, ~/.fuga/config.json, and <repo>/.fuga.json.
type Config struct {
	StageAgents      map[string]ProviderConfig `json:"-"`
	DesignQAProvider *DiscussionProviderConfig `json:"-"`

	RunsRoot            string            `json:"runs_root"`
	MaxRevisions        int               `json:"max_revisions"`
	MaxAgentCalls       int               `json:"max_agent_calls"`
	MaxTaskTokens       int64             `json:"max_task_tokens,omitempty"`
	MaxTaskCostUSD      float64           `json:"max_task_cost_usd,omitempty"`
	StageTimeoutSec     int               `json:"stage_timeout_sec"`
	StageIdleTimeoutSec int               `json:"stage_idle_timeout_sec,omitempty"`
	StageTimeouts       map[string]int    `json:"stage_timeouts,omitempty"`
	StageEfforts        map[string]string `json:"stage_efforts,omitempty"`
	IgnoreBuildGlobs    []string          `json:"ignore_build_globs"`
	DefaultTestCmd      string            `json:"default_test_cmd"`
	TestEvidenceRegex   string            `json:"test_evidence_regex"`
	DevProvider         ProviderConfig    `json:"dev_provider"`
	ReviewProvider      ProviderConfig    `json:"review_provider"`
	Remote              RemoteConfig      `json:"remote,omitempty"`
	Hooks               HooksConfig       `json:"hooks,omitempty"`
}

// StageTimeout returns the effective timeout for stage, falling back to StageTimeoutSec.
func (c Config) StageTimeout(stage string) time.Duration {
	if sec, ok := c.StageTimeouts[stage]; ok && sec > 0 {
		return time.Duration(sec) * time.Second
	}
	return time.Duration(c.StageTimeoutSec) * time.Second
}

// StageIdleTimeout returns the configured zero-output idle timeout for agent stages (0 disables it).
func (c Config) StageIdleTimeout() time.Duration {
	if c.StageIdleTimeoutSec <= 0 {
		return 0
	}
	return time.Duration(c.StageIdleTimeoutSec) * time.Second
}

// StageEffort returns the effective normalized reasoning effort for stage,
// preferring stage_efforts[stage] over the role provider default.
func (c Config) StageEffort(stage string, providerDefault string) string {
	if eff, ok := c.StageEfforts[stage]; ok {
		if normalized := strings.ToLower(strings.TrimSpace(eff)); normalized != "" {
			return normalized
		}
	}
	return strings.ToLower(strings.TrimSpace(providerDefault))
}

const defaultClaudeDisallowedTools = "Edit,Write,Bash"

// Default returns the built-in default configuration matching docs/TECH_DESIGN.md §2.2.
func Default() Config {
	return Config{
		RunsRoot:            "~/.fuga/runs",
		MaxRevisions:        2,
		MaxAgentCalls:       16,
		StageTimeoutSec:     600,
		StageIdleTimeoutSec: 300,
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
			DisallowedTools: defaultClaudeDisallowedTools,
		},
		Remote: RemoteConfig{
			ListenAddr:   "127.0.0.1:7788",
			PollInterval: DefaultPollIntervalMS,
			Feishu:       FeishuConfig{Discussion: DiscussionConfig{Enabled: true}},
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
		if err := mergeJSONFile(&cfg, globalConfigPath, true); err != nil {
			return Config{}, err
		}
	}

	if err := cfg.loadAgents(homeDir); err != nil {
		return Config{}, err
	}
	if origRepo != "" {
		projectPath := filepath.Join(origRepo, ".fuga.json")
		if err := mergeJSONFile(&cfg, projectPath, false); err != nil {
			return Config{}, err
		}
	}

	applyRemoteEnvOverrides(&cfg.Remote)
	cfg.Remote.Feishu.Discussion = cfg.Remote.Feishu.Discussion.WithDefaults()

	resolvedRunsRoot, err := expandAndResolveRunsRoot(cfg.RunsRoot, homeDir, origRepo)
	if err != nil {
		return Config{}, err
	}
	cfg.RunsRoot = resolvedRunsRoot

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	for alias, rawPath := range cfg.Remote.AllowedRepos {
		if absPath, err := ExpandPath(rawPath); err == nil {
			cfg.Remote.AllowedRepos[alias] = absPath
		}
	}

	return cfg, nil
}

// mergeJSONFile decodes path as JSON and merges it into cfg. When allowRemote is false (project-level
// .fuga.json), any "remote" key is rejected outright so a malicious repository cannot hijack notification
// targets, whitelists, or credentials (Q-008).
func mergeJSONFile(cfg *Config, path string, allowRemote bool) error {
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

	if !allowRemote {
		// Reject any casing of the "remote" section. encoding/json field matching is
		// case-insensitive, so a plain probe["remote"] lookup could be bypassed with
		// {"Remote": {...}}. Scan the top-level keys case-insensitively to close the gap.
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(data, &probe); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		for k, rawVal := range probe {
			if strings.EqualFold(k, "remote") {
				return fmt.Errorf("parse config %s: project-level .fuga.json must not declare a %q section (remote config is global-only; see Q-008)", path, k)
			}
			if strings.EqualFold(k, "dev_provider") || strings.EqualFold(k, "review_provider") {
				if err := rejectProjectProviderCommand(path, k, rawVal); err != nil {
					return err
				}
			}
		}
		// Defense in depth: decode the project file into a view that structurally omits Remote,
		// so even a future JSON-decoder quirk can never populate Config.Remote from a repo file.
		var projectView struct {
			RunsRoot            *string              `json:"runs_root"`
			MaxRevisions        *int                 `json:"max_revisions"`
			MaxAgentCalls       *int                 `json:"max_agent_calls"`
			MaxTaskTokens       *int64               `json:"max_task_tokens"`
			MaxTaskCostUSD      *float64             `json:"max_task_cost_usd"`
			StageTimeoutSec     *int                 `json:"stage_timeout_sec"`
			StageIdleTimeoutSec *int                 `json:"stage_idle_timeout_sec"`
			StageTimeouts       map[string]int       `json:"stage_timeouts"`
			StageEfforts        map[string]string    `json:"stage_efforts"`
			IgnoreBuildGlobs    []string             `json:"ignore_build_globs"`
			DefaultTestCmd      *string              `json:"default_test_cmd"`
			TestEvidenceRegex   *string              `json:"test_evidence_regex"`
			DevProvider         *partialProviderView `json:"dev_provider"`
			ReviewProvider      *partialProviderView `json:"review_provider"`
			Hooks               *partialHooksView    `json:"hooks"`
		}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&projectView); err != nil {
			return fmt.Errorf("parse config %s: %w", path, err)
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return fmt.Errorf("parse config %s: unexpected trailing content", path)
		}
		if projectView.RunsRoot != nil {
			cfg.RunsRoot = *projectView.RunsRoot
		}
		if projectView.MaxRevisions != nil {
			cfg.MaxRevisions = *projectView.MaxRevisions
		}
		if projectView.MaxAgentCalls != nil {
			cfg.MaxAgentCalls = *projectView.MaxAgentCalls
		}
		if projectView.MaxTaskTokens != nil {
			cfg.MaxTaskTokens = *projectView.MaxTaskTokens
		}
		if projectView.MaxTaskCostUSD != nil {
			cfg.MaxTaskCostUSD = *projectView.MaxTaskCostUSD
		}
		if projectView.StageTimeoutSec != nil {
			cfg.StageTimeoutSec = *projectView.StageTimeoutSec
		}
		if projectView.StageIdleTimeoutSec != nil {
			cfg.StageIdleTimeoutSec = *projectView.StageIdleTimeoutSec
		}
		if len(projectView.StageTimeouts) > 0 {
			if cfg.StageTimeouts == nil {
				cfg.StageTimeouts = make(map[string]int, len(projectView.StageTimeouts))
			}
			for k, v := range projectView.StageTimeouts {
				cfg.StageTimeouts[k] = v
			}
		}
		if len(projectView.StageEfforts) > 0 {
			if cfg.StageEfforts == nil {
				cfg.StageEfforts = make(map[string]string, len(projectView.StageEfforts))
			}
			for k, v := range projectView.StageEfforts {
				cfg.StageEfforts[k] = v
			}
		}
		if projectView.IgnoreBuildGlobs != nil {
			cfg.IgnoreBuildGlobs = projectView.IgnoreBuildGlobs
		}
		if projectView.DefaultTestCmd != nil {
			cfg.DefaultTestCmd = *projectView.DefaultTestCmd
		}
		if projectView.TestEvidenceRegex != nil {
			cfg.TestEvidenceRegex = *projectView.TestEvidenceRegex
		}
		if projectView.DevProvider != nil {
			projectView.DevProvider.mergeInto(&cfg.DevProvider)
		}
		if projectView.ReviewProvider != nil {
			projectView.ReviewProvider.mergeInto(&cfg.ReviewProvider)
		}
		if hooks := projectView.Hooks; hooks != nil {
			if hooks.PreContext != nil {
				cfg.Hooks.PreContext = *hooks.PreContext
			}
			if hooks.PreCodeReview != nil {
				cfg.Hooks.PreCodeReview = *hooks.PreCodeReview
			}
		}
		return nil
	}

	prevDevCLI := cfg.DevProvider.CLI
	prevRevCLI := cfg.ReviewProvider.CLI
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("parse config %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("parse config %s: unexpected trailing content", path)
	}
	resetChangedProviderFields(prevDevCLI, &cfg.DevProvider, data, "dev_provider")
	resetChangedProviderFields(prevRevCLI, &cfg.ReviewProvider, data, "review_provider")
	return nil
}

// resetChangedProviderFields clears CLI-specific transport, model, executable, and permission
// fields inherited from a previous adapter whenever CLI changes and the incoming file did not
// explicitly set those fields.
func resetChangedProviderFields(prevCLI string, dst *ProviderConfig, data []byte, section string) {
	if strings.EqualFold(strings.TrimSpace(prevCLI), strings.TrimSpace(dst.CLI)) {
		return
	}
	if !jsonHasNestedKey(data, section, "command") {
		dst.Command = nil
	}
	if !jsonHasNestedKey(data, section, "provider") {
		dst.Provider = ""
	}
	if !jsonHasNestedKey(data, section, "model") {
		dst.Model = ""
	}
	if !jsonHasNestedKey(data, section, "sandbox") {
		dst.Sandbox = ""
	}
	if !jsonHasNestedKey(data, section, "mode") {
		dst.Mode = ""
	}
	if !jsonHasNestedKey(data, section, "allowed_tools") {
		dst.AllowedTools = ""
	}
	if !jsonHasNestedKey(data, section, "disallowed_tools") {
		dst.DisallowedTools = ""
	}
}

func jsonHasNestedKey(data []byte, section, field string) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return false
	}
	for k, raw := range top {
		if !strings.EqualFold(k, section) {
			continue
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(raw, &nested); err != nil {
			return false
		}
		for nk := range nested {
			if strings.EqualFold(nk, field) {
				return true
			}
		}
	}
	return false
}

// partialProviderView captures only the provider fields actually present in a project file, so
// unset fields keep the merged (default/global) values instead of being zeroed.
// Command is structurally omitted so a project-level .fuga.json can never override executables (ADR-004).
type partialProviderView struct {
	CLI             *string  `json:"cli"`
	Provider        *string  `json:"provider"`
	Model           *string  `json:"model"`
	Sandbox         *string  `json:"sandbox"`
	Mode            *string  `json:"mode"`
	AllowedTools    *string  `json:"allowed_tools"`
	DisallowedTools *string  `json:"disallowed_tools"`
	MaxBudgetUSD    *float64 `json:"max_budget_usd"`
	Effort          *string  `json:"effort"`
}

func (p partialProviderView) mergeInto(dst *ProviderConfig) {
	if p.CLI != nil {
		if !strings.EqualFold(strings.TrimSpace(dst.CLI), strings.TrimSpace(*p.CLI)) {
			// Changing CLI must never inherit another adapter's executable, upstream, model, or tool/sandbox flags.
			dst.Command = nil
			dst.Provider = ""
			dst.Model = ""
			dst.Sandbox = ""
			dst.Mode = ""
			dst.AllowedTools = ""
			dst.DisallowedTools = ""
		}
		dst.CLI = *p.CLI
	}
	if p.Provider != nil {
		dst.Provider = *p.Provider
	}
	if p.Model != nil {
		dst.Model = *p.Model
	}
	if p.Sandbox != nil {
		dst.Sandbox = *p.Sandbox
	}
	if p.Mode != nil {
		dst.Mode = *p.Mode
	}
	if p.AllowedTools != nil {
		dst.AllowedTools = *p.AllowedTools
	}
	if p.DisallowedTools != nil {
		dst.DisallowedTools = *p.DisallowedTools
	}
	if p.MaxBudgetUSD != nil {
		dst.MaxBudgetUSD = *p.MaxBudgetUSD
	}
	if p.Effort != nil {
		dst.Effort = *p.Effort
	}
}

func rejectProjectProviderCommand(path, section string, raw json.RawMessage) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil // let the strict decoder report malformed JSON
	}
	for k := range fields {
		if strings.EqualFold(k, "command") {
			return fmt.Errorf("parse config %s: project-level .fuga.json must not declare %s.%s (custom executable commands are global-only; see ADR-004)", path, section, k)
		}
	}
	return nil
}

// applyRemoteEnvOverrides applies FUGA_FEISHU_APP_ID/APP_SECRET/NOTIFY_CHAT_ID environment variables
// over the merged global config. These overrides only affect the global RemoteConfig; project-level
// .fuga.json cannot declare remote settings at all. (FUGA_SERVE_TOKEN is consumed by the serve auth
// layer, not here.)
func applyRemoteEnvOverrides(rc *RemoteConfig) {
	if v := strings.TrimSpace(os.Getenv("FUGA_FEISHU_APP_ID")); v != "" {
		rc.Feishu.AppID = v
	}
	if v := strings.TrimSpace(os.Getenv("FUGA_FEISHU_APP_SECRET")); v != "" {
		rc.Feishu.AppSecret = v
	}
	if v := strings.TrimSpace(os.Getenv("FUGA_FEISHU_NOTIFY_CHAT_ID")); v != "" {
		rc.Feishu.NotifyChatID = v
	}
}

// Validate checks bounds and invariants on a Config.
func (c Config) Validate() error {
	if err := c.Remote.Feishu.Discussion.validate(c.Remote.AllowedRepos); err != nil {
		return err
	}
	if c.MaxRevisions < 0 || c.MaxRevisions > 2 {
		return fmt.Errorf("invalid max_revisions %d: must be 0, 1, or 2", c.MaxRevisions)
	}
	if c.MaxAgentCalls <= 0 {
		return fmt.Errorf("invalid max_agent_calls %d: must be a positive integer", c.MaxAgentCalls)
	}
	if c.MaxTaskTokens < 0 {
		return fmt.Errorf("invalid max_task_tokens %d: must be >= 0", c.MaxTaskTokens)
	}
	if math.IsNaN(c.MaxTaskCostUSD) || math.IsInf(c.MaxTaskCostUSD, 0) || c.MaxTaskCostUSD < 0 {
		return fmt.Errorf("invalid max_task_cost_usd %v: must be finite and >= 0", c.MaxTaskCostUSD)
	}
	if c.StageTimeoutSec <= 0 {
		return fmt.Errorf("invalid stage_timeout_sec %d: must be a positive integer", c.StageTimeoutSec)
	}
	if c.StageIdleTimeoutSec < 0 {
		return fmt.Errorf("invalid stage_idle_timeout_sec %d: must be >= 0", c.StageIdleTimeoutSec)
	}
	if err := validateStageTimeouts(c.StageTimeouts); err != nil {
		return err
	}
	if err := validateStageEfforts(c.StageEfforts); err != nil {
		return err
	}
	if strings.TrimSpace(c.DevProvider.CLI) == "" {
		return errors.New("invalid dev_provider.cli: must not be empty")
	}
	if strings.TrimSpace(c.ReviewProvider.CLI) == "" {
		return errors.New("invalid review_provider.cli: must not be empty")
	}
	if err := validateProviderBudget("dev_provider", c.DevProvider); err != nil {
		return err
	}
	if err := ValidateProviderUpstream("dev_provider", c.DevProvider); err != nil {
		return err
	}
	if err := validateProviderBudget("review_provider", c.ReviewProvider); err != nil {
		return err
	}
	if err := ValidateProviderUpstream("review_provider", c.ReviewProvider); err != nil {
		return err
	}
	if c.TestEvidenceRegex != "" {
		if _, err := regexp.Compile(c.TestEvidenceRegex); err != nil {
			return fmt.Errorf("invalid test_evidence_regex %q: %w", c.TestEvidenceRegex, err)
		}
	}
	if c.Remote.PollInterval != 0 && (c.Remote.PollInterval < MinPollIntervalMS || c.Remote.PollInterval > MaxPollIntervalMS) {
		return fmt.Errorf("invalid remote.poll_interval_ms %d: must be within [%d, %d]", c.Remote.PollInterval, MinPollIntervalMS, MaxPollIntervalMS)
	}
	if err := validateAllowedRepos(c.Remote.AllowedRepos); err != nil {
		return err
	}
	if err := validateHooks("pre_context", c.Hooks.PreContext); err != nil {
		return err
	}
	return validateHooks("pre_code_review", c.Hooks.PreCodeReview)
}

var validTimeoutStages = map[string]bool{
	"design":        true,
	"design-review": true,
	"dev":           true,
	"review":        true,
	"test":          true,
}

var validEffortStages = map[string]bool{
	"design":        true,
	"design-review": true,
	"dev":           true,
	"review":        true,
}

var validEffortLevels = map[string]bool{
	"low":    true,
	"medium": true,
	"high":   true,
}

func validateStageTimeouts(m map[string]int) error {
	for stage, sec := range m {
		if !validTimeoutStages[stage] {
			return fmt.Errorf("invalid stage_timeouts key %q: must be one of design, design-review, dev, review, test", stage)
		}
		if sec <= 0 {
			return fmt.Errorf("invalid stage_timeouts[%q] %d: must be a positive integer", stage, sec)
		}
	}
	return nil
}

func validateStageEfforts(m map[string]string) error {
	for stage, eff := range m {
		if !validEffortStages[stage] {
			return fmt.Errorf("invalid stage_efforts key %q: must be one of design, design-review, dev, review", stage)
		}
		norm := strings.ToLower(strings.TrimSpace(eff))
		if !validEffortLevels[norm] {
			return fmt.Errorf("invalid stage_efforts[%q] %q: must be low, medium, or high", stage, eff)
		}
	}
	return nil
}

func validateProviderBudget(name string, p ProviderConfig) error {
	if len(p.Command) > 0 && strings.TrimSpace(p.Command[0]) == "" {
		return fmt.Errorf("invalid %s.command: executable path must not be empty", name)
	}
	if math.IsNaN(p.MaxBudgetUSD) || math.IsInf(p.MaxBudgetUSD, 0) || p.MaxBudgetUSD < 0 {
		return fmt.Errorf("invalid %s.max_budget_usd %v: must be finite and >= 0", name, p.MaxBudgetUSD)
	}
	if norm := strings.ToLower(strings.TrimSpace(p.Effort)); norm != "" && !validEffortLevels[norm] {
		return fmt.Errorf("invalid %s.effort %q: must be low, medium, or high", name, p.Effort)
	}
	return nil
}

func validateAllowedRepos(repos map[string]string) error {
	if len(repos) == 0 {
		return nil
	}
	aliases := make([]string, 0, len(repos))
	for alias := range repos {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	seen := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		if !repoAliasRE.MatchString(alias) {
			return fmt.Errorf("invalid remote.allowed_repos alias %q: must match %s", alias, repoAliasRE.String())
		}
		lower := strings.ToLower(alias)
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("duplicate remote.allowed_repos alias %q (conflicts with %q case-insensitively)", alias, prev)
		}
		seen[lower] = alias

		absPath, err := ExpandPath(repos[alias])
		if err != nil {
			return fmt.Errorf("invalid remote.allowed_repos[%q]: %w", alias, err)
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return fmt.Errorf("invalid remote.allowed_repos[%q] path %q: %w", alias, absPath, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("invalid remote.allowed_repos[%q] path %q: must be a directory", alias, absPath)
		}
	}
	return nil
}

// ExpandPath trims whitespace, expands a leading "~" or "~/", and returns a cleaned absolute path.
func ExpandPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("path must not be empty")
	}
	expanded := trimmed
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve user home directory: %w", err)
		}
		expanded, err = expandTilde(trimmed, homeDir)
		if err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path %q: %w", raw, err)
	}
	return filepath.Clean(abs), nil
}

func validateHooks(stage string, hooks []HookSpec) error {
	seen := make(map[string]bool, len(hooks))
	for i, hook := range hooks {
		var problem string
		name := strings.ToLower(hook.Name)
		switch {
		case !hookNameRE.MatchString(hook.Name):
			problem = "name must match " + hookNameRE.String()
		case seen[name]:
			problem = "duplicate name (case-insensitive)"
		case strings.TrimSpace(hook.Cmd) == "":
			problem = "cmd must not be empty"
		case hook.TimeoutSec < 0 || hook.TimeoutSec > MaxHookTimeoutSec:
			problem = fmt.Sprintf("timeout_sec must be 0 or within [1, %d]", MaxHookTimeoutSec)
		case hook.MaxOutputBytes != 0 && (hook.MaxOutputBytes < 256 || hook.MaxOutputBytes > MaxHookMaxOutputBytes):
			problem = fmt.Sprintf("max_output_bytes must be 0 or within [256, %d]", MaxHookMaxOutputBytes)
		case hook.OnError != "" && hook.OnError != HookOnErrorWarn && hook.OnError != HookOnErrorFail:
			problem = `on_error must be "warn" or "fail" (empty defaults to "warn")`
		}
		if problem != "" {
			return fmt.Errorf("invalid hooks.%s[%d] (%q): %s", stage, i, hook.Name, problem)
		}
		seen[name] = true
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
