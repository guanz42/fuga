package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"fuga/internal/config"
)

var minCodexVersion = semver{major: 0, minor: 171, patch: 0}

const (
	codexMetadataSource = "codex_header"
	versionProbeTimeout = 10 * time.Second
)

// CodexAdapter adapts the local Codex CLI for writable Dev and read-only Review roles.
type CodexAdapter struct {
	binary         string
	role           Role
	sandbox        string
	requestedModel string
	defaultBudget  AttemptBudget
}

func init() {
	RegisterAdapter(AdapterSpec{
		Name:         "codex",
		Capabilities: config.MustLookupAgentSpec("codex").Capabilities,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return NewCodexAdapter(role, cfg)
		},
		Discussion: runCodexDiscussion,
	})
}

// NewCodexAdapter validates role permissions and builds a CodexAdapter.
func NewCodexAdapter(role Role, cfg config.ProviderConfig) (*CodexAdapter, error) {
	bin, _ := resolveProviderCommand("codex", cfg.Command)
	return newCodexAdapterWithBinary(bin, role, cfg)
}

func newCodexAdapterWithBinary(binary string, role Role, cfg config.ProviderConfig) (*CodexAdapter, error) {
	sb := strings.TrimSpace(cfg.Sandbox)
	switch role {
	case RoleDev:
		if sb == "" {
			sb = "workspace-write"
		}
		if sb != "workspace-write" {
			return nil, fmt.Errorf("%w: codex dev role requires sandbox \"workspace-write\", got %q", ErrUnsafePermissions, sb)
		}
	case RoleReview:
		if sb == "" {
			sb = "read-only"
		}
		if sb != "read-only" {
			return nil, fmt.Errorf("%w: codex review role requires sandbox \"read-only\", got %q", ErrUnsafePermissions, sb)
		}
	default:
		return nil, fmt.Errorf("%w: invalid role %q", ErrRoleNotSupported, role)
	}

	return &CodexAdapter{
		binary:         binary,
		role:           role,
		sandbox:        sb,
		requestedModel: strings.TrimSpace(cfg.Model),
		defaultBudget: AttemptBudget{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Effort:       strings.ToLower(strings.TrimSpace(cfg.Effort)),
		},
	}, nil
}

func (c *CodexAdapter) Name() string { return "codex" }

func (c *CodexAdapter) Capabilities() RoleCapabilities {
	return config.MustLookupAgentSpec("codex").Capabilities
}

// Probe checks CLI version admission and runs a read-only codex exec invocation to extract trusted model metadata.
func (c *CodexAdapter) Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error) {
	attemptDir := req.AttemptDir
	if attemptDir == "" {
		return ModelIdentity{}, fmt.Errorf("codex probe: attempt dir is required")
	}
	if err := os.MkdirAll(attemptDir, 0o755); err != nil {
		return ModelIdentity{}, fmt.Errorf("codex probe: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersion(ctx, c.binary, attemptDir)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("codex version probe: %w", err)
	}
	if err := checkMinVersion("codex", versionStr, minCodexVersion); err != nil {
		return ModelIdentity{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = c.requestedModel
	}

	outPath := filepath.Join(attemptDir, "probe-output.txt")
	args := buildCodexExecArgs("read-only", modelReq, outPath, "", AttemptBudget{})
	stdoutPath := filepath.Join(attemptDir, "stdout.log")
	stderrPath := filepath.Join(attemptDir, "stderr.log")

	_, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:       c.binary,
		Args:       args,
		Dir:        req.WorkDir,
		StdinBytes: []byte(probePromptText),
		StdinPath:  filepath.Join(attemptDir, "stdin.txt"),
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, req.OnStart)

	rawLogPath := filepath.Join(attemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	if runErr != nil {
		return ModelIdentity{}, fmt.Errorf("codex probe exec failed: %w", runErr)
	}

	header := parseCodexHeader(stderrBytes, stdoutBytes)
	id := ModelIdentity{
		CLI:            c.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       header.model,
		ActualModel:    NormalizeModelID(header.model),
		MetadataSource: "",
	}
	if id.ActualModel != "" {
		id.MetadataSource = codexMetadataSource
	}
	return id, nil
}

// Run executes Codex in the configured role sandbox and reads the final artifact exclusively from -o <outFile>.
func (c *CodexAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.Role != "" && req.Role != c.role {
		return RunResult{}, fmt.Errorf("%w: codex adapter configured for %q cannot run %q", ErrRoleNotSupported, c.role, req.Role)
	}
	if req.AttemptDir == "" {
		return RunResult{}, fmt.Errorf("codex run: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return RunResult{}, fmt.Errorf("codex run: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersion(ctx, c.binary, req.AttemptDir)
	if err != nil {
		return RunResult{}, fmt.Errorf("codex version check: %w", err)
	}
	if err := checkMinVersion("codex", versionStr, minCodexVersion); err != nil {
		return RunResult{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = c.requestedModel
	}

	outPath := req.OutputPath
	if outPath == "" {
		outPath = filepath.Join(req.AttemptDir, "output.txt")
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return RunResult{}, fmt.Errorf("codex run: create output dir: %w", err)
	}

	var schemaPath string
	if schema := strings.TrimSpace(req.OutputSchemaJSON); schema != "" {
		schemaPath = filepath.Join(req.AttemptDir, "output-schema.json")
		if err := os.WriteFile(schemaPath, []byte(schema+"\n"), 0o644); err != nil {
			return RunResult{}, fmt.Errorf("codex run: write output schema: %w", err)
		}
	}

	budget := resolveAttemptBudget(c.defaultBudget, req.Budget)
	args := buildCodexExecArgs(c.sandbox, modelReq, outPath, schemaPath, budget)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	var onStderrLine func([]byte)
	if req.OnEvent != nil {
		onStderrLine = newCodexStreamHandler(req.OnEvent)
	}

	procRes, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:         c.binary,
		Args:         args,
		Dir:          req.WorkDir,
		StdinBytes:   []byte(req.Prompt),
		StdinPath:    filepath.Join(req.AttemptDir, "stdin.txt"),
		StdoutPath:   stdoutPath,
		StderrPath:   stderrPath,
		OnStderrLine: onStderrLine,
		IdleTimeout:  req.IdleTimeout,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	header := parseCodexHeader(stderrBytes, stdoutBytes)
	tokensUsed := parseCodexTokensUsed(stderrBytes, stdoutBytes)
	id := ModelIdentity{
		CLI:            c.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       header.model,
		ActualModel:    NormalizeModelID(header.model),
	}
	if id.ActualModel != "" {
		id.MetadataSource = codexMetadataSource
	}

	outBytes, _ := os.ReadFile(outPath)
	result := RunResult{
		Identity:   id,
		SessionID:  header.sessionID,
		OutputText: string(outBytes),
		OutputPath: outPath,
		RawLogPath: rawLogPath,
		Usage: Usage{
			TokensUsed: tokensUsed,
			CostUSD:    nil, // Codex CLI does not report USD cost; must remain nil/null.
		},
		ExitCode:   procRes.ExitCode,
		DurationMS: procRes.DurationMS,
	}

	if runErr != nil {
		return result, fmt.Errorf("codex exec failed: %w", runErr)
	}
	return result, nil
}

func buildCodexExecArgs(sandbox, model, outPath, schemaPath string, budget AttemptBudget) []string {
	args := []string{"exec", "-s", sandbox, "--ephemeral"}
	if model != "" {
		args = append(args, "-m", model)
	}
	if effort := strings.ToLower(strings.TrimSpace(budget.Effort)); effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}
	if strings.TrimSpace(schemaPath) != "" {
		args = append(args, "--output-schema", strings.TrimSpace(schemaPath))
	}
	args = append(args, "-o", outPath, "-")
	return args
}

type codexHeader struct {
	model     string
	provider  string
	sessionID string
	sandbox   string
	approval  string
	effort    string
}

// parseCodexHeader extracts model/provider/session id strictly from the first Codex runtime header block:
//
//	OpenAI Codex v0.174.0 (...)
//	--------
//	workdir: ...
//	model: gpt-6.2-sol
//	provider: openai
//	session id: ...
//	--------
//
// It checks stderr first (where Codex emits its runtime banner), then stdout, and strictly ignores
// hook logs or model output appearing outside the header block.
func parseCodexHeader(stderrBytes, stdoutBytes []byte) codexHeader {
	if h := parseCodexHeaderFromStream(string(stderrBytes)); h.model != "" {
		return h
	}
	return parseCodexHeaderFromStream(string(stdoutBytes))
}

func parseCodexHeaderFromStream(text string) codexHeader {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	seenBanner := false
	inHeaderBlock := false
	var h codexHeader

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if !seenBanner {
			if strings.HasPrefix(trimmed, "OpenAI Codex v") {
				seenBanner = true
			}
			continue
		}
		if !inHeaderBlock {
			if isCodexDivider(trimmed) {
				inHeaderBlock = true
				continue
			}
			if trimmed == "" {
				continue
			}
			// Banner not followed by standard divider; reset and keep searching.
			seenBanner = false
			continue
		}
		// Inside the first header block until closing divider.
		if isCodexDivider(trimmed) {
			break
		}
		key, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(val)
		switch k {
		case "model":
			if h.model == "" && v != "" {
				h.model = v
			}
		case "provider":
			if h.provider == "" && v != "" {
				h.provider = v
			}
		case "sandbox":
			h.sandbox = v
		case "approval":
			h.approval = v
		case "reasoning effort":
			h.effort = v
		case "session id":
			if h.sessionID == "" && v != "" {
				h.sessionID = v
			}
		}
	}
	return h
}

func isCodexDivider(s string) bool {
	if len(s) < 4 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			return false
		}
	}
	return true
}

var codexTokensRe = regexp.MustCompile(`(?m)^tokens used\s*\n\s*([0-9][0-9,]*)\s*$`)

func parseCodexTokensUsed(stderrBytes, stdoutBytes []byte) *int64 {
	for _, stream := range [][]byte{stderrBytes, stdoutBytes} {
		text := strings.ReplaceAll(string(stream), "\r\n", "\n")
		matches := codexTokensRe.FindAllStringSubmatch(text, -1)
		if len(matches) == 0 {
			continue
		}
		last := matches[len(matches)-1]
		cleaned := strings.ReplaceAll(last[1], ",", "")
		if n, err := strconv.ParseInt(cleaned, 10, 64); err == nil && n >= 0 {
			return &n
		}
	}
	return nil
}

func probeCLIVersion(ctx context.Context, binary, dir string) (string, error) {
	return probeCLIVersionWithPrefix(ctx, binary, nil, dir)
}

func probeCLIVersionWithPrefix(ctx context.Context, binary string, prefixArgs []string, dir string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, versionProbeTimeout)
	defer cancel()

	stdoutPath := filepath.Join(dir, "version-stdout.log")
	stderrPath := filepath.Join(dir, "version-stderr.log")
	args := make([]string, 0, len(prefixArgs)+1)
	args = append(args, prefixArgs...)
	args = append(args, "--version")
	_, err := RunProcessGroup(vctx, ProcessSpec{
		Name:       binary,
		Args:       args,
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, nil)
	out, _ := os.ReadFile(stdoutPath)
	errOut, _ := os.ReadFile(stderrPath)
	if err != nil {
		return "", fmt.Errorf("%s --version: %w (%s)", binary, err, strings.TrimSpace(string(errOut)))
	}
	combined := strings.TrimSpace(string(out))
	if combined == "" {
		combined = strings.TrimSpace(string(errOut))
	}
	if line, _, ok := strings.Cut(combined, "\n"); ok {
		combined = strings.TrimSpace(line)
	}
	return combined, nil
}

func writeCombinedLog(path string, stdoutBytes, stderrBytes []byte) error {
	var sb strings.Builder
	sb.WriteString("=== STDOUT ===\n")
	sb.Write(stdoutBytes)
	if len(stdoutBytes) > 0 && stdoutBytes[len(stdoutBytes)-1] != '\n' {
		sb.WriteByte('\n')
	}
	sb.WriteString("=== STDERR ===\n")
	sb.Write(stderrBytes)
	if len(stderrBytes) > 0 && stderrBytes[len(stderrBytes)-1] != '\n' {
		sb.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

func newCodexStreamHandler(emit func(StreamEvent)) func(line []byte) {
	seenBanner := false
	inHeader := false
	expectTokens := false
	return func(line []byte) {
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			return
		}
		if expectTokens {
			expectTokens = false
			cleaned := strings.ReplaceAll(trimmed, ",", "")
			if n, err := strconv.ParseInt(cleaned, 10, 64); err == nil && n >= 0 {
				emitEvent(emit, StreamEvent{
					Type:       EventUsageUpdate,
					TokensUsed: &n,
					Summary:    fmt.Sprintf("tokens used: %d", n),
				})
				return
			}
		}
		if !seenBanner && strings.HasPrefix(trimmed, "OpenAI Codex v") {
			seenBanner = true
			emitEvent(emit, StreamEvent{Type: EventTurnStarted, Summary: trimmed})
			return
		}
		if seenBanner && !inHeader && isCodexDivider(trimmed) {
			inHeader = true
			return
		}
		if inHeader {
			if isCodexDivider(trimmed) {
				inHeader = false
				return
			}
			if key, val, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(key), "model") {
				if v := strings.TrimSpace(val); v != "" {
					emitEvent(emit, StreamEvent{Type: EventModelResolved, RawModel: v, Summary: "model: " + v})
				}
			}
			return
		}
		if strings.EqualFold(trimmed, "tokens used") {
			expectTokens = true
			return
		}
		if strings.HasPrefix(trimmed, "exec ") {
			emitEvent(emit, StreamEvent{Type: EventToolStart, ToolName: "exec", Summary: trimmed})
			return
		}
	}
}
