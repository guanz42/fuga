package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"fuga/internal/config"
)

var minPiVersion = semver{major: 1, minor: 0, patch: 0}

const (
	piMetadataSource        = "pi_json_stream"
	defaultPiReviewTools    = "read,grep,find,ls"
	defaultPiReviewExcluded = "bash,powershell,edit,write"
)

var forbiddenPiReviewTools = map[string]bool{
	"bash":       true,
	"powershell": true,
	"edit":       true,
	"write":      true,
	"*":          true,
}

// PiAdapter adapts the Pi coding agent CLI (`pi`) for writable Dev and read-only Review roles
// using its stateless `--mode json --no-session` NDJSON stream.
type PiAdapter struct {
	binary          string
	prefixArgs      []string
	role            Role
	upstream        string // optional --provider
	requestedModel  string
	allowedTools    string
	disallowedTools string
	defaultBudget   AttemptBudget
}

func init() {
	RegisterAdapter(AdapterSpec{
		Name:         "pi",
		Capabilities: config.MustLookupAgentSpec("pi").Capabilities,
		Factory: func(role Role, cfg config.ProviderConfig) (Provider, error) {
			return NewPiAdapter(role, cfg)
		},
		Discussion: runPiDiscussion,
	})
}

// NewPiAdapter validates role permissions and builds a PiAdapter.
func NewPiAdapter(role Role, cfg config.ProviderConfig) (*PiAdapter, error) {
	bin, prefix := resolveProviderCommand("pi", cfg.Command)
	return newPiAdapterWithCommand(bin, prefix, role, cfg)
}

func newPiAdapterWithCommand(binary string, prefixArgs []string, role Role, cfg config.ProviderConfig) (*PiAdapter, error) {
	allowed := strings.TrimSpace(cfg.AllowedTools)
	disallowed := strings.TrimSpace(cfg.DisallowedTools)

	switch role {
	case RoleDev:
		// Writable workspace execution inside isolated clone.
	case RoleReview:
		if allowed == "" && disallowed == "" {
			allowed = defaultPiReviewTools
			disallowed = defaultPiReviewExcluded
		}
		if err := validatePiReviewPermissions(allowed, disallowed); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: invalid role %q", ErrRoleNotSupported, role)
	}

	return &PiAdapter{
		binary:          binary,
		prefixArgs:      prefixArgs,
		role:            role,
		upstream:        strings.TrimSpace(cfg.Provider),
		requestedModel:  strings.TrimSpace(cfg.Model),
		allowedTools:    allowed,
		disallowedTools: disallowed,
		defaultBudget: AttemptBudget{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Effort:       strings.ToLower(strings.TrimSpace(cfg.Effort)),
		},
	}, nil
}

func validatePiReviewPermissions(allowed, disallowed string) error {
	if allowed != "" {
		tokens := splitToolList(allowed)
		if len(tokens) == 0 {
			return fmt.Errorf("%w: pi review allowed_tools is empty", ErrUnsafePermissions)
		}
		for _, t := range tokens {
			lower := strings.ToLower(strings.TrimPrefix(t, "+"))
			if forbiddenPiReviewTools[lower] || strings.Contains(lower, "*") {
				return fmt.Errorf("%w: pi review allowed_tools %q permits non-read-only tool %q", ErrUnsafePermissions, allowed, t)
			}
		}
		return nil
	}
	present := make(map[string]bool)
	for _, t := range splitToolList(disallowed) {
		present[strings.ToLower(t)] = true
	}
	var missing []string
	for _, req := range []string{"bash", "edit", "write"} {
		if !present[req] {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: pi review disallowed_tools %q is missing required tools: %s", ErrUnsafePermissions, disallowed, strings.Join(missing, ", "))
	}
	return nil
}

func splitToolList(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (p *PiAdapter) Name() string { return "pi" }

func (p *PiAdapter) Capabilities() RoleCapabilities {
	return config.MustLookupAgentSpec("pi").Capabilities
}

// Probe validates CLI version and runs a stateless read-only JSON invocation to extract trusted model metadata.
func (p *PiAdapter) Probe(ctx context.Context, req ProbeRequest) (ModelIdentity, error) {
	if req.AttemptDir == "" {
		return ModelIdentity{}, fmt.Errorf("pi probe: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return ModelIdentity{}, fmt.Errorf("pi probe: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, p.binary, p.prefixArgs, req.AttemptDir)
	if err != nil {
		return ModelIdentity{}, fmt.Errorf("pi version probe: %w", err)
	}
	if err := checkMinVersion("pi", versionStr, minPiVersion); err != nil {
		return ModelIdentity{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = p.requestedModel
	}

	args := buildPiArgs(p.prefixArgs, p.upstream, modelReq, defaultPiReviewTools, defaultPiReviewExcluded, AttemptBudget{})
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	_, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:       p.binary,
		Args:       args,
		Dir:        req.WorkDir,
		StdinBytes: []byte(probePromptText),
		StdinPath:  filepath.Join(req.AttemptDir, "stdin.txt"),
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	if runErr != nil {
		return ModelIdentity{}, fmt.Errorf("pi probe exec failed: %w", runErr)
	}

	parsed := parsePiJSONStream(stdoutBytes)
	id := ModelIdentity{
		CLI:            p.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       parsed.rawModel,
		ActualModel:    parsed.actualModel,
	}
	if id.ActualModel != "" {
		id.MetadataSource = piMetadataSource
	}
	return id, nil
}

// Run executes Pi in stateless JSON stream mode and extracts final assistant text, trusted runtime model,
// session id, and usage/cost (cost is reported only when totalFromProvider is true).
func (p *PiAdapter) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if req.Role != "" && req.Role != p.role {
		return RunResult{}, fmt.Errorf("%w: pi adapter configured for %q cannot run %q", ErrRoleNotSupported, p.role, req.Role)
	}
	if req.AttemptDir == "" {
		return RunResult{}, fmt.Errorf("pi run: attempt dir is required")
	}
	if err := os.MkdirAll(req.AttemptDir, 0o755); err != nil {
		return RunResult{}, fmt.Errorf("pi run: create attempt dir: %w", err)
	}

	versionStr, err := probeCLIVersionWithPrefix(ctx, p.binary, p.prefixArgs, req.AttemptDir)
	if err != nil {
		return RunResult{}, fmt.Errorf("pi version check: %w", err)
	}
	if err := checkMinVersion("pi", versionStr, minPiVersion); err != nil {
		return RunResult{}, err
	}

	modelReq := strings.TrimSpace(req.RequestedModel)
	if modelReq == "" {
		modelReq = p.requestedModel
	}

	budget := resolveAttemptBudget(p.defaultBudget, req.Budget)
	args := buildPiArgs(p.prefixArgs, p.upstream, modelReq, p.allowedTools, p.disallowedTools, budget)
	stdoutPath := filepath.Join(req.AttemptDir, "stdout.log")
	stderrPath := filepath.Join(req.AttemptDir, "stderr.log")

	var onStdoutLine func([]byte)
	if req.OnEvent != nil {
		onStdoutLine = newPiStreamHandler(req.OnEvent)
	}

	procRes, runErr := RunProcessGroup(ctx, ProcessSpec{
		Name:         p.binary,
		Args:         args,
		Dir:          req.WorkDir,
		StdinBytes:   []byte(req.Prompt),
		StdinPath:    filepath.Join(req.AttemptDir, "stdin.txt"),
		StdoutPath:   stdoutPath,
		StderrPath:   stderrPath,
		OnStdoutLine: onStdoutLine,
		IdleTimeout:  req.IdleTimeout,
	}, req.OnStart)

	rawLogPath := filepath.Join(req.AttemptDir, "raw.log")
	stdoutBytes, _ := os.ReadFile(stdoutPath)
	stderrBytes, _ := os.ReadFile(stderrPath)
	_ = writeCombinedLog(rawLogPath, stdoutBytes, stderrBytes)

	parsed := parsePiJSONStream(stdoutBytes)
	id := ModelIdentity{
		CLI:            p.Name(),
		Version:        versionStr,
		RequestedModel: modelReq,
		RawModel:       parsed.rawModel,
		ActualModel:    parsed.actualModel,
	}
	if id.ActualModel != "" {
		id.MetadataSource = piMetadataSource
	}

	outPath := req.OutputPath
	if outPath != "" && parsed.hasResult {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err == nil {
			_ = os.WriteFile(outPath, []byte(parsed.resultText), 0o644)
		}
	}

	result := RunResult{
		Identity:   id,
		SessionID:  parsed.sessionID,
		OutputText: parsed.resultText,
		OutputPath: outPath,
		RawLogPath: rawLogPath,
		Usage: Usage{
			TokensUsed: parsed.tokensUsed,
			CostUSD:    parsed.costUSD,
		},
		ExitCode:   procRes.ExitCode,
		DurationMS: procRes.DurationMS,
	}

	if runErr != nil {
		return result, fmt.Errorf("pi exec failed: %w", runErr)
	}
	if !parsed.ok {
		return result, fmt.Errorf("pi output missing valid assistant response")
	}
	return result, nil
}

func buildPiArgs(prefixArgs []string, upstream, model, allowedTools, disallowedTools string, budget AttemptBudget) []string {
	args := make([]string, 0, len(prefixArgs)+12)
	args = append(args, prefixArgs...)
	args = append(args, "-p", "--mode", "json", "--no-session")
	if upstream != "" && model != "" {
		args = append(args, "--provider", upstream)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if allowedTools != "" {
		args = append(args, "--tools", allowedTools)
	}
	if disallowedTools != "" {
		args = append(args, "--exclude-tools", disallowedTools)
	}
	if effort := strings.ToLower(strings.TrimSpace(budget.Effort)); effort != "" {
		args = append(args, "--thinking", effort)
	}
	return args
}

type piContentBlock struct {
	Type string          `json:"type"`
	Text string          `json:"text"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"arguments"`
}

type piUsage struct {
	Input       *int64 `json:"input"`
	Output      *int64 `json:"output"`
	CacheRead   *int64 `json:"cacheRead"`
	CacheWrite  *int64 `json:"cacheWrite"`
	TotalTokens *int64 `json:"totalTokens"`
	Cost        *struct {
		Total             *float64 `json:"total"`
		TotalFromProvider bool     `json:"totalFromProvider"`
	} `json:"cost"`
}

type piMessage struct {
	Role     string           `json:"role"`
	Model    string           `json:"model"`
	Provider string           `json:"provider"`
	Content  []piContentBlock `json:"content"`
	Usage    *piUsage         `json:"usage"`
}

type piStreamEvent struct {
	Type    string     `json:"type"`
	ID      string     `json:"id"`
	Aborted bool       `json:"aborted"`
	Message *piMessage `json:"message"`
}

type parsedPiOutput struct {
	ok          bool
	hasResult   bool
	resultText  string
	sessionID   string
	rawModel    string
	actualModel string
	tokensUsed  *int64
	costUSD     *float64
}

func parsePiJSONStream(stdoutBytes []byte) parsedPiOutput {
	lines := bytes.Split(bytes.ReplaceAll(stdoutBytes, []byte("\r\n"), []byte("\n")), []byte("\n"))
	var out parsedPiOutput
	var totalTokens int64
	hasTokens := false
	var totalCost float64
	hasVerifiedCost := false
	allCostsVerified := true

	var uniqueNorm string
	var chosenRaw string
	ambiguousModel := false
	var pendingUsage *piUsage

	addUsage := func(u *piUsage) {
		if u == nil {
			return
		}
		if tok := extractPiTokens(u); tok != nil {
			totalTokens += *tok
			hasTokens = true
		}
		if u.Cost != nil && u.Cost.Total != nil && u.Cost.TotalFromProvider {
			totalCost += *u.Cost.Total
			hasVerifiedCost = true
		} else {
			allCostsVerified = false
		}
	}

	for _, rawLine := range lines {
		line := bytes.TrimSpace(rawLine)
		if len(line) < 2 || line[0] != '{' || line[len(line)-1] != '}' {
			continue
		}
		var ev piStreamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "session":
			if ev.ID != "" && out.sessionID == "" {
				out.sessionID = strings.TrimSpace(ev.ID)
			}
		case "message_end":
			if ev.Message != nil && ev.Message.Role == "assistant" && ev.Message.Usage != nil {
				pendingUsage = ev.Message.Usage
			}
		case "turn_end":
			if ev.Message == nil || ev.Message.Role != "assistant" {
				continue
			}
			out.ok = true
			pendingUsage = nil
			if model := strings.TrimSpace(ev.Message.Model); model != "" {
				norm := NormalizeModelID(model)
				if norm == "" {
					ambiguousModel = true
				} else if uniqueNorm == "" {
					uniqueNorm = norm
					chosenRaw = model
				} else if norm != uniqueNorm {
					ambiguousModel = true
				}
			}
			var textParts []string
			for _, blk := range ev.Message.Content {
				if blk.Type == "text" && blk.Text != "" {
					textParts = append(textParts, blk.Text)
				}
			}
			if len(textParts) > 0 {
				out.hasResult = true
				out.resultText = strings.Join(textParts, "")
			}
			addUsage(ev.Message.Usage)
		}
	}

	if pendingUsage != nil {
		addUsage(pendingUsage)
	}

	if !ambiguousModel && uniqueNorm != "" {
		out.rawModel = chosenRaw
		out.actualModel = uniqueNorm
	}
	if hasTokens {
		out.tokensUsed = &totalTokens
	}
	if hasVerifiedCost && allCostsVerified {
		out.costUSD = &totalCost
	}
	return out
}

func extractPiTokens(u *piUsage) *int64 {
	if u == nil {
		return nil
	}
	if u.TotalTokens != nil && *u.TotalTokens >= 0 {
		v := *u.TotalTokens
		return &v
	}
	var sum int64
	hasAny := false
	for _, p := range []*int64{u.Input, u.Output, u.CacheRead, u.CacheWrite} {
		if p != nil {
			sum += *p
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return &sum
}

func newPiStreamHandler(emit func(StreamEvent)) func(line []byte) {
	return func(line []byte) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) < 2 || trimmed[0] != '{' {
			return
		}
		var ev piStreamEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			return
		}
		switch ev.Type {
		case "session":
			emitEvent(emit, StreamEvent{
				Type:    EventTurnStarted,
				Summary: "pi session initialized",
			})
		case "message_start":
			if ev.Message != nil && ev.Message.Role == "assistant" && strings.TrimSpace(ev.Message.Model) != "" {
				emitEvent(emit, StreamEvent{
					Type:     EventModelResolved,
					RawModel: strings.TrimSpace(ev.Message.Model),
					Summary:  "model: " + strings.TrimSpace(ev.Message.Model),
				})
			}
		case "turn_end":
			if ev.Message == nil || ev.Message.Role != "assistant" {
				return
			}
			for _, blk := range ev.Message.Content {
				switch blk.Type {
				case "toolCall", "tool_use":
					if blk.Name != "" {
						emitEvent(emit, StreamEvent{
							Type:     EventToolStart,
							ToolName: blk.Name,
							Summary:  compactToolInputSummary(blk.Name, blk.Args),
						})
					}
				case "text":
					if text := strings.TrimSpace(blk.Text); text != "" {
						emitEvent(emit, StreamEvent{
							Type:    EventTextDelta,
							Summary: text,
						})
					}
				}
			}
			if tok := extractPiTokens(ev.Message.Usage); tok != nil {
				var cost *float64
				if ev.Message.Usage != nil && ev.Message.Usage.Cost != nil && ev.Message.Usage.Cost.TotalFromProvider {
					cost = ev.Message.Usage.Cost.Total
				}
				emitEvent(emit, StreamEvent{
					Type:       EventUsageUpdate,
					RawModel:   strings.TrimSpace(ev.Message.Model),
					TokensUsed: tok,
					CostUSD:    cost,
					Summary:    fmt.Sprintf("tokens=%d", *tok),
				})
			}
		case "agent_settled":
			emitEvent(emit, StreamEvent{
				Type:    EventResult,
				Summary: "completed",
			})
		}
	}
}
