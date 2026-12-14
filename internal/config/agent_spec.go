package config

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// UpstreamMode declares how a provider adapter handles the optional Provider (upstream) field.
type UpstreamMode int

const (
	// UpstreamUnsupported rejects any non-empty Provider upstream field.
	UpstreamUnsupported UpstreamMode = iota
	// UpstreamOptional allows Provider with or without an explicit Model (e.g. dsh).
	UpstreamOptional
	// UpstreamRequiresModel allows Provider only when an explicit Model is also set (e.g. pi).
	UpstreamRequiresModel
)

// AgentCapabilities declares the verified execution and configuration capabilities of an agent CLI.
type AgentCapabilities struct {
	CanWriteWorkspace       bool
	CanReadOnlyReview       bool
	CanRestrictedDiscussion bool
	SupportsMaxBudgetUSD    bool
	SupportsEffort          bool
	SupportsOutputSchema    bool
	Upstream                UpstreamMode
}

// AgentSpec defines the declarative configuration contract for a Coding Agent CLI.
// Runtime execution factories live in internal/provider and stay synchronized with these specs.
type AgentSpec struct {
	Name               string
	Capabilities       AgentCapabilities
	DiscussionDefaults DiscussionProviderConfig
	ValidateDiscussion func(DiscussionProviderConfig) error
}

var (
	agentSpecsMu sync.RWMutex
	agentSpecs   = map[string]AgentSpec{}
)

func init() {
	for _, spec := range []AgentSpec{
		{
			Name: "codex",
			Capabilities: AgentCapabilities{
				CanWriteWorkspace:       true,
				CanReadOnlyReview:       true,
				CanRestrictedDiscussion: true,
				SupportsMaxBudgetUSD:    false,
				SupportsEffort:          true,
				SupportsOutputSchema:    true,
				Upstream:                UpstreamUnsupported,
			},
			DiscussionDefaults: DiscussionProviderConfig{
				Model:  "gpt-6.3-astra",
				Effort: "high",
			},
		},
		{
			Name: "claude",
			Capabilities: AgentCapabilities{
				CanWriteWorkspace:       false,
				CanReadOnlyReview:       true,
				CanRestrictedDiscussion: true,
				SupportsMaxBudgetUSD:    true,
				SupportsEffort:          true,
				SupportsOutputSchema:    true,
				Upstream:                UpstreamUnsupported,
			},
		},
		{
			Name: "agy",
			Capabilities: AgentCapabilities{
				CanWriteWorkspace:       true,
				CanReadOnlyReview:       true,
				CanRestrictedDiscussion: false,
				SupportsMaxBudgetUSD:    false,
				SupportsEffort:          true,
				SupportsOutputSchema:    false,
				Upstream:                UpstreamUnsupported,
			},
		},
		{
			Name: "pi",
			Capabilities: AgentCapabilities{
				CanWriteWorkspace:       true,
				CanReadOnlyReview:       true,
				CanRestrictedDiscussion: true,
				SupportsMaxBudgetUSD:    false,
				SupportsEffort:          true,
				SupportsOutputSchema:    false,
				Upstream:                UpstreamRequiresModel,
			},
			ValidateDiscussion: func(p DiscussionProviderConfig) error {
				_, _, err := p.PiTarget()
				return err
			},
		},
		{
			Name: "dsh",
			Capabilities: AgentCapabilities{
				CanWriteWorkspace:       true,
				CanReadOnlyReview:       true,
				CanRestrictedDiscussion: false,
				SupportsMaxBudgetUSD:    false,
				SupportsEffort:          false,
				SupportsOutputSchema:    false,
				Upstream:                UpstreamOptional,
			},
		},
	} {
		RegisterAgentSpec(spec)
	}
}

// RegisterAgentSpec registers or updates the declarative spec for an agent CLI.
func RegisterAgentSpec(spec AgentSpec) {
	key := strings.ToLower(strings.TrimSpace(spec.Name))
	if key == "" {
		panic("config.RegisterAgentSpec: name must be non-empty")
	}
	spec.Name = key
	agentSpecsMu.Lock()
	defer agentSpecsMu.Unlock()
	agentSpecs[key] = spec
}

// LookupAgentSpec returns the declarative spec registered for cliName.
func LookupAgentSpec(cliName string) (AgentSpec, bool) {
	key := strings.ToLower(strings.TrimSpace(cliName))
	agentSpecsMu.RLock()
	defer agentSpecsMu.RUnlock()
	spec, ok := agentSpecs[key]
	return spec, ok
}

// MustLookupAgentSpec returns the declarative spec for a built-in agent CLI or panics if missing.
func MustLookupAgentSpec(cliName string) AgentSpec {
	spec, ok := LookupAgentSpec(cliName)
	if !ok {
		panic(fmt.Sprintf("config.MustLookupAgentSpec: unknown agent %q", cliName))
	}
	return spec
}

// RegisteredAgentNames returns all registered agent CLI names in sorted order.
func RegisteredAgentNames() []string {
	agentSpecsMu.RLock()
	defer agentSpecsMu.RUnlock()
	names := make([]string, 0, len(agentSpecs))
	for name := range agentSpecs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SupportedDiscussionAgents returns all registered agents capable of restricted discussion in sorted order.
func SupportedDiscussionAgents() []string {
	agentSpecsMu.RLock()
	defer agentSpecsMu.RUnlock()
	var names []string
	for name, spec := range agentSpecs {
		if spec.Capabilities.CanRestrictedDiscussion {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ValidateProviderUpstream validates Provider (upstream) against the target agent's declared capability.
func ValidateProviderUpstream(section string, p ProviderConfig) error {
	if strings.TrimSpace(p.Provider) == "" {
		return nil
	}
	spec, ok := LookupAgentSpec(p.CLI)
	if !ok {
		return nil
	}
	switch spec.Capabilities.Upstream {
	case UpstreamOptional:
		return nil
	case UpstreamRequiresModel:
		if strings.TrimSpace(p.Model) == "" {
			return fmt.Errorf("%s.provider requires an explicit model for %s", section, spec.Name)
		}
		return nil
	default:
		return fmt.Errorf("%s.provider is not supported by %s", section, spec.Name)
	}
}
