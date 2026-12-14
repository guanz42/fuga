package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fuga/internal/config"
)

func TestReviewAdaptersStartFreshSessions(t *testing.T) {
	codex := buildCodexExecArgs("read-only", "", "findings.json", "", AttemptBudget{})
	claude := buildClaudeArgs("Edit,Write,Bash", "", "", AttemptBudget{})
	if !slices.Contains(codex, "--ephemeral") || !slices.Contains(claude, "--no-session-persistence") ||
		slices.Contains(codex, "resume") || slices.Contains(claude, "--resume") || slices.Contains(claude, "--continue") {
		t.Fatalf("review must start fresh: codex=%v claude=%v", codex, claude)
	}
}

func TestAttemptBudgetAndCapabilities(t *testing.T) {
	devP, err := NewFromConfig(RoleDev, config.ProviderConfig{
		CLI:    "codex",
		Effort: "medium",
	})
	if err != nil {
		t.Fatalf("codex dev: %v", err)
	}
	if !devP.Capabilities().SupportsEffort || devP.Capabilities().SupportsMaxBudgetUSD {
		t.Fatalf("codex capabilities unexpected: %+v", devP.Capabilities())
	}

	revP, err := NewFromConfig(RoleReview, config.ProviderConfig{
		CLI:          "claude",
		MaxBudgetUSD: 2.5,
		Effort:       "low",
	})
	if err != nil {
		t.Fatalf("claude review: %v", err)
	}
	if !revP.Capabilities().SupportsEffort || !revP.Capabilities().SupportsMaxBudgetUSD {
		t.Fatalf("claude capabilities unexpected: %+v", revP.Capabilities())
	}

	claudeArgs := buildClaudeArgs("Edit,Write,Bash", "sonnet", `{"type":"object"}`, AttemptBudget{MaxBudgetUSD: 1.75, Effort: "medium"})
	if !slices.Contains(claudeArgs, "--json-schema") || !slices.Contains(claudeArgs, `{"type":"object"}`) {
		t.Fatalf("claude args missing --json-schema: %v", claudeArgs)
	}
	if !slices.Contains(claudeArgs, "--max-budget-usd") || !slices.Contains(claudeArgs, "1.75") {
		t.Fatalf("claude args missing --max-budget-usd 1.75: %v", claudeArgs)
	}
	if !slices.Contains(claudeArgs, "--effort") || !slices.Contains(claudeArgs, "medium") {
		t.Fatalf("claude args missing --effort medium: %v", claudeArgs)
	}

	codexArgs := buildCodexExecArgs("workspace-write", "gpt-6.2-sol", "out.md", "/tmp/schema.json", AttemptBudget{MaxBudgetUSD: 3.0, Effort: "low"})
	if !slices.Contains(codexArgs, "--output-schema") || !slices.Contains(codexArgs, "/tmp/schema.json") {
		t.Fatalf("codex args missing --output-schema: %v", codexArgs)
	}
	if !slices.Contains(codexArgs, "-c") || !slices.Contains(codexArgs, `model_reasoning_effort="low"`) {
		t.Fatalf("codex args missing reasoning effort config: %v", codexArgs)
	}
	if slices.Contains(codexArgs, "--max-budget-usd") {
		t.Fatalf("codex args must not emit unsupported --max-budget-usd: %v", codexArgs)
	}

	merged := resolveAttemptBudget(
		AttemptBudget{MaxBudgetUSD: 2.0, Effort: "high"},
		AttemptBudget{Effort: "low"},
	)
	if merged.MaxBudgetUSD != 2.0 || merged.Effort != "low" {
		t.Fatalf("resolveAttemptBudget unexpected: %+v", merged)
	}
}

func TestRoleAdmissionAndPermissions(t *testing.T) {
	// Claude is read-only: assigning to RoleDev must fail before execution.
	if _, err := NewFromConfig(RoleDev, config.ProviderConfig{
		CLI:             "claude",
		DisallowedTools: "Edit,Write,Bash",
	}); !errors.Is(err, ErrRoleNotSupported) {
		t.Fatalf("claude as RoleDev: got err=%v, want ErrRoleNotSupported", err)
	}

	// Claude review missing Bash must be blocked.
	if _, err := NewFromConfig(RoleReview, config.ProviderConfig{
		CLI:             "claude",
		DisallowedTools: "Edit,Write",
	}); !errors.Is(err, ErrUnsafePermissions) {
		t.Fatalf("claude missing Bash: got err=%v, want ErrUnsafePermissions", err)
	}

	// Codex dev with danger-full-access must be blocked.
	if _, err := NewFromConfig(RoleDev, config.ProviderConfig{
		CLI:     "codex",
		Sandbox: "danger-full-access",
	}); !errors.Is(err, ErrUnsafePermissions) {
		t.Fatalf("codex danger-full-access: got err=%v, want ErrUnsafePermissions", err)
	}

	// Codex review with workspace-write must be blocked.
	if _, err := NewFromConfig(RoleReview, config.ProviderConfig{
		CLI:     "codex",
		Sandbox: "workspace-write",
	}); !errors.Is(err, ErrUnsafePermissions) {
		t.Fatalf("codex review workspace-write: got err=%v, want ErrUnsafePermissions", err)
	}

	// Valid default combinations must succeed.
	devP, err := NewFromConfig(RoleDev, config.ProviderConfig{CLI: "codex"})
	if err != nil {
		t.Fatalf("valid codex dev: %v", err)
	}
	if !devP.Capabilities().CanWriteWorkspace {
		t.Fatalf("codex dev should declare CanWriteWorkspace=true")
	}

	revP, err := NewFromConfig(RoleReview, config.ProviderConfig{CLI: "claude"})
	if err != nil {
		t.Fatalf("valid claude review: %v", err)
	}
	if revP.Capabilities().CanWriteWorkspace || !revP.Capabilities().CanReadOnlyReview {
		t.Fatalf("claude review capabilities unexpected: %+v", revP.Capabilities())
	}

	// Unknown provider CLI must fail.
	if _, err := NewFromConfig(RoleReview, config.ProviderConfig{CLI: "nonexistent-cli"}); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("unknown provider: got err=%v, want ErrUnknownProvider", err)
	}
}

func TestNormalizeAndAssertHeterogeneous(t *testing.T) {
	if got := NormalizeModelID("workbuddy/deepseek-v4.1-flash[1m]"); got != "deepseek-v4.1-flash" {
		t.Fatalf("NormalizeModelID = %q, want deepseek-v4.1-flash", got)
	}
	if got := NormalizeModelID("  OpenAI/GPT-6.2-Sol[200k] "); got != "gpt-6.2-sol" {
		t.Fatalf("NormalizeModelID = %q, want gpt-6.2-sol", got)
	}

	// Distinct known models pass.
	if err := AssertHeterogeneous("gpt-6.2-sol", "workbuddy/deepseek-v4.1-flash[1m]"); err != nil {
		t.Fatalf("distinct models failed: %v", err)
	}

	// Same underlying model behind different routing prefix / context window must be rejected.
	if err := AssertHeterogeneous("deepseek-v4.1-flash", "workbuddy/deepseek-v4.1-flash[1m]"); !errors.Is(err, ErrSameModelIdentity) {
		t.Fatalf("same normalized model: got %v, want ErrSameModelIdentity", err)
	}

	// Empty/unknown model must be rejected.
	if err := AssertHeterogeneous("gpt-6.2-sol", ""); !errors.Is(err, ErrUnknownModelIdentity) {
		t.Fatalf("empty review model: got %v, want ErrUnknownModelIdentity", err)
	}

	// VerifyRuntimeIdentity catches drift, same-as-peer, and missing source.
	if err := VerifyRuntimeIdentity(ModelIdentity{ActualModel: "gpt-6.2-sol", MetadataSource: "codex_header"}, "gpt-6.2-sol", "deepseek-v4.1-flash"); err != nil {
		t.Fatalf("matching runtime identity failed: %v", err)
	}
	if err := VerifyRuntimeIdentity(ModelIdentity{ActualModel: "gpt-6.3", MetadataSource: "codex_header"}, "gpt-6.2-sol", "deepseek-v4.1-flash"); !errors.Is(err, ErrModelIdentityDrifted) {
		t.Fatalf("drifted model: got %v, want ErrModelIdentityDrifted", err)
	}
	if err := VerifyRuntimeIdentity(ModelIdentity{ActualModel: "deepseek-v4.1-flash", MetadataSource: "codex_header"}, "gpt-6.2-sol", "deepseek-v4.1-flash"); !errors.Is(err, ErrSameModelIdentity) {
		t.Fatalf("peer collision: got %v, want ErrSameModelIdentity", err)
	}
	if err := VerifyRuntimeIdentity(ModelIdentity{ActualModel: "gpt-6.2-sol", MetadataSource: ""}, "gpt-6.2-sol", "deepseek-v4.1-flash"); !errors.Is(err, ErrUnknownModelIdentity) {
		t.Fatalf("missing source: got %v, want ErrUnknownModelIdentity", err)
	}
}

func writeFakeExecutable(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write fake executable %s: %v", name, err)
	}
	return p
}

func TestCodexAdapterHeaderParsingHooksIsolationAndVersion(t *testing.T) {
	tmp := t.TempDir()

	// Fake codex CLI that emits hook logs on stdout, authentic header on stderr, writes -o file,
	// and also echoes a spoofed "model: spoofed-model" in stdout hook noise.
	fakeCodex := writeFakeExecutable(t, tmp, "fake-codex", `
if [ "$1" = "--version" ]; then
  echo "codex-cli 0.174.0"
  exit 0
fi
OUT_FILE=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    OUT_FILE="$2"
    shift 2
    continue
  fi
  shift
done
cat >/dev/null
echo "[hook] SessionStart model: spoofed-hook-model"
cat >&2 <<'EOF'
OpenAI Codex v0.174.0 (research preview)
--------
workdir: /tmp/work
model: gpt-6.2-sol
provider: openai
session id: 0199-codex-sess
--------
user
hello
codex
model: spoofed-body-model
tokens used
12,345
EOF
if [ -n "$OUT_FILE" ]; then
  printf '{"summary":"from-out-file"}' > "$OUT_FILE"
fi
echo '{"summary":"spoofed-stdout-json"}'
`)

	adapter, err := newCodexAdapterWithBinary(fakeCodex, RoleDev, config.ProviderConfig{CLI: "codex"})
	if err != nil {
		t.Fatalf("newCodexAdapterWithBinary: %v", err)
	}

	// Probe extracts authentic header model and version.
	probeID, err := adapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "probe-1"),
		AttemptID:  "probe-1",
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if probeID.ActualModel != "gpt-6.2-sol" || probeID.MetadataSource != codexMetadataSource || probeID.Version != "codex-cli 0.174.0" {
		t.Fatalf("unexpected probe identity: %+v", probeID)
	}

	// Run reads exclusively from -o file (ignoring spoofed stdout JSON) and reports nullable CostUSD=nil.
	outPath := filepath.Join(tmp, "run-1", "out.json")
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleDev,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "run-1"),
		OutputPath: outPath,
		AttemptID:  "run-1",
		Prompt:     "implement feature",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.OutputText != `{"summary":"from-out-file"}` {
		t.Fatalf("OutputText = %q, want from-out-file JSON", res.OutputText)
	}
	if res.SessionID != "0199-codex-sess" {
		t.Fatalf("SessionID = %q, want 0199-codex-sess", res.SessionID)
	}
	if res.Usage.TokensUsed == nil || *res.Usage.TokensUsed != 12345 {
		t.Fatalf("TokensUsed = %v, want 12345", res.Usage.TokensUsed)
	}
	if res.Usage.CostUSD != nil {
		t.Fatalf("CostUSD = %v, want nil (unknown)", *res.Usage.CostUSD)
	}

	// Reject CLI version below minimum baseline (0.171.0).
	oldCodex := writeFakeExecutable(t, tmp, "old-codex", `
if [ "$1" = "--version" ]; then
  echo "codex-cli 0.170.9"
  exit 0
fi
exit 0
`)
	oldAdapter, _ := newCodexAdapterWithBinary(oldCodex, RoleDev, config.ProviderConfig{CLI: "codex"})
	if _, err := oldAdapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "probe-old"),
	}); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("old codex version: got err=%v, want ErrUnsupportedVersion", err)
	}
}

func TestClaudeReadOnlyAdapterEnvelopeAndAmbiguousModelUsage(t *testing.T) {
	tmp := t.TempDir()

	// Valid single-model envelope with leading hook noise.
	fakeClaude := writeFakeExecutable(t, tmp, "fake-claude", `
if [ "$1" = "--version" ]; then
  echo "2.1.336 (Claude Code)"
  exit 0
fi
cat >/dev/null
echo "hook notice: ignoring non-json line"
echo '{"type":"result","result":"{\"summary\":\"ok\"}","session_id":"sess-claude-1","total_cost_usd":0.042,"usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":25},"modelUsage":{"workbuddy/deepseek-v4.1-flash[1m]":{"inputTokens":100}}}'
`)

	adapter, err := newClaudeReadOnlyAdapterWithBinary(fakeClaude, RoleReview, config.ProviderConfig{
		CLI:             "claude",
		DisallowedTools: "Edit,Write,Bash",
	})
	if err != nil {
		t.Fatalf("newClaudeReadOnlyAdapterWithBinary: %v", err)
	}

	id, err := adapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "claude-probe"),
	})
	if err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	if id.RawModel != "workbuddy/deepseek-v4.1-flash[1m]" || id.ActualModel != "deepseek-v4.1-flash" || id.MetadataSource != claudeMetadataSource {
		t.Fatalf("unexpected claude probe identity: %+v", id)
	}

	outPath := filepath.Join(tmp, "claude-run", "findings.json")
	res, err := adapter.Run(context.Background(), RunRequest{
		Role:       RoleReview,
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "claude-run"),
		OutputPath: outPath,
		Prompt:     "review code",
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.OutputText != `{"summary":"ok"}` {
		t.Fatalf("OutputText = %q", res.OutputText)
	}
	if res.SessionID != "sess-claude-1" {
		t.Fatalf("SessionID = %q", res.SessionID)
	}
	if res.Usage.TokensUsed == nil || *res.Usage.TokensUsed != 175 {
		t.Fatalf("TokensUsed = %v, want 175", res.Usage.TokensUsed)
	}
	if res.Usage.CostUSD == nil || *res.Usage.CostUSD != 0.042 {
		t.Fatalf("CostUSD = %v, want 0.042", res.Usage.CostUSD)
	}

	// Ambiguous multi-model modelUsage and missing cost must yield unknown identity & nil cost.
	multiClaude := writeFakeExecutable(t, tmp, "multi-claude", `
if [ "$1" = "--version" ]; then
  echo "2.1.336 (Claude Code)"
  exit 0
fi
cat >/dev/null
echo '{"type":"result","result":"ok","session_id":"s2","modelUsage":{"model-a":{},"model-b":{}}}'
`)
	multiAdapter, _ := newClaudeReadOnlyAdapterWithBinary(multiClaude, RoleReview, config.ProviderConfig{CLI: "claude"})
	multiID, err := multiAdapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "claude-multi"),
	})
	if err != nil {
		t.Fatalf("multi Probe returned unexpected exec err: %v", err)
	}
	if multiID.ActualModel != "" || multiID.MetadataSource != "" {
		t.Fatalf("multi-model modelUsage must be treated as unknown, got %+v", multiID)
	}

	// Self-reported model in body without trusted header must remain unknown.
	if h := parseCodexHeader([]byte("model: self-reported-in-body\n"), []byte("model: self-reported-stdout\n")); h.model != "" {
		t.Fatalf("body text without OpenAI Codex banner must not be trusted: %+v", h)
	}

	// Reject Claude version below 2.1.332.
	oldClaude := writeFakeExecutable(t, tmp, "old-claude", `
if [ "$1" = "--version" ]; then
  echo "2.1.331 (Claude Code)"
  exit 0
fi
exit 0
`)
	oldAdapter, _ := newClaudeReadOnlyAdapterWithBinary(oldClaude, RoleReview, config.ProviderConfig{CLI: "claude"})
	if _, err := oldAdapter.Probe(context.Background(), ProbeRequest{
		WorkDir:    tmp,
		AttemptDir: filepath.Join(tmp, "claude-old"),
	}); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("old claude version: got %v, want ErrUnsupportedVersion", err)
	}

	// Verify raw log artifact exists and is offline-readable.
	if raw, err := os.ReadFile(res.RawLogPath); err != nil || !strings.Contains(string(raw), "sess-claude-1") {
		t.Fatalf("raw log missing or incomplete: err=%v", err)
	}
}

func TestParseClaudePartialStreamFallbackOnTimeout(t *testing.T) {
	// Simulated stream-json interrupted before final type=result envelope.
	// msg-1 appears twice (thinking + tool_use block) and must be deduplicated,
	// taking the latest usage snapshot for msg-1 plus msg-2.
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"sess-partial-1","model":"workbuddy/deepseek-v4.1-flash[1m]"}`,
		`{"type":"assistant","session_id":"sess-partial-1","message":{"id":"msg-1","model":"workbuddy/deepseek-v4.1-flash","usage":{"input_tokens":1000,"output_tokens":0,"cache_read_input_tokens":200}}}`,
		`{"type":"assistant","session_id":"sess-partial-1","message":{"id":"msg-1","model":"workbuddy/deepseek-v4.1-flash","usage":{"input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":200}}}`,
		`{"type":"assistant","session_id":"sess-partial-1","message":{"id":"msg-2","model":"workbuddy/deepseek-v4.1-flash","usage":{"input_tokens":2000,"output_tokens":100,"cache_creation_input_tokens":50}}}`,
	}, "\n")

	parsed := parseClaudeEnvelope([]byte(stream))
	if parsed.ok || parsed.hasResult {
		t.Fatalf("interrupted stream must not mark ok/hasResult: %+v", parsed)
	}
	if parsed.sessionID != "sess-partial-1" {
		t.Fatalf("sessionID = %q, want sess-partial-1", parsed.sessionID)
	}
	if parsed.actualModel != "" || parsed.rawModel != "" {
		t.Fatalf("interrupted stream without modelUsage must leave model unknown, got %+v", parsed)
	}
	if parsed.costUSD != nil {
		t.Fatalf("interrupted stream without total_cost_usd must keep costUSD=nil, got %v", *parsed.costUSD)
	}
	// msg-1 latest: 1000+50+200 = 1250; msg-2: 2000+100+50 = 2150; total = 3400.
	if parsed.tokensUsed == nil || *parsed.tokensUsed != 3400 {
		t.Fatalf("tokensUsed = %v, want 3400", parsed.tokensUsed)
	}
}

func TestParseClaudeStructuredOutputEnvelope(t *testing.T) {
	line := `{"type":"result","session_id":"sess-struct","result":"","structured_output":{"reviewer_model":"claude-sonnet-4-6","design_hash":"h1","summary":"ok","findings":[]},"total_cost_usd":0.02,"modelUsage":{"claude-sonnet-4-6":{"inputTokens":100}}}`
	parsed := parseClaudeEnvelope([]byte(line))
	if !parsed.ok || !parsed.hasResult {
		t.Fatalf("expected ok & hasResult for structured_output envelope: %+v", parsed)
	}
	if !strings.Contains(parsed.resultText, `"design_hash":"h1"`) {
		t.Fatalf("expected structured_output JSON as resultText, got %q", parsed.resultText)
	}
	if parsed.actualModel != "claude-sonnet-4-6" {
		t.Fatalf("actualModel = %q, want claude-sonnet-4-6", parsed.actualModel)
	}
}

type stubDynamicProvider struct {
	name string
	caps RoleCapabilities
}

func (s stubDynamicProvider) Name() string                                            { return s.name }
func (s stubDynamicProvider) Capabilities() RoleCapabilities                          { return s.caps }
func (s stubDynamicProvider) Probe(context.Context, ProbeRequest) (ModelIdentity, error) { return ModelIdentity{}, nil }
func (s stubDynamicProvider) Run(context.Context, RunRequest) (RunResult, error)      { return RunResult{}, nil }

func TestAgentSpecsMatchRegisteredAdaptersAndDynamicRegistration(t *testing.T) {
	wantNames := config.RegisteredAgentNames()
	gotNames := RegisteredNames()
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("RegisteredNames=%v, want config.RegisteredAgentNames=%v", gotNames, wantNames)
	}

	wantDisc := config.SupportedDiscussionAgents()
	gotDisc := RegisteredDiscussionNames()
	if !slices.Equal(gotDisc, wantDisc) {
		t.Fatalf("RegisteredDiscussionNames=%v, want config.SupportedDiscussionAgents=%v", gotDisc, wantDisc)
	}

	for _, name := range wantNames {
		spec := config.MustLookupAgentSpec(name)
		caps, ok := LookupCapabilities(name)
		if !ok || caps != spec.Capabilities {
			t.Fatalf("adapter %q capabilities mismatch: registry=%+v spec=%+v", name, caps, spec.Capabilities)
		}
		if caps.CanWriteWorkspace {
			p, err := NewFromConfig(RoleDev, config.ProviderConfig{CLI: name})
			if err != nil {
				t.Fatalf("NewFromConfig(RoleDev, %q): %v", name, err)
			}
			if p.Capabilities() != caps {
				t.Fatalf("adapter %q dev Capabilities()=%+v, want %+v", name, p.Capabilities(), caps)
			}
		} else {
			if _, err := NewFromConfig(RoleDev, config.ProviderConfig{CLI: name}); !errors.Is(err, ErrRoleNotSupported) {
				t.Fatalf("adapter %q without CanWriteWorkspace should reject RoleDev, got %v", name, err)
			}
		}
		if caps.CanReadOnlyReview {
			p, err := NewFromConfig(RoleReview, config.ProviderConfig{CLI: name})
			if err != nil {
				t.Fatalf("NewFromConfig(RoleReview, %q): %v", name, err)
			}
			if p.Capabilities() != caps {
				t.Fatalf("adapter %q review Capabilities()=%+v, want %+v", name, p.Capabilities(), caps)
			}
		}
		if !caps.CanRestrictedDiscussion {
			if _, cleared, err := RunDiscussion(context.Background(), config.DiscussionProviderConfig{CLI: name}, RunRequest{}); !cleared || !errors.Is(err, ErrDiscussionNotSupported) {
				t.Fatalf("RunDiscussion(%q) = cleared=%v err=%v, want ErrDiscussionNotSupported", name, cleared, err)
			}
		}
	}

	if _, cleared, err := RunDiscussion(context.Background(), config.DiscussionProviderConfig{CLI: "nonexistent-cli"}, RunRequest{}); !cleared || !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("RunDiscussion(unknown) = cleared=%v err=%v, want ErrUnknownProvider", cleared, err)
	}

	// Registering a new adapter via RegisterAdapter automatically wires both workflow and discussion dispatch.
	const dynName = "mock-unified-agent"
	dynCaps := RoleCapabilities{
		CanWriteWorkspace:       true,
		CanReadOnlyReview:       true,
		CanRestrictedDiscussion: true,
		SupportsOutputSchema:    true,
	}
	RegisterAdapter(AdapterSpec{
		Name:         dynName,
		Capabilities: dynCaps,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return stubDynamicProvider{name: dynName, caps: dynCaps}, nil
		},
		Discussion: func(ctx context.Context, cfg config.DiscussionProviderConfig, req RunRequest) (RunResult, bool, error) {
			return RunResult{
				Identity:   ModelIdentity{CLI: dynName, ActualModel: "mock-m1", MetadataSource: "stub"},
				OutputText: `{"reply":"ok"}`,
			}, true, nil
		},
	})
	t.Cleanup(func() {
		registryMu.Lock()
		delete(registry, dynName)
		registryMu.Unlock()
	})

	p, err := NewFromConfig(RoleDev, config.ProviderConfig{CLI: dynName})
	if err != nil || !p.Capabilities().SupportsOutputSchema || !p.Capabilities().CanRestrictedDiscussion {
		t.Fatalf("dynamic NewFromConfig failed: p=%+v err=%v", p, err)
	}
	res, cleared, err := RunDiscussion(context.Background(), config.DiscussionProviderConfig{CLI: dynName}, RunRequest{})
	if err != nil || !cleared || res.Identity.CLI != dynName || res.OutputText != `{"reply":"ok"}` {
		t.Fatalf("dynamic RunDiscussion failed: res=%+v cleared=%v err=%v", res, cleared, err)
	}
}
