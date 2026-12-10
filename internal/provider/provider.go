package provider

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"fuga/internal/config"
)

// Role identifies the workflow responsibility assigned to a provider.
type Role string

const (
	RoleDev    Role = "dev"
	RoleReview Role = "review"
)

// RoleCapabilities declares the verified execution boundaries supported by a provider adapter.
type RoleCapabilities struct {
	CanWriteWorkspace    bool
	CanReadOnlyReview    bool
	SupportsMaxBudgetUSD bool
	SupportsEffort       bool
}

// AttemptBudget carries provider-agnostic per-attempt guardrails and reasoning effort.
// Adapters map supported fields to native CLI flags and leave unsupported fields to engine guards.
type AttemptBudget struct {
	MaxBudgetUSD float64
	Effort       string
}

// ModelIdentity captures the model identity verified from trusted runtime metadata.
// It must never be populated from prompt text, model self-report, or hook output.
type ModelIdentity struct {
	CLI            string `json:"cli"`
	Version        string `json:"version"`
	RequestedModel string `json:"requested_model"`
	RawModel       string `json:"raw_model"`
	ActualModel    string `json:"actual_model"`
	MetadataSource string `json:"metadata_source"`
}

// Usage captures nullable token and cost metrics. Nil means unknown (JSON null), never 0.
type Usage struct {
	TokensUsed *int64
	CostUSD    *float64
}

// ProbeRequest configures a read-only identity probe invocation.
type ProbeRequest struct {
	WorkDir        string
	AttemptDir     string
	AttemptID      string
	RequestedModel string
	OnStart        func(pid, pgid int) error
}

// RunRequest configures a single stage provider invocation.
type RunRequest struct {
	Role             Role
	WorkDir          string
	AttemptDir       string
	OutputPath       string
	AttemptID        string
	Prompt           string
	OutputSchemaJSON string // optional strict JSON Schema enforced by CLI adapters that support it (codex/claude)
	RequestedModel   string
	Budget           AttemptBudget
	IdleTimeout      time.Duration
	OnStart          func(pid, pgid int) error
	OnEvent          func(ev StreamEvent)
}

// RunResult returns normalized provider output, runtime model identity, and nullable usage.
type RunResult struct {
	Identity   ModelIdentity
	SessionID  string
	OutputText string
	OutputPath string
	RawLogPath string
	Usage      Usage
	ExitCode   int
	DurationMS int64
}

// Provider abstracts a registered Coding Agent CLI backend.
type Provider interface {
	Name() string
	Capabilities() RoleCapabilities
	Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error)
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// Factory constructs a Provider for a specific role and provider config.
type Factory func(role Role, cfg config.ProviderConfig) (Provider, error)

// Admission errors returned when backend selection, capability, version, or permission checks fail.
var (
	ErrUnknownProvider    = errors.New("unknown provider cli")
	ErrRoleNotSupported   = errors.New("provider does not support requested role")
	ErrUnsafePermissions  = errors.New("unsafe or unverified provider permissions")
	ErrUnsupportedVersion = errors.New("unsupported provider cli version")
)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register registers a provider factory under a normalized lowercase CLI name.
func Register(name string, f Factory) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || f == nil {
		panic("provider.Register: name and factory must be non-empty")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[key] = f
}

// RegisteredNames returns all registered provider CLI names.
func RegisteredNames() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for k := range registry {
		names = append(names, k)
	}
	return names
}

// NewFromConfig resolves a registered provider for role and enforces role-capability admission.
func NewFromConfig(role Role, cfg config.ProviderConfig) (Provider, error) {
	if role != RoleDev && role != RoleReview {
		return nil, fmt.Errorf("%w: invalid role %q", ErrRoleNotSupported, role)
	}
	key := strings.ToLower(strings.TrimSpace(cfg.CLI))
	if key == "" {
		return nil, fmt.Errorf("%w: cli name is empty", ErrUnknownProvider)
	}

	registryMu.RLock()
	factory, ok := registry[key]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownProvider, cfg.CLI)
	}

	p, err := factory(role, cfg)
	if err != nil {
		return nil, err
	}
	if err := ValidateRoleAdmission(p, role); err != nil {
		return nil, err
	}
	return p, nil
}

// ValidateRoleAdmission checks that p declares capability for role.
func ValidateRoleAdmission(p Provider, role Role) error {
	if p == nil {
		return fmt.Errorf("%w: provider is nil", ErrRoleNotSupported)
	}
	caps := p.Capabilities()
	switch role {
	case RoleDev:
		if !caps.CanWriteWorkspace {
			return fmt.Errorf("%w: provider %q is read-only and cannot be assigned to dev role", ErrRoleNotSupported, p.Name())
		}
	case RoleReview:
		if !caps.CanReadOnlyReview {
			return fmt.Errorf("%w: provider %q cannot be assigned to read-only review role", ErrRoleNotSupported, p.Name())
		}
	default:
		return fmt.Errorf("%w: unknown role %q", ErrRoleNotSupported, role)
	}
	return nil
}

type semver struct {
	major int
	minor int
	patch int
}

var semverRe = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

func parseSemver(text string) (semver, bool) {
	m := semverRe.FindStringSubmatch(text)
	if len(m) != 4 {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return semver{}, false
	}
	return semver{major: maj, minor: min, patch: pat}, true
}

func (v semver) atLeast(min semver) bool {
	if v.major != min.major {
		return v.major > min.major
	}
	if v.minor != min.minor {
		return v.minor > min.minor
	}
	return v.patch >= min.patch
}

func checkMinVersion(cliName, rawVersion string, min semver) error {
	trimmed := strings.TrimSpace(rawVersion)
	got, ok := parseSemver(trimmed)
	if !ok {
		return fmt.Errorf("%w: %s version %q cannot be parsed", ErrUnsupportedVersion, cliName, trimmed)
	}
	if !got.atLeast(min) {
		return fmt.Errorf("%w: %s version %q is below minimum %d.%d.%d", ErrUnsupportedVersion, cliName, trimmed, min.major, min.minor, min.patch)
	}
	return nil
}

const probePromptText = "Reply with OK only. Do not modify any files or run any commands."

// resolveProviderCommand returns the executable and optional fixed prefix arguments, preferring
// global cfg.Command over defaultBin.
func resolveProviderCommand(defaultBin string, cmd []string) (string, []string) {
	if len(cmd) > 0 && strings.TrimSpace(cmd[0]) != "" {
		bin := strings.TrimSpace(cmd[0])
		if len(cmd) > 1 {
			prefix := make([]string, len(cmd)-1)
			copy(prefix, cmd[1:])
			return bin, prefix
		}
		return bin, nil
	}
	return defaultBin, nil
}
